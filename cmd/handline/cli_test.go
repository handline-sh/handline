package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/handline-sh/handline/internal/gate"
	"github.com/handline-sh/handline/internal/state"
)

func runCLI(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(args, &out, &errb)
	return code, out.String(), errb.String()
}

// cliHome is a state folder with no serve running.
func cliHome(t *testing.T) *state.Home {
	t.Helper()
	dir := filepath.Join(shortTemp(t), "h")
	t.Setenv("HANDLINE_HOME", dir)
	h, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	return h
}

func TestUsageAndVersion(t *testing.T) {
	if code, _, errs := runCLI(); code != 2 || !strings.Contains(errs, "Usage") {
		t.Errorf("no args: %d %q", code, errs)
	}
	if code, out, _ := runCLI("version"); code != 0 || !strings.HasPrefix(out, "handline ") {
		t.Errorf("version: %d %q", code, out)
	}
	if code, _, errs := runCLI("frobnicate"); code != 2 || !strings.Contains(errs, "unknown command") {
		t.Errorf("unknown: %d %q", code, errs)
	}
	cliHome(t)
	for _, args := range [][]string{{"devices", "allow", "a", "b"}, {"devices", "frob", "x"}, {"up", "now"}, {"down", "--force"}, {"term", "--x"}, {"folders", "add"}, {"status", "x"}, {"serve", "x"}} {
		if code, _, errs := runCLI(args...); code != 2 || !strings.Contains(errs, "handline help") {
			t.Errorf("%v: %d %q", args, code, errs)
		}
	}
}

func TestUnsafeHomeRefused(t *testing.T) {
	dir := filepath.Join(shortTemp(t), "h")
	os.Mkdir(dir, 0o700)
	os.Chmod(dir, 0o777)
	t.Setenv("HANDLINE_HOME", dir)
	for _, cmd := range []string{"status", "serve", "term", "devices"} {
		code, _, errs := runCLI(cmd)
		if code != 1 || !strings.Contains(errs, "refusing to use") || !strings.Contains(errs, "may be changed by other users") {
			t.Errorf("%s: %d %q", cmd, code, errs)
		}
	}
	t.Setenv("HANDLINE_HOME", "relative/dir")
	if code, _, errs := runCLI("status"); code != 1 || !strings.Contains(errs, "absolute") {
		t.Errorf("relative: %d %q", code, errs)
	}
}

func TestCommandsWithoutServe(t *testing.T) {
	h := cliHome(t)
	code, out, _ := runCLI("status")
	if code != 3 || !strings.Contains(out, "not running") || !strings.Contains(out, "handline up") || !strings.Contains(out, h.Dir) {
		t.Errorf("status: %d %q", code, out)
	}
	if code, out, _ := runCLI("devices"); code != 0 || !strings.Contains(out, "No device is approved") || !strings.Contains(out, "only while the service runs") {
		t.Errorf("devices: %d %q", code, out)
	}
	if code, _, errs := runCLI("devices", "allow", "phone"); code != 1 || !strings.Contains(errs, "not running") {
		t.Errorf("allow: %d %q", code, errs)
	}
	// Remove works on the file itself.
	h.WriteDevices([]state.Device{{ID: "nPHONE", Name: "phone\x1b[2J", Approved: time.Now()}, {ID: "nPAD", Name: "pad"}})
	code, out, _ = runCLI("devices")
	if code != 0 || !strings.Contains(out, "nPHONE") || strings.Contains(out, "\x1b") {
		t.Errorf("devices: %d %q", code, out)
	}
	if code, out, _ := runCLI("devices", "remove", "phone[2J"); code != 0 || !strings.Contains(out, "Removed") {
		t.Errorf("remove: %d %q", code, out)
	}
	if code, _, errs := runCLI("devices", "remove", "phone"); code != 1 || !strings.Contains(errs, "No approved device") {
		t.Errorf("remove again: %d %q", code, errs)
	}
	if list, _ := h.ReadDevices(); len(list) != 1 || list[0].ID != "nPAD" {
		t.Errorf("left %+v", list)
	}
	// An unreadable devices.json is reported and never written over.
	os.WriteFile(h.Path(state.DevicesFile), []byte("{"), 0o600)
	if code, _, errs := runCLI("devices", "remove", "nPAD"); code != 1 || !strings.Contains(errs, "cannot be read") {
		t.Errorf("remove from a corrupt file: %d %q", code, errs)
	}
	if code, _, errs := runCLI("devices"); code != 1 || !strings.Contains(errs, "cannot be read") {
		t.Errorf("list a corrupt file: %d %q", code, errs)
	}
	if b, _ := os.ReadFile(h.Path(state.DevicesFile)); string(b) != "{" {
		t.Error("written over")
	}
	if _, out, _ := runCLI("status"); !strings.Contains(out, "none approved") {
		t.Errorf("status with a corrupt devices.json: %q", out)
	}
}

// Without a state folder, as after uninstall, asking makes none.
func TestAskingMakesNoFolder(t *testing.T) {
	w := newUpWorld(t) // a fake service manager, for down and uninstall
	w.tty = false
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"status"}, 3, "State:      none"},
		{[]string{"devices"}, 0, "No device is approved"},
		{[]string{"devices", "allow"}, 1, "not running"},
		{[]string{"devices", "allow", "phone"}, 1, "not running"},
		{[]string{"devices", "remove", "phone"}, 1, "No approved device"},
		{[]string{"folders"}, 0, w.home},
		{[]string{"down"}, 0, "not running"},
		{[]string{"uninstall"}, 0, "nothing to remove"},
	} {
		s := w.start(c.args...)
		if s.wait() != c.code || !strings.Contains(s.out.String(), c.want) {
			t.Errorf("%v: %d\n%s", c.args, s.code, s.out)
		}
		if _, err := os.Lstat(w.state); err == nil {
			t.Fatalf("%v made %s", c.args, w.state)
		}
	}
	if a := w.svc.Actions(); a != "" {
		t.Errorf("did %q", a)
	}
	// Choosing a folder is a setting, and needs somewhere to go.
	if s := w.start("folders", "add", filepath.Join(w.home, "proj")); s.wait() != 0 {
		t.Errorf("folders add: %d\n%s", s.code, s.out)
	}
	if cfg, _ := readConfig(t, w); len(cfg.Folders) != 2 {
		t.Errorf("config %+v", cfg)
	}
}

// What status says about the address and Tailscale fits together.
func TestStatusListeningAndTailscale(t *testing.T) {
	h := cliHome(t)
	const addr = "100.64.0.1:8790"
	for _, c := range []struct {
		name      string
		st        statusJSON
		want, not []string
	}{
		{"connected", statusJSON{Listen: addr, Tailscale: true, Name: "box"},
			[]string{addr + " (tailnet only)", `connected, as "box"` + "\n"}, []string{"tagged", "nothing gets through"}},
		{"stopped while listening", statusJSON{Listen: addr},
			[]string{addr + ", but nothing gets through until Tailscale is back", "Tailscale:  not connected"}, []string{"tailnet only"}},
		{"never up", statusJSON{},
			[]string{"not yet: waiting for Tailscale", "Tailscale:  not connected"}, []string{"nothing gets through"}},
		{"tagged", statusJSON{Listen: addr, Tailscale: true, Name: "box", Tagged: true},
			[]string{`connected, as "box", but tagged`, "lets nobody in", "--advertise-tags="}, nil},
	} {
		var out bytes.Buffer
		(&cli{h: h, out: &out, err: &out}).printStatus(c.st)
		for _, want := range c.want {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%s: no %q in:\n%s", c.name, want, out.String())
			}
		}
		for _, not := range c.not {
			if strings.Contains(out.String(), not) {
				t.Errorf("%s: %q in:\n%s", c.name, not, out.String())
			}
		}
	}
}

// scriptedTailnet answers Self with one error after the other, then well.
type scriptedTailnet struct {
	*fakeTailnet
	errs  []error
	asked int
}

func (f *scriptedTailnet) Self(ctx context.Context) (gate.Self, error) {
	f.asked++
	if f.asked <= len(f.errs) {
		return gate.Self{}, f.errs[f.asked-1]
	}
	return f.fakeTailnet.Self(ctx)
}

// One question to Tailscale that fails is not an outage; two in a row, or
// its own "not running", are.
func TestStatusAsksTailscaleAgain(t *testing.T) {
	broken := errors.New("connection refused")
	for _, c := range []struct {
		name  string
		errs  []error
		up    bool
		asked int
	}{
		{"well", nil, true, 1},
		{"fails once", []error{broken}, true, 2},
		{"gone", []error{broken, broken}, false, 2},
		{"not running", []error{gate.ErrNotRunning}, false, 1},
	} {
		tn := &scriptedTailnet{fakeTailnet: newFakeTailnet(), errs: c.errs}
		tn.self.Tagged = true
		s := &server{cached: gate.NewCachedTailnet(tn, 0)}
		self, up := s.tailscaleNow(context.Background())
		if up != c.up || tn.asked != c.asked || self.Tagged != c.up {
			t.Errorf("%s: up %v, asked %d times, %+v", c.name, up, tn.asked, self)
		}
	}
}

func TestFoldersWithoutServe(t *testing.T) {
	h := cliHome(t)
	home, _ := os.UserHomeDir()
	if code, out, _ := runCLI("folders"); code != 0 || !strings.Contains(out, home) || !strings.Contains(out, "default") {
		t.Errorf("folders: %d %q", code, out)
	}
	a := filepath.Join(filepath.Dir(h.Dir), "a")
	os.Mkdir(a, 0o700)
	if code, out, _ := runCLI("folders", "add", a+"/"); code != 0 || !strings.Contains(out, "Added "+a+".") || !strings.Contains(out, "when it starts") {
		t.Errorf("add: %d %q", code, out)
	}
	if code, out, _ := runCLI("folders", "add", a); code != 0 || !strings.Contains(out, "listed already") {
		t.Errorf("add again: %d %q", code, out)
	}
	if code, _, errs := runCLI("folders", "add", a+"/missing"); code != 1 || !strings.Contains(errs, "does not exist") {
		t.Errorf("missing: %d %q", code, errs)
	}
	os.WriteFile(filepath.Join(a, "f"), nil, 0o600)
	if code, _, errs := runCLI("folders", "add", filepath.Join(a, "f")); code != 1 || !strings.Contains(errs, "not a folder") {
		t.Errorf("file: %d %q", code, errs)
	}
	cfg, _ := h.ReadConfig()
	if len(cfg.Folders) != 2 || cfg.Folders[0] != home || cfg.Folders[1] != a {
		t.Errorf("config %+v", cfg)
	}
	runCLI("folders", "remove", "~")
	if code, out, _ := runCLI("folders", "remove", a); code != 0 || !strings.Contains(out, "Removed") {
		t.Errorf("remove: %d %q", code, out)
	}
	if code, out, _ := runCLI("folders"); code != 0 || !strings.Contains(out, "No folders") {
		t.Errorf("none: %d %q", code, out)
	}
	if code, _, errs := runCLI("folders", "remove", a); code != 1 || !strings.Contains(errs, "not listed") {
		t.Errorf("remove again: %d %q", code, errs)
	}
	// A config.json that cannot be read is not written over.
	os.WriteFile(h.Path(state.ConfigFile), []byte(`{"folders": "x"}`), 0o600)
	if code, _, _ := runCLI("folders", "add", a); code != 1 {
		t.Error("added to a corrupt config.json")
	}
	if code, _, errs := runCLI("serve"); code != 1 || !strings.Contains(errs, "config.json") {
		t.Errorf("serve with a corrupt config.json: %d %q", code, errs)
	}
}

// With serve running, the commands go through its control socket and act
// at once.
func TestCommandsWithServe(t *testing.T) {
	e := newE2E(t)
	_, stop := startServe(t, e.h, e.deps, e.net)
	e.get(e.phone, "/__gate/v1/hello")
	code, out, _ := runCLI("status")
	for _, want := range []string{"running (pid", "100.64.0.1:8790", `connected, as "mac"`, "Terminal:   running", "VS Code:    starts when first opened", e.proj, "0 approved, 1 waiting"} {
		if !strings.Contains(out, want) {
			t.Errorf("status lacks %q: %d %q", want, code, out)
		}
	}
	// A second serve is refused.
	if code, _, errs := runCLI("serve"); code != 1 || !strings.Contains(errs, "already running") {
		t.Errorf("second serve: %d %q", code, errs)
	}
	if code, _, errs := runCLI("term"); code != 1 || !strings.Contains(errs, "already running") {
		t.Errorf("second term: %d %q", code, errs)
	}
	// Folders change at once.
	other := filepath.Join(filepath.Dir(e.proj), "other")
	os.Mkdir(other, 0o700)
	if code, out, _ := runCLI("folders", "add", other); code != 0 || !strings.Contains(out, "at once") {
		t.Errorf("add: %d %q", code, out)
	}
	if _, body := e.get(e.phone, "/__ide/v1/roots"); strings.Contains(body, "other") {
		t.Errorf("not approved, yet the roots: %q", body)
	}
	runCLI("devices", "allow", "nPHONE")
	if _, body := e.get(e.phone, "/__ide/v1/roots"); !strings.Contains(body, `"other"`) {
		t.Errorf("roots after add: %q", body)
	}
	runCLI("folders", "remove", other)
	if _, body := e.get(e.phone, "/__ide/v1/roots"); strings.Contains(body, `"other"`) {
		t.Errorf("roots after remove: %q", body)
	}
	if code, _, errs := runCLI("devices", "allow", "nobody"); code != 1 || !strings.Contains(errs, "No waiting device") {
		t.Errorf("allow nobody: %d %q", code, errs)
	}
	if code, out, _ := runCLI("devices", "allow", "nPHONE"); code != 0 || !strings.Contains(out, "already approved") {
		t.Errorf("allow twice: %d %q", code, out)
	}
	// A serve that holds the lock but does not answer.
	stop()
	unlock, ok, _ := e.h.Lock(state.ServeLock)
	if !ok {
		t.Fatal("lock")
	}
	defer unlock()
	if code, _, errs := runCLI("devices", "remove", "nPHONE"); code != 1 || !strings.Contains(errs, "does not answer") {
		t.Errorf("hung serve: %d %q", code, errs)
	}
}

// serve listens on the tailnet IPv4 only, waits for Tailscale, and moves
// with the address.
func TestFollowAddress(t *testing.T) {
	tn := newFakeTailnet()
	tn.set(func(f *fakeTailnet) { f.err = gate.ErrNotRunning })
	n := newFakeNet()
	var logs bytes.Buffer
	s := &server{
		deps:   serveDeps{tailnet: tn, listen: n.listen},
		logger: log.New(&logs, "", 0),
		http:   gate.NewHTTPServer(http.NotFoundHandler()),
		cfg:    state.Config{Port: 9999},
	}
	defer s.http.Close()
	ctx := context.Background()
	s.checkAddress(ctx)
	s.checkAddress(ctx)
	if len(n.asked) != 0 || s.listenAddr() != "" || strings.Count(logs.String(), "waiting for Tailscale") != 1 {
		t.Fatalf("listened without Tailscale: %v %q", n.asked, logs.String())
	}
	// Up, with an IPv6 address first and a LAN one: the tailnet IPv4.
	tn.set(func(f *fakeTailnet) {
		f.err = nil
		f.self.IPs = []netip.Addr{netip.MustParseAddr("fd7a:115c:a1e0::1"), netip.MustParseAddr("192.168.1.2"), selfIP}
	})
	s.checkAddress(ctx)
	s.checkAddress(ctx)
	if len(n.asked) != 1 || n.asked[0] != netip.MustParseAddrPort("100.64.0.1:9999") {
		t.Fatalf("asked %v", n.asked)
	}
	// Tailscale stops: the listener stays, and works again by itself when
	// it is back.
	tn.set(func(f *fakeTailnet) { f.err = errors.New("tailscaled is gone") })
	s.checkAddress(ctx)
	if s.listenAddr() != "100.64.0.1:9999" {
		t.Fatalf("no longer listening: %q", s.listenAddr())
	}
	tn.set(func(f *fakeTailnet) { f.err = nil })
	s.checkAddress(ctx)
	if len(n.asked) != 1 || s.listenAddr() != "100.64.0.1:9999" {
		t.Fatalf("listened again: %v", n.asked)
	}
	first := s.ln
	tn.set(func(f *fakeTailnet) { f.self.IPs = []netip.Addr{netip.MustParseAddr("100.70.0.9")} })
	s.checkAddress(ctx)
	if len(n.asked) != 2 || n.asked[1] != netip.MustParseAddrPort("100.70.0.9:9999") {
		t.Fatalf("asked %v", n.asked)
	}
	if _, err := first.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("old listener still open: %v", err)
	}
	// No tailnet IPv4 at all: stays where it is.
	tn.set(func(f *fakeTailnet) { f.self.IPs = []netip.Addr{netip.MustParseAddr("192.168.1.2")} })
	s.checkAddress(ctx)
	if len(n.asked) != 2 || s.listenAddr() != "100.70.0.9:9999" {
		t.Errorf("moved to a LAN address: %v", n.asked)
	}
	s.ln.Close()
}

func newTestCodeServer(t *testing.T, env ...string) (*codeServer, *state.Home, string) {
	t.Helper()
	base := shortTemp(t)
	h, err := state.Open(filepath.Join(base, "h"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	rec := filepath.Join(base, "args")
	script := fakeCodeServerScript(t, base, append(env, "FAKE_CS_RECORD="+rec)...)
	c, err := newCodeServer(h, script, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Stop)
	return c, h, rec
}

func TestCodeServerSetup(t *testing.T) {
	t.Setenv("PASSWORD", "secret")
	t.Setenv("HASHED_PASSWORD", "x")
	t.Setenv("VSCODE_IPC_HOOK_CLI", "/tmp/other.sock")
	c, h, rec := newTestCodeServer(t)
	if st := c.State(); st != ideIdle {
		t.Fatalf("state %s", st)
	}
	if st := c.Ensure(context.Background()); st != ideReady {
		t.Fatalf("state %s", st)
	}
	b, _ := os.ReadFile(rec)
	args, env, _ := strings.Cut(string(b), "--env--\n")
	for _, want := range []string{"--auth\nnone", "--socket\n" + h.Path(state.IDESocket), "--socket-mode\n600", "--disable-telemetry", "--disable-update-check",
		"--user-data-dir\n" + h.Path("code-server/data"), "--extensions-dir\n" + h.Path("code-server/extensions"), "--config\n" + h.Path("code-server/config.yaml")} {
		if !strings.Contains(args, want) {
			t.Errorf("args lack %q:\n%s", want, args)
		}
	}
	for _, bad := range []string{"PASSWORD=", "HASHED_PASSWORD=", "VSCODE_IPC_HOOK_CLI=", "HANDLINE_HOME="} {
		for _, line := range strings.Split(env, "\n") {
			if strings.HasPrefix(line, bad) {
				t.Errorf("env has %s", line)
			}
		}
	}
	if !strings.Contains(env, "XDG_CONFIG_HOME="+h.Path("code-server/xdg/config")) {
		t.Errorf("XDG not set:\n%s", env)
	}
	if cfg, _ := os.ReadFile(h.Path("code-server/config.yaml")); string(cfg) != "auth: none\ncert: false\n" {
		t.Errorf("config.yaml %q", cfg)
	}
	for _, p := range []string{"code-server/data/Machine/settings.json", "code-server/data/User/settings.json"} {
		var s map[string]any
		b, _ := os.ReadFile(h.Path(p))
		if json.Unmarshal(b, &s) != nil || s["chat.disableAIFeatures"] != true || s["workbench.secondarySideBar.defaultVisibility"] != "hidden" || s["telemetry.telemetryLevel"] != "off" || s["window.autoDetectColorScheme"] != true {
			t.Errorf("%s: %s", p, b)
		}
	}
	// The user's own settings are theirs once they exist.
	c.Stop()
	os.WriteFile(h.Path("code-server/data/User/settings.json"), []byte(`{"chat.disableAIFeatures": false}`), 0o600)
	c2, _ := newCodeServer(h, c.configured, log.New(io.Discard, "", 0))
	defer c2.Stop()
	if st := c2.Ensure(context.Background()); st != ideReady {
		t.Fatal(st)
	}
	if b, _ := os.ReadFile(h.Path("code-server/data/User/settings.json")); string(b) != `{"chat.disableAIFeatures": false}` {
		t.Errorf("user settings written over: %s", b)
	}
	if fi, _ := os.Lstat(h.Path(state.IDESocket)); fi.Mode().Perm() != 0o600 {
		t.Errorf("socket %v", fi.Mode())
	}
	pid := c2.Pid()
	c2.Stop()
	if c2.Pid() != 0 || processAlive(pid) {
		t.Error("still running")
	}
	if _, err := os.Lstat(h.Path(state.IDESocket)); err == nil {
		t.Error("socket left")
	}
}

func processAlive(pid int) bool {
	p, err := os.FindProcess(pid)
	return err == nil && p.Signal(nil) == nil
}

// A code-server whose socket others could use is not used, and stopped.
func TestCodeServerOpenSocketRefused(t *testing.T) {
	c, _, _ := newTestCodeServer(t, "FAKE_CS_OPEN_SOCKET=1")
	if st := c.Ensure(context.Background()); st != ideFailed {
		t.Fatalf("state %s", st)
	}
	waitFor(t, "code-server to be stopped", 5*time.Second, func() bool { return c.Pid() == 0 })
}

func TestCodeServerMissing(t *testing.T) {
	h := cliHome(t)
	c, _ := newCodeServer(h, "", log.New(io.Discard, "", 0))
	c.lookPath = func(string) (string, error) { return "", errors.New("not found") }
	if st := c.State(); st != ideMissing {
		t.Errorf("state %s", st)
	}
	if st := c.Ensure(context.Background()); st != ideMissing {
		t.Errorf("Ensure %s", st)
	}
	if c.helloState() != ideMissing {
		t.Error("hello")
	}
	c2, _ := newCodeServer(h, filepath.Join(h.Dir, "nope"), log.New(io.Discard, "", 0))
	if st := c2.State(); st != ideMissing {
		t.Errorf("configured path missing: %s", st)
	}
}

// code-server that dies is started again by the next request, after a
// short pause in which it is reported failed.
func TestCodeServerRestart(t *testing.T) {
	c, _, _ := newTestCodeServer(t)
	if st := c.Ensure(context.Background()); st != ideReady {
		t.Fatal(st)
	}
	pid := c.Pid()
	c.signal(c.proc, 9)
	waitFor(t, "exit", 5*time.Second, func() bool { return c.Pid() == 0 })
	if st := c.State(); st != ideFailed {
		t.Errorf("after a crash: %s", st)
	}
	c.mu.Lock()
	c.failedAt = time.Now().Add(-time.Minute)
	c.mu.Unlock()
	if st := c.Ensure(context.Background()); st != ideReady || c.Pid() == pid {
		t.Errorf("restart: %s", st)
	}
}
