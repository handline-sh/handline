package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/handline-sh/handline/internal/state"
)

// IDE states, as /hello and status say them.
const (
	ideIdle     = "idle" // found, not started; /hello says ready
	ideStarting = "starting"
	ideReady    = "ready"
	ideFailed   = "failed"
	ideMissing  = "missing"
)

const (
	// ideStartTimeout is how long code-server has to answer on its socket.
	ideStartTimeout = 60 * time.Second
	// ideRetryAfter is how long a failed start is reported before the
	// next request tries again.
	ideRetryAfter = 5 * time.Second
	// ideStopGrace is how long code-server has to stop before SIGKILL.
	ideStopGrace = 5 * time.Second
)

// ideSettings are code-server's defaults (its Machine settings, which the
// user's own settings override), and the user's settings when they have
// none yet. The chat panel opens itself and takes the keyboard on a touch
// device; telemetry and updates are off.
var ideSettings = map[string]any{
	"chat.disableAIFeatures":                       true,
	"chat.commandCenter.enabled":                   false,
	"chat.agent.enabled":                           false,
	"workbench.secondarySideBar.defaultVisibility": "hidden",
	"telemetry.telemetryLevel":                     "off",
	"update.mode":                                  "none",
	"extensions.autoCheckUpdates":                  false,
	"window.autoDetectColorScheme":                 true,
}

// codeServer runs code-server on a unix socket when the IDE is first
// asked for, and again when it has died. It only ever signals the process
// group of a process it started.
type codeServer struct {
	h          *state.Home
	configured string // config.json's codeServer, or ""
	logger     *log.Logger
	socket     string
	lookPath   func(string) (string, error)

	mu       sync.Mutex
	state    string
	failedAt time.Time
	proc     *os.Process
	exited   chan struct{} // closed when proc has been reaped
	ready    chan struct{} // closed when ready or failed
	stopping bool
}

func newCodeServer(h *state.Home, configured string, logger *log.Logger) (*codeServer, error) {
	sock, err := h.SocketPath(state.IDESocket)
	if err != nil {
		return nil, err
	}
	return &codeServer{h: h, configured: configured, logger: logger, socket: sock, lookPath: exec.LookPath, state: ideIdle}, nil
}

// find is code-server's path, looked up each time: it may be installed
// while handline runs.
func (c *codeServer) find() (string, bool) {
	if c.configured != "" {
		fi, err := os.Stat(c.configured)
		return c.configured, err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0
	}
	if p, ok := managedCodeServer(c.h); ok {
		return p, true
	}
	p, err := c.lookPath("code-server")
	if err != nil {
		return "", false
	}
	if !filepath.IsAbs(p) {
		// PATH with a relative entry: not used.
		return "", false
	}
	return p, true
}

// managedIDECurrent checks handline's own code-server install and returns
// the path to its binary and the active release folder it resolves to. The
// install folder is checked like any other in the state folder: this user's,
// not a link, and not writable by others. current must be a symlink that
// resolves strictly inside it, and bin/code-server must resolve strictly
// inside it too, to an executable regular file.
func managedIDECurrent(h *state.Home) (bin, release string, ok bool) {
	if h == nil || h.Missing() {
		return "", "", false
	}
	dir := h.Path(state.IDEDir)
	fi, err := os.Lstat(dir)
	if err != nil {
		return "", "", false
	}
	switch {
	case fi.Mode()&fs.ModeSymlink != 0, !fi.IsDir(), !ownedByMe(fi), fi.Mode().Perm()&0o022 != 0:
		return "", "", false
	}
	evalDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", "", false
	}
	cur := filepath.Join(dir, "current")
	cfi, err := os.Lstat(cur)
	if err != nil || cfi.Mode()&fs.ModeSymlink == 0 {
		return "", "", false
	}
	resolvedCur, err := filepath.EvalSymlinks(cur)
	if err != nil || resolvedCur == evalDir || !within(resolvedCur, evalDir) {
		return "", "", false
	}
	bin = filepath.Join(cur, "bin", "code-server")
	resolvedBin, err := filepath.EvalSymlinks(bin)
	if err != nil || resolvedBin == evalDir || !within(resolvedBin, evalDir) {
		return "", "", false
	}
	bfi, err := os.Stat(resolvedBin)
	if err != nil || !bfi.Mode().IsRegular() || bfi.Mode()&0o111 == 0 {
		return "", "", false
	}
	return bin, resolvedCur, true
}

// managedCodeServer is handline's own code-server under
// ~/.handline/ide/current/bin/code-server, when that install is safe to use.
func managedCodeServer(h *state.Home) (string, bool) {
	bin, _, ok := managedIDECurrent(h)
	return bin, ok
}

// State is idle, starting, ready, failed or missing.
func (c *codeServer) State() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stateLocked()
}

func (c *codeServer) stateLocked() string {
	switch c.state {
	case ideStarting, ideReady:
		return c.state
	case ideFailed:
		if time.Since(c.failedAt) < ideRetryAfter {
			return ideFailed
		}
	}
	if _, ok := c.find(); !ok {
		return ideMissing
	}
	// Never started, stopped, or failed a while ago: the next request
	// starts it.
	return ideIdle
}

// helloState is the state as /hello says it: idle counts as ready, since
// the first request starts it.
func (c *codeServer) helloState() string {
	if s := c.State(); s != ideIdle {
		return s
	}
	return ideReady
}

// Ensure starts code-server if it is not running, and waits until it
// answers, it fails, or ctx ends. It answers the state it got to.
func (c *codeServer) Ensure(ctx context.Context) string {
	c.mu.Lock()
	switch st := c.stateLocked(); st {
	case ideReady:
		c.mu.Unlock()
		return ideReady
	case ideMissing:
		c.mu.Unlock()
		return ideMissing
	case ideFailed:
		c.mu.Unlock()
		return ideFailed
	case ideIdle:
		if c.stopping {
			c.mu.Unlock()
			return ideFailed
		}
		c.startLocked()
	}
	ready := c.ready
	c.mu.Unlock()
	select {
	case <-ready:
	case <-ctx.Done():
	}
	return c.State()
}

func (c *codeServer) failLocked(why string) {
	c.logger.Printf("code-server: %s", why)
	c.state = ideFailed
	c.failedAt = time.Now()
	if c.ready != nil {
		select {
		case <-c.ready:
		default:
			close(c.ready)
		}
	}
}

func (c *codeServer) startLocked() {
	c.state = ideStarting
	c.ready = make(chan struct{})
	bin, ok := c.find()
	if !ok {
		c.failLocked("not found")
		return
	}
	cmd, err := c.command(bin)
	if err != nil {
		c.failLocked("could not prepare its folder")
		return
	}
	if err := cmd.Start(); err != nil {
		if f, ok := cmd.Stdout.(*os.File); ok {
			f.Close()
		}
		c.failLocked("could not be started")
		return
	}
	if f, ok := cmd.Stdout.(*os.File); ok {
		f.Close()
	}
	c.proc = cmd.Process
	exited := make(chan struct{})
	c.exited = exited
	c.logger.Printf("code-server: started (pid %d)", cmd.Process.Pid)
	go func() {
		_ = cmd.Wait()
		// Helpers it left in its process group go with it.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		c.mu.Lock()
		defer c.mu.Unlock()
		close(exited)
		if c.proc == cmd.Process {
			c.proc = nil
			_ = c.removeSocket()
			if !c.stopping {
				c.failLocked("exited")
			}
		}
	}()
	go c.waitReady(cmd.Process, exited)
}

// waitReady waits for code-server to answer on its socket, and checks the
// socket is this user's and 0600 before anything is passed to it.
func (c *codeServer) waitReady(p *os.Process, exited chan struct{}) {
	deadline := time.Now().Add(ideStartTimeout)
	client := unixClient(c.socket, 2*time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-exited:
			return
		case <-time.After(200 * time.Millisecond):
		}
		fi, err := os.Lstat(c.socket)
		if err != nil {
			continue
		}
		if fi.Mode()&fs.ModeSocket == 0 || fi.Mode().Perm() != 0o600 || !ownedByMe(fi) {
			c.mu.Lock()
			c.failLocked("its socket is not private (want mode 0600)")
			c.mu.Unlock()
			c.signal(p, syscall.SIGKILL)
			return
		}
		res, err := client.Get("http://code-server/healthz")
		if err != nil {
			continue
		}
		res.Body.Close()
		c.mu.Lock()
		if c.proc == p && c.state == ideStarting {
			c.state = ideReady
			close(c.ready)
			c.logger.Printf("code-server: ready")
		}
		c.mu.Unlock()
		return
	}
	c.mu.Lock()
	c.failLocked("did not answer in time")
	c.mu.Unlock()
	c.signal(p, syscall.SIGTERM)
}

// signal reaches the process group of p, which this process started, as
// long as it has not been reaped.
func (c *codeServer) signal(p *os.Process, sig syscall.Signal) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.proc == p && p != nil {
		_ = syscall.Kill(-p.Pid, sig)
	}
}

// Stop ends code-server and its helpers, and waits for it.
func (c *codeServer) Stop() {
	c.mu.Lock()
	c.stopping = true
	p, exited := c.proc, c.exited
	c.mu.Unlock()
	if p == nil {
		return
	}
	c.signal(p, syscall.SIGTERM)
	select {
	case <-exited:
	case <-time.After(ideStopGrace):
		c.signal(p, syscall.SIGKILL)
		<-exited
	}
	c.logger.Printf("code-server: stopped")
}

// Pid is code-server's pid while it runs, else 0.
func (c *codeServer) Pid() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.proc == nil {
		return 0
	}
	return c.proc.Pid
}

func (c *codeServer) removeSocket() error {
	err := os.Remove(c.socket)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// command prepares code-server's folder and the command: no password,
// a 0600 socket, its own settings, extensions and XDG folders under
// HANDLINE_HOME, no telemetry and no update check.
func (c *codeServer) command(bin string) (*exec.Cmd, error) {
	base := state.CodeServerDir
	data, err := c.h.EnsureDir(filepath.Join(base, "data"))
	if err != nil {
		return nil, err
	}
	ext, err := c.h.EnsureDir(filepath.Join(base, "extensions"))
	if err != nil {
		return nil, err
	}
	var xdg [3]string
	for i, n := range []string{"config", "data", "cache"} {
		if xdg[i], err = c.h.EnsureDir(filepath.Join(base, "xdg", n)); err != nil {
			return nil, err
		}
	}
	if _, err := c.h.EnsureDir(filepath.Join(base, "data", "Machine")); err != nil {
		return nil, err
	}
	if _, err := c.h.EnsureDir(filepath.Join(base, "data", "User")); err != nil {
		return nil, err
	}
	settings, _ := json.MarshalIndent(ideSettings, "", "  ")
	settings = append(settings, '\n')
	if err := c.h.WriteFile(filepath.Join(base, "data", "Machine", "settings.json"), settings); err != nil {
		return nil, err
	}
	userSettings := filepath.Join(base, "data", "User", "settings.json")
	if _, err := os.Lstat(c.h.Path(userSettings)); errors.Is(err, fs.ErrNotExist) {
		if err := c.h.WriteFile(userSettings, settings); err != nil {
			return nil, err
		}
	}
	// Its own config file, so that it never reads ~/.config/code-server
	// and the password of a code-server run by host/start.sh.
	cfg := filepath.Join(base, "config.yaml")
	if err := c.h.WriteFile(cfg, []byte("auth: none\ncert: false\n")); err != nil {
		return nil, err
	}
	if err := c.removeSocket(); err != nil {
		return nil, err
	}
	logf, err := c.h.OpenLog("code-server.log")
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(bin,
		"--config", c.h.Path(cfg),
		"--auth", "none",
		"--socket", c.socket,
		"--socket-mode", "600",
		"--user-data-dir", data,
		"--extensions-dir", ext,
		"--disable-telemetry",
		"--disable-update-check",
	)
	cmd.Env = codeServerEnv(os.Environ(), xdg)
	cmd.Dir = c.h.Dir
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd, nil
}

// codeServerEnv is handline's environment without what would point
// code-server at another instance or a password, and with XDG folders of
// its own: code-server keeps its last folder and finds running instances
// there.
func codeServerEnv(base []string, xdg [3]string) []string {
	drop := map[string]bool{
		"PASSWORD": true, "HASHED_PASSWORD": true, "VSCODE_IPC_HOOK_CLI": true,
		"XDG_CONFIG_HOME": true, "XDG_DATA_HOME": true, "XDG_CACHE_HOME": true,
		"HANDLINE_HOME": true,
	}
	out := make([]string, 0, len(base)+3)
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if drop[k] || strings.HasPrefix(k, "CODE_SERVER_") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "XDG_CONFIG_HOME="+xdg[0], "XDG_DATA_HOME="+xdg[1], "XDG_CACHE_HOME="+xdg[2])
}

// unixClient talks HTTP to a server on a unix socket.
func unixClient(socket string, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socket)
			},
			DisableKeepAlives: true,
		},
	}
}

func ownedByMe(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}
