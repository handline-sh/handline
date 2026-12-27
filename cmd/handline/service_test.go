package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRunner records the commands a manager runs and answers from a
// function; it never runs launchctl or systemctl.
type fakeRunner struct {
	mu     sync.Mutex
	ran    []string
	answer func(cmd string) (string, error)
}

func (f *fakeRunner) run(_ context.Context, name string, args ...string) (string, error) {
	cmd := strings.Join(append([]string{name}, args...), " ")
	f.mu.Lock()
	f.ran = append(f.ran, cmd)
	f.mu.Unlock()
	if f.answer == nil {
		return "", nil
	}
	return f.answer(cmd)
}

func (f *fakeRunner) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.ran...)
}

// exitErr is an *exec.ExitError with the given status, from a real
// process that exits so.
func exitErr(t *testing.T, code int) error {
	t.Helper()
	err := exec.Command("/bin/sh", "-c", "exit "+strconv.Itoa(code)).Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("no exit error for %d", code)
	}
	return err
}

func testSpec(dir string) jobSpec {
	return jobSpec{
		Name:    jobServe,
		Program: "/opt/homebrew/bin/handline",
		Args:    []string{"serve", "--managed"},
		Env:     []envVar{{"PATH", "/opt/homebrew/bin:/usr/bin:/bin"}, {"HANDLINE_HOME", "/Users/a&b/<x> \"q\" 100%"}},
		Log:     filepath.Join(dir, "serve.log"),
		WorkDir: "/Users/a&b",
	}
}

func TestLaunchd(t *testing.T) {
	dir := filepath.Join(shortTemp(t), "LaunchAgents")
	loaded := false
	r := &fakeRunner{}
	r.answer = func(cmd string) (string, error) {
		switch {
		case strings.HasPrefix(cmd, "launchctl print"):
			if !loaded {
				return "Bad request.\nCould not find service", exitErr(t, 113)
			}
			return "gui/501/handline.serve = {\n\tactive count = 1\n\tstate = running\n\tpid = 4242\n\tendpoints = {\n\t\tpid = 1\n\t}\n}\n", nil
		case strings.HasPrefix(cmd, "launchctl bootstrap"):
			loaded = true
		case strings.HasPrefix(cmd, "launchctl bootout"):
			loaded = false
			return "Boot-out failed: 36: Operation now in progress", exitErr(t, 36)
		}
		return "", nil
	}
	l := &launchd{dir: dir, uid: 501, run: r.run, gone: 5 * time.Second}
	spec := testSpec(dir)
	if changed, err := l.Write(spec); err != nil || !changed {
		t.Fatalf("write: %v %v", changed, err)
	}
	if changed, _ := l.Write(spec); changed {
		t.Error("an unchanged plist counts as changed")
	}
	b, _ := os.ReadFile(l.File(jobServe))
	for _, want := range []string{
		"<string>handline.serve</string>",
		"<string>/opt/homebrew/bin/handline</string>",
		"<string>/Users/a&amp;b/&lt;x&gt; &#34;q&#34; 100%</string>",
		"<key>KeepAlive</key>\n\t<true/>",
		"<key>RunAtLoad</key>\n\t<true/>",
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("plist lacks %q:\n%s", want, b)
		}
	}
	if fi, _ := os.Stat(l.File(jobServe)); fi.Mode().Perm() != 0o644 {
		t.Errorf("mode %v", fi.Mode())
	}
	if plutil, err := exec.LookPath("plutil"); err == nil {
		if out, err := exec.Command(plutil, "-lint", l.File(jobServe)).CombinedOutput(); err != nil {
			t.Errorf("plutil -lint: %v %s", err, out)
		}
	}

	if st, err := l.State(jobServe); err != nil || st.Loaded {
		t.Errorf("not loaded: %+v %v", st, err)
	}
	if err := l.Load(jobServe); err != nil {
		t.Fatal(err)
	}
	if st, err := l.State(jobServe); err != nil || !st.Loaded || st.Pid != 4242 {
		t.Errorf("loaded: %+v %v", st, err)
	}
	if err := l.Restart(jobServe); err != nil {
		t.Fatal(err)
	}
	if err := l.Reload(jobServe); err != nil {
		t.Fatal(err)
	}
	if err := l.Unload(jobServe); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(l.File(jobServe)); err == nil {
		t.Error("plist left after Unload: it would start at login")
	}
	want := []string{
		"launchctl print gui/501/handline.serve",
		"launchctl bootstrap gui/501 " + l.File(jobServe),
		"launchctl print gui/501/handline.serve",
		"launchctl kickstart -k gui/501/handline.serve",
		"launchctl bootout gui/501/handline.serve",
		"launchctl print gui/501/handline.serve",
		"launchctl bootstrap gui/501 " + l.File(jobServe),
		"launchctl bootout gui/501/handline.serve",
		"launchctl print gui/501/handline.serve",
	}
	if got := r.commands(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("ran:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A disabled agent is enabled and bootstrapped again.
func TestLaunchdDisabled(t *testing.T) {
	tries := 0
	r := &fakeRunner{answer: func(cmd string) (string, error) {
		if strings.HasPrefix(cmd, "launchctl bootstrap") {
			tries++
			if tries == 1 {
				return "Bootstrap failed: 119: Service is disabled", exitErr(t, 119)
			}
		}
		return "", nil
	}}
	l := &launchd{dir: shortTemp(t), uid: 501, run: r.run}
	if err := l.Load(jobTerm); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(r.commands(), "\n"); !strings.Contains(got, "launchctl enable gui/501/handline.term") || tries != 2 {
		t.Errorf("ran:\n%s", got)
	}
	// Other failures say what launchctl said.
	r.answer = func(string) (string, error) {
		return "Bootstrap failed: 125: Domain does not support specified action", exitErr(t, 125)
	}
	if err := l.Load(jobTerm); err == nil || !strings.Contains(err.Error(), "Domain does not support") {
		t.Errorf("err %v", err)
	}
}

func TestSystemd(t *testing.T) {
	dir := filepath.Join(shortTemp(t), "systemd", "user")
	r := &fakeRunner{answer: func(cmd string) (string, error) {
		switch {
		case strings.Contains(cmd, " show "):
			return "LoadState=loaded\nActiveState=active\nUnitFileState=enabled\nMainPID=99\n", nil
		case strings.HasPrefix(cmd, "loginctl"):
			return "Linger=no\n", nil
		}
		return "", nil
	}}
	s := &systemd{dir: dir, user: "me", run: r.run}
	spec := testSpec(dir)
	if _, err := s.Write(spec); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(s.File(jobServe))
	for _, want := range []string{
		`ExecStart="/opt/homebrew/bin/handline" "serve" "--managed"`,
		`Environment="HANDLINE_HOME=/Users/a&b/<x> \"q\" 100%%"`,
		"Restart=always",
		"WantedBy=default.target",
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("unit lacks %q:\n%s", want, b)
		}
	}
	if filepath.Base(s.File(jobTerm)) != "handline-term.service" {
		t.Errorf("unit name %s", s.File(jobTerm))
	}
	st, err := s.State(jobServe)
	if err != nil || !st.Loaded || st.Pid != 99 {
		t.Errorf("state %+v %v", st, err)
	}
	s.Load(jobServe)
	s.Restart(jobServe)
	s.Unload(jobServe)
	s.Remove(jobServe)
	got := strings.Join(r.commands(), "\n")
	for _, want := range []string{
		"systemctl --user daemon-reload\nsystemctl --user enable --now handline-serve.service",
		"systemctl --user restart handline-serve.service",
		"systemctl --user disable --now handline-serve.service",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("ran:\n%s\nwithout:\n%s", got, want)
		}
	}
	if h := s.Hints(); len(h) != 1 || !strings.Contains(h[0], "\n  loginctl enable-linger\n") || !strings.Contains(h[0], "sudo loginctl enable-linger me") {
		t.Errorf("hints %q", h)
	}
	if strings.Contains(got, "enable-linger") {
		t.Error("ran enable-linger itself")
	}
}

// With linger on already there is nothing to say.
func TestSystemdLingerOn(t *testing.T) {
	r := &fakeRunner{answer: func(string) (string, error) { return "Linger=yes\n", nil }}
	if h := (&systemd{user: "me", run: r.run}).Hints(); len(h) != 0 {
		t.Errorf("hints %q", h)
	}
}

// systemctl that is there but reaches no systemd of the user's is told in
// words, with what to do.
func TestSystemdOutOfReach(t *testing.T) {
	const raw = "Failed to connect to bus: No medium found"
	r := &fakeRunner{answer: func(string) (string, error) { return raw + "\n", exitErr(t, 1) }}
	for _, c := range []struct {
		booted    bool
		want, not []string
	}{
		// A container: systemd is only installed.
		{false, []string{"systemd is not available", "handline serve", "tmux"}, []string{raw}},
		// su on a server.
		{true, []string{"su or sudo", "SSH", "handline serve", raw}, nil},
	} {
		svc, err := newSystemd("/home/me", "me", c.booted, r.run)
		if err == nil {
			t.Fatalf("booted %v: %+v", c.booted, svc)
		}
		for _, want := range c.want {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("booted %v: no %q in %q", c.booted, want, err)
			}
		}
		for _, not := range c.not {
			if strings.Contains(err.Error(), not) {
				t.Errorf("booted %v: %q in %q", c.booted, not, err)
			}
		}
	}
	svc, err := newSystemd("/home/me", "me", true, (&fakeRunner{}).run)
	if err != nil || svc.File(jobServe) != "/home/me/.config/systemd/user/handline-serve.service" {
		t.Errorf("%+v %v", svc, err)
	}
}

// Each setting of a unit is written as systemd reads that setting: quotes
// and $$ only where they are undone.
func TestSystemdUnitLines(t *testing.T) {
	s := &systemd{dir: shortTemp(t), user: "me", run: (&fakeRunner{}).run}
	spec := jobSpec{
		Name:    jobServe,
		Program: `/opt/my $HOME/100% "q"/handline`,
		Args:    []string{"serve", "a $b"},
		Env:     []envVar{{"HANDLINE_HOME", `/home/a b/$x/50% "q" \`}},
		Log:     `/home/a b/"q"/$x/5%/serve.log`,
		WorkDir: `/home/a b/"q"/$x/5%`,
	}
	b, err := s.unitFile(spec)
	if err != nil {
		t.Fatal(err)
	}
	lines := map[string]bool{}
	for _, l := range strings.Split(string(b), "\n") {
		lines[l] = true
	}
	for _, want := range []string{
		// The path is not $-expanded, the arguments are.
		`ExecStart="/opt/my $HOME/100%% \"q\"/handline" "serve" "a $$b"`,
		// Environment= does not expand $.
		`Environment="HANDLINE_HOME=/home/a b/$x/50%% \"q\" \\"`,
		// No quote removal here: the path as it is, % doubled.
		`WorkingDirectory=/home/a b/"q"/$x/5%%`,
		`StandardOutput=append:/home/a b/"q"/$x/5%%/serve.log`,
		`StandardError=append:/home/a b/"q"/$x/5%%/serve.log`,
	} {
		if !lines[want] {
			t.Errorf("no line %s in:\n%s", want, b)
		}
	}
	for _, bad := range []func(*jobSpec){
		func(j *jobSpec) { j.WorkDir = "/home/a\nExecStartPre=/bin/evil" },
		func(j *jobSpec) { j.WorkDir = "/home/a " },
		func(j *jobSpec) { j.WorkDir = `/home/a\` },
		func(j *jobSpec) { j.WorkDir = "~/x" },
		func(j *jobSpec) { j.Log = "/x\r/serve.log" },
		func(j *jobSpec) { j.Env = []envVar{{"HANDLINE_HOME", "/a\nb"}} },
		func(j *jobSpec) { j.Program = "/a\n/handline" },
	} {
		j := spec
		bad(&j)
		if b, err := s.unitFile(j); err == nil {
			t.Errorf("written:\n%s", b)
		}
		if _, err := s.Write(j); err == nil {
			t.Error("Write took it")
		}
	}
}

func TestProgramPath(t *testing.T) {
	base := shortTemp(t)
	cellar := filepath.Join(base, "brew", "Cellar", "handline", "0.1.0", "bin", "handline")
	os.MkdirAll(filepath.Dir(cellar), 0o755)
	os.WriteFile(cellar, []byte("x"), 0o755)
	link := filepath.Join(base, "brew", "bin", "handline")
	os.MkdirAll(filepath.Dir(link), 0o755)
	os.Symlink("../Cellar/handline/0.1.0/bin/handline", link)
	none := func(string) (string, error) { return "", exec.ErrNotFound }

	// Linux resolves the link: the Cellar path comes back, and the brew
	// link is used.
	p, err := pathFinder{exe: cellar, lookPath: none}.programPath()
	if err != nil || p != link {
		t.Errorf("from the Cellar: %q %v", p, err)
	}
	// On PATH, the link as found there.
	onPath := func(string) (string, error) { return link, nil }
	if p, err := (pathFinder{exe: cellar, lookPath: onPath}).programPath(); err != nil || p != link {
		t.Errorf("on PATH: %q %v", p, err)
	}
	// A Cellar program without a link is refused.
	os.Remove(link)
	if _, err := (pathFinder{exe: cellar, lookPath: none}).programPath(); !errors.Is(err, errVersionedProgram) {
		t.Errorf("unlinked Cellar: %v", err)
	}
	// A temporary folder is refused, also behind a link.
	tmp := filepath.Join(base, "tmp")
	os.Mkdir(tmp, 0o700)
	os.WriteFile(filepath.Join(tmp, "handline"), []byte("x"), 0o755)
	if _, err := (pathFinder{exe: filepath.Join(tmp, "handline"), lookPath: none, tempDirs: []string{tmp}}).programPath(); !errors.Is(err, errTempProgram) {
		t.Errorf("temp: %v", err)
	}
	os.Symlink(filepath.Join(tmp, "handline"), filepath.Join(base, "bin-handline"))
	if _, err := (pathFinder{exe: filepath.Join(base, "bin-handline"), lookPath: none, tempDirs: []string{tmp}}).programPath(); !errors.Is(err, errTempProgram) {
		t.Errorf("link into temp: %v", err)
	}
	// Elsewhere, the path as it is.
	own := filepath.Join(base, "home", "go", "bin", "handline")
	os.MkdirAll(filepath.Dir(own), 0o755)
	os.WriteFile(own, []byte("x"), 0o755)
	if p, err := (pathFinder{exe: own, lookPath: none}).programPath(); err != nil || p != own {
		t.Errorf("go install: %q %v", p, err)
	}
}

func TestServicePath(t *testing.T) {
	base := shortTemp(t)
	mk := func(d string, mode os.FileMode) string {
		p := filepath.Join(base, d)
		os.MkdirAll(p, 0o755)
		os.Chmod(p, mode)
		return p
	}
	prog := mk("prog/bin", 0o755)
	cs := mk("cs/bin", 0o755)
	open := mk("open/bin", 0o777)
	tmp := mk("tmp", 0o755)
	home := mk("home", 0o755)
	local := mk("home/.local/bin", 0o755)
	look := func(tool string) (string, error) {
		switch tool {
		case "code-server":
			return filepath.Join(cs, "code-server"), nil
		case "rg":
			return filepath.Join(open, "rg"), nil
		}
		return "", exec.ErrNotFound
	}
	f := pathFinder{lookPath: look, home: home, tempDirs: []string{tmp}}
	got := f.servicePath(filepath.Join(prog, "handline"))
	parts := strings.Split(got, ":")
	if parts[0] != prog || parts[1] != cs || !strings.Contains(got, local) || strings.Contains(got, open) || !strings.HasSuffix(got, "/usr/bin:/bin:/usr/sbin:/sbin") {
		t.Errorf("PATH %q", got)
	}
	if f.servicePath(filepath.Join(tmp, "handline")) == "" || strings.Contains(f.servicePath(filepath.Join(tmp, "handline")), tmp) {
		t.Error("a temporary folder on PATH")
	}
}

// writeIfChanged makes its temporary file under a fresh exclusive name: a
// link left at the old fixed name is neither followed nor clobbered.
func TestWriteIfChangedIgnoresTmpLink(t *testing.T) {
	dir := shortTemp(t)
	path := filepath.Join(dir, "handline.serve.plist")
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, path+".tmp"); err != nil {
		t.Fatal(err)
	}
	changed, err := writeIfChanged(path, []byte("new"))
	if err != nil || !changed {
		t.Fatalf("write: %v %v", changed, err)
	}
	if b, err := os.ReadFile(victim); err != nil || string(b) != "keep" {
		t.Errorf("victim: %q %v", b, err)
	}
	if fi, err := os.Lstat(path + ".tmp"); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("link at .tmp changed: %v %v", fi, err)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != "new" {
		t.Errorf("written: %q %v", b, err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("mode: %v %v", fi, err)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 3 {
		t.Errorf("left files: %v", ents)
	}
}

// Reading the real launchd is allowed; this only asks about a label that
// is not loaded, and changes nothing.
func TestLaunchdPrintReal(t *testing.T) {
	if _, err := exec.LookPath("launchctl"); err != nil {
		t.Skip("no launchctl")
	}
	l := &launchd{uid: os.Getuid(), run: execRunner}
	st, err := l.State("no-such-job-for-tests")
	if err != nil || st.Loaded {
		t.Errorf("%+v %v", st, err)
	}
}
