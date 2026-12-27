package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/handline-sh/handline/internal/gate"
	"github.com/handline-sh/handline/internal/state"

	"tailscale.com/ipn/ipnstate"
)

// fakeServices is the service manager for tests: serve runs in this
// process on the fake tailnet, term as this test binary, and the
// definitions are files in a temporary folder. Nothing reaches launchd or
// systemd.
type fakeServices struct {
	t    *testing.T
	dir  string
	home string // the shells' home
	tn   *fakeTailnet
	n    *fakeNet
	logs *syncBuffer
	// listen and denied, if set, replace the fake network's and serve's
	// look at a folder; serve looks at the folders themselves.
	listen func(netip.AddrPort) (net.Listener, error)
	denied func(string) bool
	hints  []string

	mu        sync.Mutex
	actions   []string
	serveStop context.CancelFunc
	serveDone chan struct{}
	term      *exec.Cmd
	termDone  chan struct{}
}

func (f *fakeServices) Kind() string { return "launchd" }

func (f *fakeServices) File(job string) string {
	return filepath.Join(f.dir, serviceLabel+"."+job+".plist")
}

func (f *fakeServices) Write(spec jobSpec) (bool, error) {
	return writeIfChanged(f.File(spec.Name), (&launchd{}).plist(spec))
}

func (f *fakeServices) did(a string) {
	f.mu.Lock()
	f.actions = append(f.actions, a)
	f.mu.Unlock()
}

func (f *fakeServices) Actions() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.actions, " ")
}

func (f *fakeServices) State(job string) (jobState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if job == jobServe && f.serveStop != nil {
		return jobState{Loaded: true, Pid: os.Getpid()}, nil
	}
	if job == jobTerm && f.term != nil {
		return jobState{Loaded: true, Pid: f.term.Process.Pid}, nil
	}
	return jobState{}, nil
}

func (f *fakeServices) start(job string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	dir := os.Getenv("HANDLINE_HOME")
	switch job {
	case jobServe:
		h, err := state.Open(dir)
		if err != nil {
			return err
		}
		listen := f.n.listen
		if f.listen != nil {
			listen = f.listen
		}
		deps := serveDeps{
			tailnet:      f.tn,
			listen:       listen,
			logger:       log.New(f.logs, "serve: ", 0),
			addrEvery:    50 * time.Millisecond,
			recheckEvery: 200 * time.Millisecond,
			managed:      true,
			lookPaths:    func(folders []string, _ string) []string { return folders },
			denied:       f.denied,
			askingAfter:  100 * time.Millisecond,
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer h.Close()
			if err := runServe(ctx, h, deps); err != nil {
				f.t.Errorf("serve: %v", err)
			}
		}()
		f.serveStop, f.serveDone = cancel, done
	case jobTerm:
		cmd := termCommand(f.home)()
		cmd.Args = append(cmd.Args, "--managed")
		cmd.Env = append(cmd.Env, "HANDLINE_HOME="+dir, "HANDLINE_TEST_VERSION="+Version)
		cmd.Stdout, cmd.Stderr = f.logs, f.logs
		if err := cmd.Start(); err != nil {
			return err
		}
		done := make(chan struct{})
		go func() { cmd.Wait(); close(done) }()
		f.term, f.termDone = cmd, done
	}
	return nil
}

func (f *fakeServices) stop(job string) {
	f.mu.Lock()
	stop, done, term, termDone := f.serveStop, f.serveDone, f.term, f.termDone
	if job == jobServe {
		f.serveStop = nil
	} else {
		f.term = nil
	}
	f.mu.Unlock()
	switch {
	case job == jobServe && stop != nil:
		stop()
		<-done
	case job == jobTerm && term != nil:
		term.Process.Signal(syscall.SIGTERM)
		select {
		case <-termDone:
		case <-time.After(10 * time.Second):
			term.Process.Kill()
			f.t.Error("term did not stop")
		}
	}
}

func (f *fakeServices) Load(job string) error {
	f.did("load:" + job)
	return f.start(job)
}

func (f *fakeServices) Reload(job string) error {
	f.did("reload:" + job)
	f.stop(job)
	return f.start(job)
}

func (f *fakeServices) Restart(job string) error {
	f.did("restart:" + job)
	f.stop(job)
	return f.start(job)
}

func (f *fakeServices) Unload(job string) error {
	f.did("unload:" + job)
	f.stop(job)
	return removeFile(f.File(job))
}

func (f *fakeServices) Remove(job string) error {
	f.did("remove:" + job)
	return removeFile(f.File(job))
}

func (f *fakeServices) Hints() []string { return f.hints }

// upWorld is a user's computer for up, down and uninstall: a home folder,
// a handline installed in it, a fake manager, a fake Tailscale, and a
// terminal the test types into.
type upWorld struct {
	t     *testing.T
	home  string
	state string
	exe   string
	svc   *fakeServices
	ts    tsInfo
	tty   bool
	out   *syncBuffer
	keys  *io.PipeWriter
	ctrlC context.CancelFunc
	phone *http.Client
}

func newUpWorld(t *testing.T) *upWorld {
	t.Helper()
	base := shortTemp(t)
	w := &upWorld{t: t, home: filepath.Join(base, "home"), tty: true}
	w.state = filepath.Join(w.home, state.DirName)
	os.MkdirAll(filepath.Join(w.home, "proj"), 0o700)
	os.MkdirAll(filepath.Join(w.home, "brew", "bin"), 0o755)
	w.exe = filepath.Join(w.home, "brew", "bin", name)
	os.WriteFile(w.exe, []byte("#!/bin/sh\n"), 0o755)
	t.Setenv("HANDLINE_HOME", w.state)
	t.Setenv("HOME", w.home)
	tn := newFakeTailnet()
	n := newFakeNet()
	w.svc = &fakeServices{t: t, dir: filepath.Join(w.home, "Library", "LaunchAgents"), home: w.home, tn: tn, n: n, logs: newSyncBuffer()}
	w.ts = tsInfo{State: tsRunning, Name: "mac", IP: selfIP}
	w.phone = n.client(phoneIP)
	old := newSysEnv
	t.Cleanup(func() {
		newSysEnv = old
		w.svc.stop(jobServe)
		w.svc.stop(jobTerm)
	})
	newSysEnv = w.env
	return w
}

func (w *upWorld) env() *sysEnv {
	r, pw := io.Pipe()
	w.keys = pw
	return &sysEnv{
		in:  r,
		tty: w.tty,
		interrupt: func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			w.ctrlC = cancel
			return ctx, cancel
		},
		services:  func(string) (services, error) { return w.svc, nil },
		tailscale: func(context.Context) tsInfo { return w.ts },
		paths: func() (pathFinder, error) {
			return pathFinder{exe: w.exe, lookPath: func(string) (string, error) { return "", exec.ErrNotFound }, home: w.home}, nil
		},
		home:       w.home,
		poll:       50 * time.Millisecond,
		answerWait: 20 * time.Second,
		termWait:   300 * time.Millisecond,
	}
}

// session runs a handline command as a person would, in the background.
type session struct {
	w    *upWorld
	out  *syncBuffer
	done chan int
	code int
}

func (w *upWorld) start(args ...string) *session {
	s := &session{w: w, out: newSyncBuffer(), done: make(chan int, 1)}
	go func() { s.done <- run(args, s.out, s.out) }()
	return s
}

// waitText waits until the output shows want.
func (s *session) waitText(want string) {
	s.w.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(s.out.String(), want) {
			return
		}
		select {
		case code := <-s.done:
			s.done <- code
			if !strings.Contains(s.out.String(), want) {
				s.w.t.Fatalf("ended (%d) without %q:\n%s", code, want, s.out)
			}
			return
		case <-time.After(20 * time.Millisecond):
		}
	}
	s.w.t.Fatalf("no %q in:\n%s", want, s.out)
}

// typeLine types a line and Enter, and shows it in the transcript as a
// terminal would.
func (s *session) typeLine(line string) {
	s.out.Write([]byte(line + "\n"))
	if _, err := s.w.keys.Write([]byte(line + "\n")); err != nil {
		s.w.t.Fatal(err)
	}
}

func (s *session) wait() int {
	s.w.t.Helper()
	select {
	case s.code = <-s.done:
	case <-time.After(60 * time.Second):
		s.w.t.Fatalf("did not end:\n%s", s.out)
	}
	s.w.keys.Close()
	return s.code
}

// ask makes the phone ask, as the app does on opening this computer.
func (w *upWorld) ask() (int, string) {
	req, _ := http.NewRequest("GET", "http://"+label+"/__gate/v1/hello", nil)
	res, err := w.phone.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func (w *upWorld) openShell() {
	req, _ := http.NewRequest("POST", "http://"+label+"/__ide/term/v1/sessions", strings.NewReader(`{"cwd":"`+w.home+`"}`))
	res, err := w.phone.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 201 && res.StatusCode != 200 {
		w.t.Fatalf("new session: %d", res.StatusCode)
	}
}

// TestUpConversation is the whole first-time flow: up, the device asks
// and is allowed, a shell is opened, down asks before ending it, up again
// on a "new version", and uninstall.
func TestUpConversation(t *testing.T) {
	w := newUpWorld(t)
	var transcript strings.Builder
	keep := func(cmd string, s *session) {
		fmt.Fprintf(&transcript, "$ handline %s\n%s\n", cmd, s.out)
	}

	s := w.start("up")
	s.waitText("Folders: ")
	s.typeLine("~/proj, ~/nothere")
	s.waitText("does not exist")
	s.waitText("Folders: ")
	s.typeLine("~/proj")
	s.waitText("Waiting for it to ask")
	// The device asks: it is told the name it waits under, and to run
	// exactly `handline devices allow`.
	code, body := w.ask()
	if code != 403 || !strings.Contains(body, `"device":"Alex's iPhone"`) || !strings.Contains(body, "handline devices allow") {
		t.Errorf("needs_approval: %d %s", code, body)
	}
	s.waitText("Allow Alex's iPhone? [Y/n] ")
	s.typeLine("")
	if s.wait() != 0 {
		t.Fatalf("up: %d\n%s", s.code, s.out)
	}
	keep("up", s)
	out := s.out.String()
	for _, want := range []string{"without sudo", "handline down", "handline uninstall", "Approved Alex's iPhone", "Service:    running", "~/proj", "Tailscale:  connected"} {
		if !strings.Contains(out, want) {
			t.Errorf("up says no %q", want)
		}
	}
	if a := w.svc.Actions(); a != "load:term load:serve" {
		t.Errorf("actions %q", a)
	}
	if code, body := w.ask(); code != 200 || !strings.Contains(body, `"ok":true`) {
		t.Errorf("hello after allow: %d %s", code, body)
	}
	// The plists run the program by its stable path, managed.
	b, _ := os.ReadFile(w.svc.File(jobServe))
	if !strings.Contains(string(b), "<string>"+w.exe+"</string>") || !strings.Contains(string(b), "<string>--managed</string>") {
		t.Errorf("plist:\n%s", b)
	}
	w.openShell()

	// up again, as after an update: serve restarts, term and its shell
	// stay, and it says so.
	oldVersion := Version
	Version = "0.2.0-test"
	t.Cleanup(func() { Version = oldVersion })
	s = w.start("up")
	if s.wait() != 0 {
		t.Fatalf("up again: %d\n%s", s.code, s.out)
	}
	keep("up   (after an update)", s)
	out = s.out.String()
	if !strings.Contains(out, "updating the background service") || !strings.Contains(out, "left running") || !strings.Contains(out, "1 open shell") || !strings.Contains(out, "--restart-terminal") || strings.Contains(out, "Which folders") {
		t.Errorf("up again said:\n%s", out)
	}
	if a := w.svc.Actions(); a != "load:term load:serve restart:serve" {
		t.Errorf("actions %q", a)
	}

	// down asks, because a shell is open.
	s = w.start("down")
	s.waitText("Stop it anyway? [y/N] ")
	s.typeLine("y")
	if s.wait() != 0 {
		t.Fatalf("down: %d\n%s", s.code, s.out)
	}
	keep("down", s)
	if !strings.Contains(s.out.String(), "Ended 1 shell") {
		t.Errorf("down said:\n%s", s.out)
	}
	if _, err := os.Stat(w.svc.File(jobServe)); err == nil {
		t.Error("the plist stays after down: it would start at login")
	}

	// uninstall lists what goes, asks, removes it.
	s = w.start("uninstall")
	s.waitText("Remove all this? [y/N] ")
	s.typeLine("y")
	if s.wait() != 0 {
		t.Fatalf("uninstall: %d\n%s", s.code, s.out)
	}
	keep("uninstall", s)
	if _, err := os.Stat(w.state); err == nil {
		t.Error("the state folder is still there")
	}
	t.Logf("transcript:\n%s", transcript.String())
	if p := os.Getenv("HANDLINE_TRANSCRIPT"); p != "" {
		os.WriteFile(p, []byte(transcript.String()), 0o600)
	}
}

func TestUpCtrlCWhileWaiting(t *testing.T) {
	w := newUpWorld(t)
	s := w.start("up")
	s.waitText("Folders: ")
	s.typeLine("")
	s.waitText("Waiting for it to ask")
	w.ctrlC()
	if s.wait() != 0 {
		t.Fatalf("up: %d\n%s", s.code, s.out)
	}
	out := s.out.String()
	if !strings.Contains(out, "Stopped waiting. The service keeps running.") || !strings.Contains(out, "handline devices allow") || !strings.Contains(out, "Service:    running") {
		t.Errorf("said:\n%s", out)
	}
	if cfg, _ := readConfig(t, w); cfg.Folders != nil {
		t.Errorf("Enter is the home folder, got %v", cfg.Folders)
	}
	// The device asks later; `handline devices allow` asks about it.
	w.ask()
	s = w.start("devices", "allow")
	s.waitText("Allow Alex's iPhone? [Y/n] ")
	s.typeLine("y")
	if s.wait() != 0 || !strings.Contains(s.out.String(), "Approved Alex's iPhone") {
		t.Errorf("allow: %d\n%s", s.code, s.out)
	}
}

func readConfig(t *testing.T, w *upWorld) (state.Config, error) {
	h, err := state.Open(w.state)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	return h.ReadConfig()
}

// Without a terminal, or with --yes: defaults, and no device is allowed
// by itself.
func TestUpNonInteractive(t *testing.T) {
	w := newUpWorld(t)
	w.tty = false
	s := w.start("up")
	if s.wait() != 0 {
		t.Fatalf("up: %d\n%s", s.code, s.out)
	}
	out := s.out.String()
	if strings.Contains(out, "Which folders") || strings.Contains(out, "Waiting for") || !strings.Contains(out, "handline devices allow") {
		t.Errorf("said:\n%s", out)
	}
	w.ask()
	// No terminal: `devices allow` names the device and the full command.
	s = w.start("devices", "allow")
	if s.wait() != 1 || !strings.Contains(s.out.String(), "handline devices allow nPHONE") {
		t.Errorf("allow without a terminal: %d\n%s", s.code, s.out)
	}
	if list, _ := readDevices(t, w); len(list) != 0 {
		t.Errorf("approved %v by itself", list)
	}
	// Several waiting: listed.
	w.svc.tn.set(func(f *fakeTailnet) { f.peers[strangerIP] = gate.Peer{UserID: 7, NodeID: "nPAD", Name: "iPad"} })
	req, _ := http.NewRequest("GET", "http://"+label+"/", nil)
	if res, err := w.svc.n.client(strangerIP).Do(req); err == nil {
		res.Body.Close()
	}
	w.tty = true
	s = w.start("devices", "allow")
	if s.wait() != 1 || !strings.Contains(s.out.String(), "iPad") || !strings.Contains(s.out.String(), "Alex's iPhone") || strings.Contains(s.out.String(), "[Y/n]") {
		t.Errorf("allow with two waiting: %d\n%s", s.code, s.out)
	}
	// down without a terminal and with no shells needs no question.
	w.tty = false
	s = w.start("down")
	if s.wait() != 0 || !strings.Contains(s.out.String(), "Stopped") {
		t.Errorf("down: %d\n%s", s.code, s.out)
	}
	// uninstall without a terminal or --yes refuses; with --yes it goes.
	s = w.start("uninstall")
	if s.wait() != 1 || !strings.Contains(s.out.String(), "--yes") {
		t.Errorf("uninstall: %d\n%s", s.code, s.out)
	}
	if _, err := os.Stat(w.state); err != nil {
		t.Error("removed without asking")
	}
	s = w.start("uninstall", "--yes")
	if s.wait() != 0 {
		t.Errorf("uninstall --yes: %d\n%s", s.code, s.out)
	}
	if _, err := os.Stat(w.state); err == nil {
		t.Error("not removed")
	}
}

func readDevices(t *testing.T, w *upWorld) ([]state.Device, error) {
	h, err := state.Open(w.state)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	return h.ReadDevices()
}

// down without a terminal refuses to end shells unless --yes.
func TestDownWithShellsNoTTY(t *testing.T) {
	w := newUpWorld(t)
	w.tty = false
	if s := w.start("up"); s.wait() != 0 {
		t.Fatal(s.out)
	}
	w.ask()
	if s := w.start("devices", "allow", "nPHONE"); s.wait() != 0 {
		t.Fatal(s.out)
	}
	w.openShell()
	s := w.start("down")
	if s.wait() != 1 || !strings.Contains(s.out.String(), "would end 1 open shell") || !strings.Contains(s.out.String(), "handline down --yes") {
		t.Errorf("down: %d\n%s", s.code, s.out)
	}
	if st, _ := w.svc.State(jobTerm); !st.Loaded {
		t.Error("stopped anyway")
	}
	s = w.start("down", "--yes")
	if s.wait() != 0 || !strings.Contains(s.out.String(), "Ended 1 shell") {
		t.Errorf("down --yes: %d\n%s", s.code, s.out)
	}
}

// --restart-terminal replaces an older term, naming the shells it ends.
func TestUpRestartTerminal(t *testing.T) {
	w := newUpWorld(t)
	w.tty = false
	if s := w.start("up"); s.wait() != 0 {
		t.Fatal(s.out)
	}
	w.ask()
	w.start("devices", "allow", "nPHONE").wait()
	w.openShell()
	old := Version
	Version = "0.2.0-test"
	t.Cleanup(func() {
		// serve, running in this process, reads Version until it stops.
		w.svc.stop(jobServe)
		w.svc.stop(jobTerm)
		Version = old
	})
	s := w.start("up", "--restart-terminal")
	if s.wait() != 0 || !strings.Contains(s.out.String(), "ending 1 open shell") || !strings.Contains(s.out.String(), "Terminal:   restarted") {
		t.Errorf("up --restart-terminal: %d\n%s", s.code, s.out)
	}
	if a := w.svc.Actions(); a != "load:term load:serve restart:term restart:serve" {
		t.Errorf("actions %q", a)
	}
}

func TestUpTailscaleProblems(t *testing.T) {
	for _, tc := range []struct {
		ts   tsInfo
		want string
	}{
		{tsInfo{State: tsMissing}, "not installed"},
		{tsInfo{State: tsDown}, "not running"},
		{tsInfo{State: tsNeedsLogin}, "signed out"},
		{tsInfo{State: tsRunning, Name: "mac", Tagged: true, Tags: []string{"tag:server"}}, "lets nobody in"},
	} {
		t.Run(tc.ts.State, func(t *testing.T) {
			w := newUpWorld(t)
			w.tty = true
			w.ts = tc.ts
			w.svc.tn.set(func(f *fakeTailnet) {
				f.self.Tagged = tc.ts.Tagged
				if tc.ts.State != tsRunning {
					f.err = errors.New("down")
				}
			})
			s := w.start("up", "--yes")
			if s.wait() != 0 {
				t.Fatalf("up: %d\n%s", s.code, s.out)
			}
			out := s.out.String()
			if !strings.Contains(out, tc.want) || strings.Contains(out, "Waiting for it") || !strings.Contains(out, "handline devices allow") {
				t.Errorf("said:\n%s", out)
			}
			// The status at the end says the same.
			if _, st, _ := strings.Cut(out, "Service:    running"); strings.Contains(st, "lets nobody in") != tc.ts.Tagged {
				t.Errorf("status:\n%s", st)
			}
		})
	}
}

// What the user has to do about the service manager comes last, below the
// status, also after waiting for a device.
func TestUpHintsLast(t *testing.T) {
	w := newUpWorld(t)
	w.svc.hints = []string{"\nDO THIS ONCE\n"}
	s := w.start("up")
	s.waitText("Folders: ")
	s.typeLine("")
	s.waitText("Waiting for it to ask")
	w.ctrlC()
	if s.wait() != 0 {
		t.Fatalf("up: %d\n%s", s.code, s.out)
	}
	if out := s.out.String(); !strings.HasSuffix(out, "\nDO THIS ONCE\n") || strings.Count(out, "DO THIS ONCE") != 1 || !strings.Contains(out, "State:      ") {
		t.Errorf("said:\n%s", out)
	}
}

// uninstall says where the program is, and names Homebrew only when it
// came from there.
func TestUninstallProgramStays(t *testing.T) {
	w := newUpWorld(t)
	w.tty = false
	s := w.start("uninstall")
	s.wait()
	if out := s.out.String(); !strings.Contains(out, "The handline program itself stays: ~/brew/bin/handline\n") || strings.Contains(out, "brew uninstall") {
		t.Errorf("said:\n%s", out)
	}
	cellar := filepath.Join(w.home, "brew", "Cellar", "handline", "0.1.0", "bin", name)
	os.MkdirAll(filepath.Dir(cellar), 0o755)
	os.Rename(w.exe, cellar)
	os.Symlink(cellar, w.exe)
	s = w.start("uninstall")
	s.wait()
	if out := s.out.String(); !strings.Contains(out, "remove it with: brew uninstall handline\n") {
		t.Errorf("said:\n%s", out)
	}
}

func TestUpPortInUseAndBlocked(t *testing.T) {
	w := newUpWorld(t)
	w.tty = false
	w.svc.listen = func(netip.AddrPort) (net.Listener, error) {
		return nil, &net.OpError{Op: "listen", Net: "tcp4", Err: os.NewSyscallError("bind", syscall.EADDRINUSE)}
	}
	docs := filepath.Join(w.home, "Documents")
	os.Mkdir(docs, 0o700)
	h, err := state.Open(w.state)
	if err != nil {
		t.Fatal(err)
	}
	h.CreateConfig(state.Config{Folders: []string{w.home, docs}})
	h.Close()
	w.svc.denied = func(p string) bool { return p == docs }
	s := w.start("up")
	if s.wait() != 0 {
		t.Fatalf("up: %d\n%s", s.code, s.out)
	}
	out := s.out.String()
	for _, want := range []string{"Port 8790", "lsof -nP -iTCP:8790", "macOS does not let handline read: ~/Documents", "Files & Folders", "Full Disk Access", w.exe, "port 8790 is taken"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
}

func TestUpRefusesTemporaryProgram(t *testing.T) {
	w := newUpWorld(t)
	tmp := filepath.Dir(w.exe)
	w.svc.t = t
	newSysEnv = func() *sysEnv {
		e := w.env()
		e.paths = func() (pathFinder, error) {
			return pathFinder{exe: w.exe, lookPath: func(string) (string, error) { return "", exec.ErrNotFound }, tempDirs: []string{tmp}}, nil
		}
		return e
	}
	s := w.start("up")
	if s.wait() != 1 || !strings.Contains(s.out.String(), "temporary folder") {
		t.Errorf("up: %d\n%s", s.code, s.out)
	}
	if w.svc.Actions() != "" {
		t.Errorf("did %q", w.svc.Actions())
	}
}

// Where the user's systemd cannot be reached, up says so and leaves nothing
// behind, the state folder included.
func TestUpWithoutServiceManager(t *testing.T) {
	w := newUpWorld(t)
	newSysEnv = func() *sysEnv {
		e := w.env()
		e.services = func(string) (services, error) { return nil, errors.New(text.NoSystemd) }
		return e
	}
	s := w.start("up", "--yes")
	if s.wait() != 1 || !strings.Contains(s.out.String(), "systemd is not available") {
		t.Errorf("up: %d\n%s", s.code, s.out)
	}
	if _, err := os.Lstat(w.state); err == nil {
		t.Errorf("made %s", w.state)
	}
}

// A HANDLINE_HOME that handline did not make is never removed.
func TestUninstallLeavesUnmarkedFolder(t *testing.T) {
	w := newUpWorld(t)
	w.tty = false
	mine := filepath.Join(w.home, "mine")
	os.Mkdir(mine, 0o700)
	os.WriteFile(filepath.Join(mine, "precious"), []byte("x"), 0o600)
	t.Setenv("HANDLINE_HOME", mine)
	s := w.start("uninstall", "--yes")
	if s.wait() != 0 || !strings.Contains(s.out.String(), "handline did not make that folder") {
		t.Errorf("uninstall: %d\n%s", s.code, s.out)
	}
	if _, err := os.Stat(filepath.Join(mine, "precious")); err != nil {
		t.Error("removed a folder handline did not make")
	}
	// One handline made is marked, and removed.
	made := filepath.Join(w.home, "made")
	t.Setenv("HANDLINE_HOME", made)
	s = w.start("uninstall", "--yes")
	if s.wait() != 0 {
		t.Errorf("uninstall: %d\n%s", s.code, s.out)
	}
	if _, err := os.Stat(made); err == nil {
		t.Errorf("not removed:\n%s", s.out)
	}
}

// silentTerm makes the term job run a process that never answers, as a
// hung term would.
func (w *upWorld) silentTerm() int {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		w.t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	w.svc.mu.Lock()
	w.svc.term, w.svc.termDone = cmd, done
	w.svc.mu.Unlock()
	return cmd.Process.Pid
}

// A term that runs and does not answer may hold shells: up leaves it,
// even with a changed definition, unless --restart-terminal.
func TestUpLeavesSilentTerm(t *testing.T) {
	w := newUpWorld(t)
	w.tty = false
	pid := w.silentTerm()
	s := w.start("up")
	if s.wait() != 0 || !strings.Contains(s.out.String(), fmt.Sprintf("running (pid %d) but does not answer", pid)) || !strings.Contains(s.out.String(), "--restart-terminal") {
		t.Errorf("up: %d\n%s", s.code, s.out)
	}
	if a := w.svc.Actions(); a != "load:serve" {
		t.Errorf("actions %q", a)
	}
	s = w.start("up", "--restart-terminal")
	if s.wait() != 0 || !strings.Contains(s.out.String(), "replacing one that does not answer") || !strings.Contains(s.out.String(), "Terminal:   restarted") {
		t.Errorf("up --restart-terminal: %d\n%s", s.code, s.out)
	}
	if a := w.svc.Actions(); a != "load:serve restart:term restart:serve" {
		t.Errorf("actions %q", a)
	}
}

// With HANDLINE_HOME changed, the running term's socket is in the old folder:
// the new one's does not answer, and the definition has changed. Its
// shells stay all the same.
func TestUpOtherHomeKeepsTerm(t *testing.T) {
	w := newUpWorld(t)
	w.tty = false
	if s := w.start("up"); s.wait() != 0 {
		t.Fatal(s.out)
	}
	w.ask()
	w.start("devices", "allow", "nPHONE").wait()
	w.openShell()
	oldSock := filepath.Join(w.state, state.TermSocket)
	t.Setenv("HANDLINE_HOME", filepath.Join(w.home, "elsewhere"))
	s := w.start("up")
	if s.wait() != 0 || !strings.Contains(s.out.String(), "does not answer, so it is left") {
		t.Errorf("up: %d\n%s", s.code, s.out)
	}
	if a := w.svc.Actions(); a != "load:term load:serve reload:serve" {
		t.Errorf("actions %q", a)
	}
	if ti := askTerm(oldSock); !ti.OK || ti.Running != 1 {
		t.Errorf("the old term: %+v", ti)
	}
}

// down and uninstall treat a term that does not say like one with shells.
func TestDownSilentTerm(t *testing.T) {
	w := newUpWorld(t)
	w.tty = false
	w.silentTerm()
	s := w.start("down")
	if s.wait() != 1 || !strings.Contains(s.out.String(), "not known whether shells are open") || !strings.Contains(s.out.String(), "handline down --yes") {
		t.Errorf("down: %d\n%s", s.code, s.out)
	}
	if st, _ := w.svc.State(jobTerm); !st.Loaded {
		t.Error("stopped anyway")
	}
	s = w.start("uninstall")
	if s.wait() != 1 || !strings.Contains(s.out.String(), "not known whether shells are open; any it holds end") {
		t.Errorf("uninstall: %d\n%s", s.code, s.out)
	}
	s = w.start("down", "--yes")
	if s.wait() != 0 || !strings.Contains(s.out.String(), "Stopped") {
		t.Errorf("down --yes: %d\n%s", s.code, s.out)
	}
}

// A definition whose job is not loaded would start at the next login:
// down takes it away. With neither, down changes nothing.
func TestDownRemovesIdleDefinitions(t *testing.T) {
	w := newUpWorld(t)
	w.tty = false
	os.MkdirAll(w.svc.dir, 0o755)
	for _, j := range jobs {
		os.WriteFile(w.svc.File(j), []byte("plist"), 0o644)
	}
	s := w.start("down")
	if s.wait() != 0 {
		t.Fatalf("down: %d\n%s", s.code, s.out)
	}
	out := s.out.String()
	if !strings.Contains(out, "not running") || !strings.Contains(out, "Removed ~/Library/LaunchAgents/handline.serve.plist, which would have started it") {
		t.Errorf("down said:\n%s", out)
	}
	for _, j := range jobs {
		if _, err := os.Stat(w.svc.File(j)); err == nil {
			t.Errorf("%s stays", j)
		}
	}
	if a := w.svc.Actions(); a != "unload:serve unload:term" {
		t.Errorf("actions %q", a)
	}
	s = w.start("down")
	if s.wait() != 0 || strings.Contains(s.out.String(), "Removed") || !strings.Contains(s.out.String(), "not running") {
		t.Errorf("down again: %d\n%s", s.code, s.out)
	}
	if a := w.svc.Actions(); a != "unload:serve unload:term" {
		t.Errorf("actions %q", a)
	}
}

// ~/.handline is removed only if handline made it, as any other folder.
func TestUninstallLeavesUnmarkedDefault(t *testing.T) {
	w := newUpWorld(t)
	w.tty = false
	os.Mkdir(w.state, 0o700)
	os.WriteFile(filepath.Join(w.state, "precious"), []byte("x"), 0o600)
	s := w.start("uninstall", "--yes")
	if s.wait() != 0 || !strings.Contains(s.out.String(), "handline did not make that folder") {
		t.Errorf("uninstall: %d\n%s", s.code, s.out)
	}
	if _, err := os.Stat(filepath.Join(w.state, "precious")); err != nil {
		t.Error("removed a ~/.handline handline did not make")
	}
}

// removeState looks at the marker once more, on the folder it removes.
func TestRemoveStateChecksMarker(t *testing.T) {
	base := shortTemp(t)
	dir := filepath.Join(base, "made")
	h, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	h.Close()
	os.Remove(filepath.Join(dir, state.MarkerFile))
	if removeState(dir) == nil {
		t.Error("removed a folder without the marker")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Error("the folder is gone")
	}
}

// A health answer without a real pid is no answer: up --restart-terminal
// would signal it.
func TestAskTermWantsPid(t *testing.T) {
	sock := filepath.Join(shortTemp(t), "t.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	pid := 0
	srv := &http.Server{Handler: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(rw, `{"Running":2,"Pid":%d,"Version":"x"}`, pid)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	for _, p := range []int{-1, 0, 1, 4242} {
		mu.Lock()
		pid = p
		mu.Unlock()
		if ti := askTerm(sock); ti.OK != (p > 1) {
			t.Errorf("pid %d: %+v", p, ti)
		}
	}
}

// A choice of folders made while up asks (another up, handline folders add)
// stands.
func TestUpKeepsFoldersChosenMeanwhile(t *testing.T) {
	w := newUpWorld(t)
	s := w.start("up")
	s.waitText("Folders: ")
	h, err := state.Open(w.state)
	if err != nil {
		t.Fatal(err)
	}
	proj := filepath.Join(w.home, "proj")
	if err := h.WriteConfig(state.Config{Folders: []string{proj}}); err != nil {
		t.Fatal(err)
	}
	h.Close()
	s.typeLine("")
	s.waitText("Waiting for it to ask")
	w.ctrlC()
	if s.wait() != 0 {
		t.Fatalf("up: %d\n%s", s.code, s.out)
	}
	if !strings.Contains(s.out.String(), "Folders:    ~/proj (as before") {
		t.Errorf("up said:\n%s", s.out)
	}
	if cfg, _ := readConfig(t, w); len(cfg.Folders) != 1 || cfg.Folders[0] != proj {
		t.Errorf("config %+v", cfg)
	}
}

// up and status name this computer as the app lists it: by its host
// name, not the first label of its DNS name.
func TestTailscaleNameIsHostName(t *testing.T) {
	ip := netip.MustParseAddr("100.64.0.9")
	for _, tc := range []struct{ host, dns, want string }{
		{"Alex's MacBook Pro", "work-mbp.tail1234.ts.net.", "Alex's MacBook Pro"},
		{"", "work-mbp.tail1234.ts.net.", "work-mbp"},
		{"Mac\x1b[2J‮", "mac.tail1234.ts.net.", "Mac[2J"},
	} {
		info := tsInfoFrom(&ipnstate.Status{BackendState: "Running", Self: &ipnstate.PeerStatus{
			HostName: tc.host, DNSName: tc.dns, TailscaleIPs: []netip.Addr{ip},
		}})
		if info.Name != tc.want || info.State != tsRunning || info.IP != ip {
			t.Errorf("%q %q: %+v, want %q", tc.host, tc.dns, info, tc.want)
		}
		if got := gate.SelfName(tc.host, tc.dns); got != tc.want {
			t.Errorf("serve's name for %q %q: %q", tc.host, tc.dns, got)
		}
	}
}

// The folders looked at: each folder, and the guarded ones inside it that
// people keep work in; not Mail, Messages or Safari.
func TestBlockedFoldersLooksAt(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS only")
	}
	home := t.TempDir()
	other := t.TempDir()
	looked := foldersToLook([]string{home, other, home}, home)
	want := []string{home, filepath.Join(home, "Desktop"), filepath.Join(home, "Documents"), filepath.Join(home, "Downloads"),
		filepath.Join(home, "Library/Mobile Documents"), other}
	if strings.Join(looked, "\n") != strings.Join(want, "\n") {
		t.Errorf("looked at:\n%s", strings.Join(looked, "\n"))
	}
}

// fakeQuestion is macOS asking about folders: a look at one waits until
// the test answers it. It counts the looks at each folder, and how many
// are under way at once.
type fakeQuestion struct {
	mu      sync.Mutex
	asked   map[string]chan struct{} // closed once answered
	allowed map[string]bool
	looks   map[string]int // looks begun
	now     map[string]int // looks under way
	most    int            // the most looks under way at one folder at once
}

func (q *fakeQuestion) wait(folder string) chan struct{} {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.asked == nil {
		q.asked, q.allowed = map[string]chan struct{}{}, map[string]bool{}
		q.looks, q.now = map[string]int{}, map[string]int{}
	}
	if q.asked[folder] == nil {
		q.asked[folder] = make(chan struct{})
	}
	return q.asked[folder]
}

// say answers the question about folder, if it has not been answered.
func (q *fakeQuestion) say(folder string, allowed bool) {
	ch := q.wait(folder)
	q.mu.Lock()
	defer q.mu.Unlock()
	select {
	case <-ch:
	default:
		q.allowed[folder] = allowed
		close(ch)
	}
}

// again makes macOS ask about folder once more, at the next look.
func (q *fakeQuestion) again(folder string) {
	q.wait(folder)
	q.mu.Lock()
	defer q.mu.Unlock()
	q.asked[folder] = make(chan struct{})
}

func (q *fakeQuestion) denied(folder string) bool {
	ch := q.wait(folder)
	q.mu.Lock()
	q.looks[folder]++
	q.now[folder]++
	q.most = max(q.most, q.now[folder])
	q.mu.Unlock()
	<-ch
	q.mu.Lock()
	defer q.mu.Unlock()
	q.now[folder]--
	return !q.allowed[folder]
}

// counts is how many looks at folder have begun and are under way, and
// the most under way at one folder at once.
func (q *fakeQuestion) counts(folder string) (looks, now, most int) {
	q.wait(folder)
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.looks[folder], q.now[folder], q.most
}

// While macOS asks about a folder on the computer's screen, up and status
// say so; once answered, that goes away by itself.
func TestUpSaysMacOSIsAsking(t *testing.T) {
	w := newUpWorld(t)
	w.tty = false
	q := &fakeQuestion{}
	w.svc.denied = q.denied
	docs := filepath.Join(w.home, "Documents")
	t.Cleanup(func() { q.say(w.home, true); q.say(docs, true) })
	h, err := state.Open(w.state)
	if err != nil {
		t.Fatal(err)
	}
	h.CreateConfig(state.Config{Folders: []string{docs}})
	h.Close()
	s := w.start("up", "--yes")
	if s.wait() != 0 {
		t.Fatalf("up: %d\n%s", s.code, s.out)
	}
	out := s.out.String()
	for _, want := range []string{
		"macOS is asking on this computer's screen whether handline may read ~/Documents.\nAnswer it there",
		"Asking:     macOS is asking on this computer's screen whether handline may read " + docs + "; answer it there",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	// Refused: the usual line instead.
	q.say(docs, false)
	waitFor(t, "the answer", 10*time.Second, func() bool {
		s := w.start("status")
		s.wait()
		return strings.Contains(s.out.String(), "Blocked:    macOS does not let handline read "+docs)
	})
	s = w.start("status")
	if s.wait(); strings.Contains(s.out.String(), "Asking:") {
		t.Errorf("still asking:\n%s", s.out)
	}
}

// probeWorld is a serve with fake looks at folders, for the probe alone.
type probeWorld struct {
	t    *testing.T
	s    *server
	q    *fakeQuestion
	home string
}

func newProbeWorld(t *testing.T, folders ...string) *probeWorld {
	home := t.TempDir()
	q := &fakeQuestion{}
	s := &server{homeDir: home, cfg: state.Config{Folders: folders}, logger: discardLogger(),
		deps: serveDeps{lookPaths: func(f []string, _ string) []string { return f }, denied: q.denied}}
	t.Cleanup(func() {
		// No look may be left waiting.
		q.mu.Lock()
		var asked []string
		for f := range q.asked {
			asked = append(asked, f)
		}
		q.mu.Unlock()
		for _, f := range asked {
			q.say(f, true)
		}
	})
	return &probeWorld{t: t, s: s, q: q, home: home}
}

// setFolders changes the folders as `handline folders` does.
func (w *probeWorld) setFolders(folders ...string) {
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	w.s.cfg = state.Config{Folders: folders}
	w.s.probeFoldersLocked()
}

func (w *probeWorld) asking() string {
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	return w.s.askingLocked(time.Now())
}

func (w *probeWorld) result() ([]string, bool) {
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	return w.s.blocked, w.s.probed
}

// While macOS holds the look at one folder, changing the folders again
// and again starts no other look at it, a folder added meanwhile is
// looked at at once, and the answers end up right for the last folders.
func TestProbeFoldersOneLookAtATime(t *testing.T) {
	w := newProbeWorld(t)
	a, b, c := filepath.Join(w.home, "a"), filepath.Join(w.home, "b"), filepath.Join(w.home, "c")
	w.s.cfg = state.Config{Folders: []string{a}}
	w.s.probeFolders()
	waitFor(t, "a look at a", 5*time.Second, func() bool { _, now, _ := w.q.counts(a); return now == 1 })
	for range 20 {
		w.setFolders(a, b)
		w.setFolders(a)
	}
	w.setFolders(a, b)
	// b is looked at although a is held.
	waitFor(t, "a look at b", 5*time.Second, func() bool { _, now, _ := w.q.counts(b); return now == 1 })
	w.q.say(b, false)
	waitFor(t, "b's answer", 5*time.Second, func() bool { _, now, _ := w.q.counts(b); return now == 0 })
	if bl, probed := w.result(); probed || len(bl) != 0 {
		t.Errorf("probed before a's answer: %v %v", bl, probed)
	}
	if looks, now, most := w.q.counts(a); looks != 1 || now != 1 || most != 1 {
		t.Errorf("looks at a: %d begun, %d under way, at most %d at once", looks, now, most)
	}
	w.setFolders(a, b, c)
	w.q.say(c, true)
	w.q.say(a, true)
	waitFor(t, "the answers", 5*time.Second, func() bool { _, probed := w.result(); return probed })
	if bl, _ := w.result(); len(bl) != 1 || bl[0] != b {
		t.Errorf("blocked %v, want b", bl)
	}
	if _, _, most := w.q.counts(a); most != 1 {
		t.Errorf("%d looks at one folder at once", most)
	}
}

// asking names the held folder that has waited longest, among the
// folders now: one removed meanwhile is not named, and its answer does
// not count.
func TestProbeFoldersAsking(t *testing.T) {
	w := newProbeWorld(t)
	a, b := filepath.Join(w.home, "a"), filepath.Join(w.home, "b")
	w.s.deps.askingAfter = 0
	w.s.cfg = state.Config{Folders: []string{a}}
	w.s.probeFolders()
	waitFor(t, "a look at a", 5*time.Second, func() bool { return w.asking() == a })
	w.setFolders(a, b)
	waitFor(t, "a look at b", 5*time.Second, func() bool { _, now, _ := w.q.counts(b); return now == 1 })
	if got := w.asking(); got != a {
		t.Errorf("asking %q, want the older look's %q", got, a)
	}
	w.setFolders(b)
	if got := w.asking(); got != b {
		t.Errorf("asking %q after a was removed, want %q", got, b)
	}
	w.q.say(b, false)
	waitFor(t, "b's answer", 5*time.Second, func() bool { _, probed := w.result(); return probed })
	if got := w.asking(); got != "" {
		t.Errorf("asking %q about a removed folder", got)
	}
	if w.s.macOSAsking() {
		t.Error("macOSAsking while nothing is asked")
	}
	w.q.say(a, false)
	waitFor(t, "a's answer", 5*time.Second, func() bool { _, now, _ := w.q.counts(a); return now == 0 })
	if bl, probed := w.result(); !probed || len(bl) != 1 || bl[0] != b {
		t.Errorf("after a removed folder's answer: %v %v", bl, probed)
	}
	// Added back: looked at again, and asked about.
	w.q.again(a)
	w.setFolders(b, a)
	waitFor(t, "a looked at again", 5*time.Second, func() bool { return w.asking() == a })
	if !w.s.macOSAsking() {
		t.Error("macOSAsking false while asking")
	}
	w.s.mu.Lock()
	n := len(w.s.looks)
	w.s.mu.Unlock()
	if n != 2 {
		t.Errorf("%d paths kept, want 2", n)
	}
}

// /roots asked just after a start does not answer before it is known
// whether macOS is asking: the app would not ask again.
func TestMacOSAskingWaitsForYoungLooks(t *testing.T) {
	w := newProbeWorld(t)
	a, b := filepath.Join(w.home, "a"), filepath.Join(w.home, "b")
	w.s.deps.askingAfter = 200 * time.Millisecond
	w.s.cfg = state.Config{Folders: []string{a}}
	w.s.probeFolders()
	if !w.s.macOSAsking() {
		t.Error("not asking, while a is held")
	}
	start := time.Now()
	if !w.s.macOSAsking() || time.Since(start) > 100*time.Millisecond {
		t.Errorf("known to be asking, and it took %v", time.Since(start))
	}
	w.q.say(a, false)
	if waitFor(t, "a's answer", 5*time.Second, func() bool { _, probed := w.result(); return probed }); w.s.macOSAsking() {
		t.Error("asking after the answer")
	}
	// A folder refused before and now removed is not named while the
	// look at another goes on.
	w.setFolders(b)
	if bl, probed := w.result(); probed || len(bl) != 0 {
		t.Errorf("after a was removed: blocked %v, probed %v", bl, probed)
	}
}
