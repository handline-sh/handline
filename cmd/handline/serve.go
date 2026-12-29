package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/handline-sh/handline/files"
	"github.com/handline-sh/handline/internal/gate"
	"github.com/handline-sh/handline/internal/state"
)

// serveDeps is what serve uses from outside, so that tests can give a
// fake tailnet, a fake network and their own way to start `handline term`.
type serveDeps struct {
	tailnet gate.Tailnet
	// listen listens on this computer's tailnet address.
	listen func(addr netip.AddrPort) (net.Listener, error)
	// termCommand is `handline term`, to be started detached.
	termCommand func() *exec.Cmd
	logger      *log.Logger
	// addrEvery is how often the tailnet address is looked at.
	addrEvery time.Duration
	// recheckEvery is how often what is open is checked again.
	recheckEvery time.Duration
	// ready, if set, is called once serve is listening on its control
	// socket.
	ready func(*server)
	// managed is serve started by launchd or systemd (`serve --managed`):
	// `handline term` is a service of its own then, and not started here; and
	// a serve that already runs (one started by hand) is waited for
	// rather than a reason to exit, which the manager would answer with
	// a restart every few seconds.
	managed bool
	// lookPaths are the folders to look at for the shared ones: each, and
	// the guarded folders inside. denied looks at one: whether macOS does
	// not let serve read it. It may wait hours for the user to answer a
	// question on the screen. Without denied nothing is looked at.
	lookPaths func(folders []string, home string) []string
	denied    func(path string) bool
	// askingAfter is how long one look at a folder takes before status
	// says macOS is asking about it: open() waits while macOS shows its
	// question on the computer's screen.
	askingAfter time.Duration
}

func defaultServeDeps(logger *log.Logger) serveDeps {
	return serveDeps{
		tailnet: &gate.LocalTailnet{},
		listen: func(addr netip.AddrPort) (net.Listener, error) {
			return net.Listen("tcp4", addr.String())
		},
		termCommand: func() *exec.Cmd {
			exe, err := os.Executable()
			if err != nil {
				exe = os.Args[0]
			}
			return exec.Command(exe, "term")
		},
		logger:       logger,
		addrEvery:    5 * time.Second,
		recheckEvery: gate.RecheckEvery,
		lookPaths:    foldersToLook,
		denied:       deniedByMacOS,
		askingAfter:  2 * time.Second,
	}
}

// server is a running `handline serve`.
type server struct {
	h        *state.Home
	deps     serveDeps
	logger   *log.Logger
	devices  *state.Devices
	ide      *codeServer
	gate     *gate.Gate
	http     *http.Server
	cached   *gate.CachedTailnet
	termSock string
	homeDir  string

	mu        sync.Mutex
	cfg       state.Config
	listening netip.AddrPort
	ln        net.Listener
	listenErr string // why the last listen failed: listenInUse, or a reason
	waitLog   bool
	termTried time.Time
	blocked   []string // folders macOS does not let serve read
	probed    bool     // blocked has been looked at for the folders now
	// lookList is what is to be looked at for the folders now, in order;
	// looks has each of those, and any other path whose look has not
	// ended yet. At most one look at a path is under way at a time: one
	// that macOS holds for hours must not be joined by another at every
	// change of the folders, each a goroutine and a thread stuck in open().
	lookList []string
	looks    map[string]*folderLook
}

// folderLook is what is known about one path to look at.
type folderLook struct {
	since  time.Time // when the look under way began; zero when none is
	done   bool      // looked at since the folders last changed
	denied bool
}

// listenInUse is a listen that failed because another program has the
// port.
const listenInUse = "in_use"

// errServeRunning is another serve holding the lock.
var errServeRunning = errors.New("serve is already running")

// runServe is `handline serve`: it returns when ctx ends.
func runServe(ctx context.Context, h *state.Home, deps serveDeps) error {
	unlock, err := takeLock(ctx, h, state.ServeLock, deps.managed, deps.logger, errServeRunning)
	if err != nil {
		return err
	}
	if unlock == nil {
		return nil // ctx ended while waiting
	}
	defer unlock()
	cfg, err := h.ReadConfig()
	if err != nil {
		return err
	}
	termSock, err := h.SocketPath(state.TermSocket)
	if err != nil {
		return err
	}
	ide, err := newCodeServer(h, cfg.CodeServer, deps.logger)
	if err != nil {
		return err
	}
	home, _ := os.UserHomeDir()
	s := &server{
		h:        h,
		deps:     deps,
		logger:   deps.logger,
		devices:  state.NewDevices(h, deps.logger),
		ide:      ide,
		cached:   gate.NewCachedTailnet(deps.tailnet, gate.LookupTTL),
		termSock: termSock,
		homeDir:  home,
		cfg:      cfg,
	}
	control, err := h.Listen(state.ControlSocket)
	if errors.Is(err, state.ErrRunning) {
		return errServeRunning
	}
	if err != nil {
		return err
	}
	defer control.Close()

	filesLog := log.New(deps.logger.Writer(), "files: ", deps.logger.Flags())
	s.gate = &gate.Gate{
		Tailnet:   s.cached,
		Approvals: s.devices,
		Version:   version(),
		Status: func(context.Context) gate.Status {
			return gate.Status{Terminal: s.termAlive(), IDE: s.ide.helloState()}
		},
		Files: files.New(files.Config{
			Auth:    files.Trusted{},
			Folders: s.folders,
			Pending: s.macOSAsking,
			RgPath:  files.FindRipgrep(),
			Logger:  filesLog,
		}),
		Term:          s.termHandler(),
		Auth:          s.authCallbackHandler(),
		IDE:           s.ideHandler(),
		NeedsApproval: text.NeedsApproval,
		Logger:        deps.logger,
	}
	s.http = gate.NewHTTPServer(s.gate)

	s.ensureTerm()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); s.gate.Recheck(ctx, deps.recheckEvery) }()
	go func() { defer wg.Done(); s.follow(ctx) }()

	s.probeFolders()

	ctrl := &http.Server{Handler: s.controlHandler(), ReadHeaderTimeout: 10 * time.Second, ErrorLog: log.New(gate.Discard{}, "", 0)}
	go func() { _ = ctrl.Serve(control) }()
	s.logger.Printf("started, version %s", version())
	if deps.ready != nil {
		deps.ready(s)
	}

	<-ctx.Done()
	s.logger.Printf("stopping")
	_ = ctrl.Close()
	s.mu.Lock()
	if s.ln != nil {
		s.ln.Close()
	}
	s.mu.Unlock()
	_ = s.http.Close()
	// Hijacked connections (WebSockets) are not the server's to close.
	s.gate.EndAll()
	wg.Wait()
	s.ide.Stop()
	s.logger.Printf("stopped; the terminal service goes on")
	return nil
}

// folders is what the app may read and write, now.
func (s *server) folders() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.FolderList(s.homeDir)
}

// follow listens on this computer's tailnet IPv4 and moves when it
// changes. Until Tailscale is up it waits.
func (s *server) follow(ctx context.Context) {
	t := time.NewTicker(s.deps.addrEvery)
	defer t.Stop()
	for {
		s.checkAddress(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *server) checkAddress(ctx context.Context) {
	lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	self, err := s.deps.tailnet.Self(lctx)
	cancel()
	var want netip.Addr
	if err == nil {
		for _, ip := range self.IPs {
			if ip.Is4() && tailnetV4.Contains(ip) {
				want = ip
				break
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !want.IsValid() {
		if !s.waitLog {
			s.logger.Printf("%s", text.WaitingForTS)
			s.waitLog = true
		}
		return
	}
	ap := netip.AddrPortFrom(want, uint16(s.cfg.ListenPort()))
	if ap == s.listening && s.ln != nil {
		return
	}
	if ctx.Err() != nil {
		return
	}
	ln, err := s.deps.listen(ap)
	if err != nil {
		s.listenErr = err.Error()
		if errors.Is(err, syscall.EADDRINUSE) {
			s.listenErr = listenInUse
		}
		if !s.waitLog {
			s.logger.Printf("cannot listen on the tailnet address yet: %v", errors.Unwrap(err))
			s.waitLog = true
		}
		return
	}
	s.waitLog = false
	s.listenErr = ""
	old := s.ln
	s.ln, s.listening = ln, ap
	go func() { _ = s.http.Serve(ln) }()
	if old != nil {
		// What is open on the old address stays until it ends.
		old.Close()
	}
	s.logger.Printf("listening on %s", ap)
}

var tailnetV4 = netip.MustParsePrefix("100.64.0.0/10")

// listenAddr is where serve listens now, if anywhere.
func (s *server) listenAddr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln == nil {
		return ""
	}
	return s.listening.String()
}

// termHandler passes the terminal API to `handline term`, and starts it if
// it is not running.
func (s *server) termHandler() http.Handler {
	return gate.NewUnixProxy(s.termSock, func(w http.ResponseWriter, r *http.Request) {
		s.ensureTerm()
		gate.WriteError(w, http.StatusBadGateway, "host_error", text.TermDown)
	})
}

// termInfo is what `handline term` says about itself.
type termInfo struct {
	OK      bool
	Running int // shells running
	Pid     int
	Version string // "" from a term older than the field
}

// termHealth asks `handline term` how it is.
func (s *server) termHealth() (running, pid int, ok bool) {
	t := askTerm(s.termSock)
	return t.Running, t.Pid, t.OK
}

func askTerm(sock string) termInfo {
	res, err := unixClient(sock, 2*time.Second).Get("http://term/healthz")
	if err != nil {
		return termInfo{}
	}
	defer res.Body.Close()
	var h struct {
		Running, Pid int
		Version      string
	}
	// up --restart-terminal signals the pid: 0, -1 or 1 would reach a
	// process group, every process, or init. An answer without a real pid
	// is not a term's.
	if res.StatusCode != 200 || json.NewDecoder(res.Body).Decode(&h) != nil || h.Pid <= 1 {
		return termInfo{}
	}
	return termInfo{OK: true, Running: h.Running, Pid: h.Pid, Version: h.Version}
}

func (s *server) termAlive() bool {
	_, _, ok := s.termHealth()
	return ok
}

// ensureTerm starts `handline term` unless it answers. It is detached: its
// own session, so that it outlives serve and keeps the shells when serve
// is restarted. A running one is left alone; one that is starting holds
// the lock and the new one exits.
func (s *server) ensureTerm() {
	if s.deps.managed || s.termAlive() {
		return
	}
	s.mu.Lock()
	if time.Since(s.termTried) < 2*time.Second {
		s.mu.Unlock()
		return
	}
	s.termTried = time.Now()
	s.mu.Unlock()
	if err := s.startTerm(); err != nil {
		s.logger.Printf(text.TermStartError, err)
		return
	}
	for range 50 {
		if s.termAlive() {
			s.logger.Printf("started the terminal service")
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	s.logger.Printf("the terminal service did not answer; see logs/term.log")
}

func (s *server) startTerm() error {
	logf, err := s.h.OpenLog("term.log")
	if err != nil {
		return err
	}
	defer logf.Close()
	cmd := s.deps.termCommand()
	cmd.Env = append(cmd.Environ(), "HANDLINE_HOME="+s.h.Dir)
	cmd.Stdin = nil
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	// Reaped if it ends while serve runs; otherwise it outlives serve.
	go func() { _ = cmd.Wait() }()
	return nil
}

// probeFolders looks for folders macOS keeps from serve, for status and
// `handline up` to tell the user, after a start or a change of the folders.
// The looks run aside: a first one may wait on a question macOS asks the
// user. A path whose look is still under way is not looked at again; its
// answer, when it comes, counts for the folders then. Every other path is
// looked at again, so the answers are those of now.
func (s *server) probeFolders() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.probeFoldersLocked()
}

func (s *server) probeFoldersLocked() {
	if s.deps.denied == nil {
		s.probed = true
		return
	}
	if s.looks == nil {
		s.looks = map[string]*folderLook{}
	}
	s.lookList = s.deps.lookPaths(s.cfg.FolderList(s.homeDir), s.homeDir)
	wanted := map[string]bool{}
	for _, p := range s.lookList {
		wanted[p] = true
		l := s.looks[p]
		if l == nil {
			l = &folderLook{}
			s.looks[p] = l
		}
		if l.since.IsZero() {
			l.since, l.done = time.Now(), false
			go s.lookAt(p, l)
		}
	}
	// What was found before stands until the new looks are done, but not
	// for a folder that is no longer shared.
	s.blocked = slices.DeleteFunc(slices.Clone(s.blocked), func(p string) bool { return !wanted[p] })
	for p, l := range s.looks {
		if !wanted[p] && l.since.IsZero() {
			delete(s.looks, p)
		}
	}
	s.settleLocked()
}

// lookAt is one look at a path, and what follows from its answer.
func (s *server) lookAt(p string, l *folderLook) {
	denied := s.deps.denied(p)
	s.mu.Lock()
	defer s.mu.Unlock()
	l.since, l.done, l.denied = time.Time{}, true, denied
	if !slices.Contains(s.lookList, p) {
		delete(s.looks, p) // not among the folders any more
	}
	s.settleLocked()
}

// settleLocked sets blocked and probed once every path of the folders now
// has been looked at.
func (s *server) settleLocked() {
	var blocked []string
	for _, p := range s.lookList {
		l := s.looks[p]
		if !l.done {
			s.probed = false
			return
		}
		if l.denied {
			blocked = append(blocked, p)
		}
	}
	s.blocked, s.probed = blocked, true
}

// askingLocked is the folder macOS is asking the user about, as far as
// can be told: among the folders now, the one whose look has gone on
// longest, once that is longer than askingAfter. "" when there is none.
func (s *server) askingLocked(now time.Time) string {
	var oldest string
	var since time.Time
	for _, p := range s.lookList {
		l := s.looks[p]
		if !l.since.IsZero() && now.Sub(l.since) >= s.deps.askingAfter && (oldest == "" || l.since.Before(since)) {
			oldest, since = p, l.since
		}
	}
	return oldest
}

// macOSAsking is whether macOS is asking about a folder now, for /roots
// to say that something is pending: the home folder may be listed while
// ~/Documents inside it waits for the answer.
//
// While the looks are too young to tell, right after a start or a change
// of the folders, it waits until they have answered or are old enough, so
// askingAfter at most: the app asks again only if told that something is
// pending, and an answer given too early would leave it without the notice.
func (s *server) macOSAsking() bool {
	for {
		s.mu.Lock()
		asking, probed := s.askingLocked(time.Now()) != "", s.probed
		s.mu.Unlock()
		if asking || probed {
			return asking
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// takeLock takes a lock file of the folder. A managed process waits for
// it until ctx ends (nil unlock, nil error); others give up at once.
func takeLock(ctx context.Context, h *state.Home, lock string, managed bool, logger *log.Logger, busy error) (func(), error) {
	logged := false
	for {
		unlock, ok, err := h.Lock(lock)
		if err != nil {
			return nil, err
		}
		if ok {
			return unlock, nil
		}
		if !managed {
			return nil, busy
		}
		if !logged {
			logger.Printf("another one is running; waiting for it to stop")
			logged = true
		}
		select {
		case <-ctx.Done():
			return nil, nil
		case <-time.After(time.Second):
		}
	}
}

// ideHandler starts code-server when it is first asked for, waits for it
// within reason, and passes requests on.
func (s *server) ideHandler() http.Handler {
	proxy := gate.NewUnixProxy(s.ide.socket, func(w http.ResponseWriter, r *http.Request) {
		gate.WriteError(w, http.StatusBadGateway, "ide_failed", text.IDEFailed)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), ideStartTimeout)
		st := s.ide.Ensure(ctx)
		cancel()
		switch st {
		case ideReady:
			proxy.ServeHTTP(w, r)
		case ideMissing:
			gate.WriteError(w, http.StatusServiceUnavailable, "ide_missing", text.IDEMissing)
		case ideStarting:
			w.Header().Set("Retry-After", "2")
			gate.WriteError(w, http.StatusServiceUnavailable, "ide_starting", text.IDEStarting)
		default:
			gate.WriteError(w, http.StatusServiceUnavailable, "ide_failed", text.IDEFailed)
		}
	})
}
