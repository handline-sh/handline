package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The background services `handline up` installs, one per process: launchd
// LaunchAgents on macOS, systemd user units on Linux. Their names come
// from serviceLabel, next to the program's name in text.go.
//
// `term` is a service of its own rather than a child of serve: restarting
// serve for an update (launchctl kickstart -k, systemctl restart) ends
// serve's process group, or on Linux its whole cgroup, so a term that
// serve started would go too, and its shells with it. As its own job it
// also gets restarted when it crashes, and `down` stops it by name
// instead of by a pid found somewhere.
const (
	jobServe = "serve"
	jobTerm  = "term"
)

// jobs in the order they are started; stopped in reverse.
var jobs = []string{jobTerm, jobServe}

// jobSpec is what a job runs.
type jobSpec struct {
	Name    string
	Program string
	Args    []string
	// Env is the whole environment the manager adds: the managers give
	// HOME, USER and SHELL themselves.
	Env     []envVar
	Log     string // stdout and stderr go here
	WorkDir string
}

type envVar struct{ Key, Value string }

// jobState is what the manager says about a job.
type jobState struct {
	Loaded bool // launchd: bootstrapped; systemd: enabled or active
	Pid    int  // 0 when not running
}

// services is the service manager, behind an interface so that tests use
// a fake and never touch the real one.
type services interface {
	// Kind names the manager for people: "launchd", "systemd".
	Kind() string
	// File is where a job's definition is written.
	File(job string) string
	// Write writes a job's definition; changed is whether it differs from
	// what was there.
	Write(spec jobSpec) (changed bool, err error)
	State(job string) (jobState, error)
	// Load starts a job now and at every login.
	Load(job string) error
	// Reload makes a loaded job use its definition as written now, and
	// restarts it.
	Reload(job string) error
	// Restart stops and starts a job, on the program file as it is now.
	Restart(job string) error
	// Unload stops a job and keeps it from starting at login.
	Unload(job string) error
	// Remove deletes a job's definition.
	Remove(job string) error
	// Hints are things to tell the user about the manager, if any: what
	// they have to do themselves, so up says it last.
	Hints() []string
}

// runner runs a manager's command and gives its combined output.
type runner func(ctx context.Context, name string, args ...string) (string, error)

func execRunner(ctx context.Context, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	return string(out), err
}

// exitCode is a command's exit status, or -1.
func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// cmdError is a manager command that failed, with what it said.
type cmdError struct {
	cmd string
	out string
	err error
}

func (e *cmdError) Error() string {
	out := strings.TrimSpace(e.out)
	if out == "" {
		return fmt.Sprintf("%s: %v", e.cmd, e.err)
	}
	return fmt.Sprintf("%s: %v: %s", e.cmd, e.err, out)
}

// writeIfChanged writes a definition file, 0644 as the managers expect,
// through a new file renamed over the old one.
func writeIfChanged(path string, data []byte) (bool, error) {
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) {
		return false, nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, err
	}
	if fi, err := os.Lstat(path); err == nil && !fi.Mode().IsRegular() {
		return false, fmt.Errorf("%s is not a regular file", path)
	}
	// A new name of our own each time, made exclusively, so a link left at a
	// predictable name is never followed or clobbered.
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return false, err
	}
	tmp := f.Name()
	cleanup := func() {
		f.Close()
		os.Remove(tmp)
	}
	if err := f.Chmod(0o644); err != nil {
		cleanup()
		return false, err
	}
	if _, err := f.Write(data); err != nil {
		cleanup()
		return false, err
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return false, err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return false, err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return false, err
	}
	return true, nil
}

func removeFile(path string) error {
	err := os.Remove(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// --- launchd --------------------------------------------------------------

// launchd keeps LaunchAgents in ~/Library/LaunchAgents and loads them into
// the user's GUI domain, which exists while the user is logged in at the
// Mac; launchd loads the folder's agents at every login.
type launchd struct {
	dir string // ~/Library/LaunchAgents
	uid int
	run runner
	// gone is how long Unload waits for a job to end.
	gone time.Duration
}

func (l *launchd) Kind() string { return "launchd" }

func (l *launchd) label(job string) string { return serviceLabel + "." + job }

func (l *launchd) target(job string) string {
	return fmt.Sprintf("gui/%d/%s", l.uid, l.label(job))
}

func (l *launchd) File(job string) string {
	return filepath.Join(l.dir, l.label(job)+".plist")
}

func (l *launchd) Write(spec jobSpec) (bool, error) {
	return writeIfChanged(l.File(spec.Name), l.plist(spec))
}

// plist is the agent's definition. KeepAlive restarts it whenever it ends
// (launchd waits 10 s between starts); RunAtLoad starts it at login.
func (l *launchd) plist(spec jobSpec) []byte {
	var b bytes.Buffer
	str := func(s string) string {
		var e bytes.Buffer
		_ = xml.EscapeText(&e, []byte(s))
		return "<string>" + e.String() + "</string>"
	}
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
`)
	fmt.Fprintf(&b, "\t<key>Label</key>\n\t%s\n", str(l.label(spec.Name)))
	b.WriteString("\t<key>ProgramArguments</key>\n\t<array>\n")
	for _, a := range append([]string{spec.Program}, spec.Args...) {
		fmt.Fprintf(&b, "\t\t%s\n", str(a))
	}
	b.WriteString("\t</array>\n")
	b.WriteString("\t<key>EnvironmentVariables</key>\n\t<dict>\n")
	for _, e := range spec.Env {
		fmt.Fprintf(&b, "\t\t<key>%s</key>\n\t\t%s\n", e.Key, str(e.Value))
	}
	b.WriteString("\t</dict>\n")
	fmt.Fprintf(&b, "\t<key>WorkingDirectory</key>\n\t%s\n", str(spec.WorkDir))
	fmt.Fprintf(&b, "\t<key>StandardOutPath</key>\n\t%s\n", str(spec.Log))
	fmt.Fprintf(&b, "\t<key>StandardErrorPath</key>\n\t%s\n", str(spec.Log))
	b.WriteString(`	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>ThrottleInterval</key>
	<integer>10</integer>
	<key>Umask</key>
	<integer>63</integer>
</dict>
</plist>
`)
	return b.Bytes()
}

func (l *launchd) State(job string) (jobState, error) {
	out, err := l.run(context.Background(), "launchctl", "print", l.target(job))
	if err != nil {
		if exitCode(err) == 113 { // could not find service
			return jobState{}, nil
		}
		return jobState{}, &cmdError{"launchctl print", out, err}
	}
	st := jobState{Loaded: true}
	// Only the job's own lines: one tab in. Nested sections say "state"
	// too.
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "\t\t") {
			continue
		}
		k, v, ok := strings.Cut(strings.TrimSpace(line), " = ")
		if ok && k == "pid" {
			st.Pid, _ = strconv.Atoi(v)
		}
	}
	return st, nil
}

func (l *launchd) Load(job string) error {
	out, err := l.run(context.Background(), "launchctl", "bootstrap", fmt.Sprintf("gui/%d", l.uid), l.File(job))
	if err != nil && strings.Contains(strings.ToLower(out), "disabled") {
		// Someone ran `launchctl disable` on it; handline up means to run it.
		if eout, eerr := l.run(context.Background(), "launchctl", "enable", l.target(job)); eerr != nil {
			return &cmdError{"launchctl enable", eout, eerr}
		}
		out, err = l.run(context.Background(), "launchctl", "bootstrap", fmt.Sprintf("gui/%d", l.uid), l.File(job))
	}
	if err != nil {
		return &cmdError{"launchctl bootstrap", out, err}
	}
	return nil
}

func (l *launchd) Reload(job string) error {
	if err := l.bootout(job); err != nil {
		return err
	}
	return l.Load(job)
}

func (l *launchd) Restart(job string) error {
	out, err := l.run(context.Background(), "launchctl", "kickstart", "-k", l.target(job))
	if err != nil {
		return &cmdError{"launchctl kickstart", out, err}
	}
	return nil
}

// Unload boots the job out and removes its plist: launchd loads every
// plist in the folder at login, so a stopped agent has no file there.
// handline up writes it again.
func (l *launchd) Unload(job string) error {
	if err := l.bootout(job); err != nil {
		return err
	}
	return l.Remove(job)
}

// bootout stops the job and waits until launchd has let it go: bootout
// may answer "Operation now in progress" while the process ends.
func (l *launchd) bootout(job string) error {
	out, err := l.run(context.Background(), "launchctl", "bootout", l.target(job))
	switch c := exitCode(err); {
	case err == nil, c == 36: // in progress
	case c == 3 || c == 113: // no such process: not loaded
		return nil
	default:
		return &cmdError{"launchctl bootout", out, err}
	}
	deadline := time.Now().Add(l.gone)
	for {
		st, err := l.State(job)
		if err != nil {
			return err
		}
		if !st.Loaded {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("launchd did not stop %s in time", l.label(job))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (l *launchd) Remove(job string) error { return removeFile(l.File(job)) }

func (l *launchd) Hints() []string { return nil }

// --- systemd --------------------------------------------------------------

// systemd runs user units from ~/.config/systemd/user in the user's own
// manager. Each job is a unit of its own, so stopping serve's cgroup never
// reaches term's shells.
type systemd struct {
	dir  string // ~/.config/systemd/user
	user string
	run  runner
}

func (s *systemd) Kind() string { return "systemd" }

func (s *systemd) unit(job string) string { return serviceLabel + "-" + job + ".service" }

func (s *systemd) File(job string) string { return filepath.Join(s.dir, s.unit(job)) }

func (s *systemd) Write(spec jobSpec) (bool, error) {
	b, err := s.unitFile(spec)
	if err != nil {
		return false, err
	}
	return writeIfChanged(s.File(spec.Name), b)
}

// unitFile restarts the job whenever it ends, after 5 s, which also keeps
// it under systemd's default limit of 5 starts in 10 s.
//
// systemd reads each line its own way (src/core/load-fragment.c and
// exec-invoke.c): ExecStart= words are unquoted and C-unescaped, with %
// specifiers in all of them and $ expanded in the arguments only, never
// in the program's path, which is executed as written. Environment= is
// unquoted and unescaped, with % specifiers, and $ is plain text.
// WorkingDirectory= and StandardOutput=append: take the rest of the line
// as it is: % specifiers, no quotes. On every line the parser trims
// spaces at either end and goes on to the next line after a final \.
func (s *systemd) unitFile(spec jobSpec) ([]byte, error) {
	var b strings.Builder
	what := map[string]string{
		jobServe: "the gate, files and VS Code",
		jobTerm:  "the terminals",
	}[spec.Name]
	fmt.Fprintf(&b, "[Unit]\nDescription=%s %s: %s\n\n[Service]\n", name, spec.Name, what)
	words := []string{spec.Program}
	words = append(words, spec.Args...)
	for _, e := range spec.Env {
		words = append(words, e.Key+"="+e.Value)
	}
	for _, w := range words {
		if hasControl(w) {
			return nil, fmt.Errorf("%q has a control character, which a systemd unit cannot hold", w)
		}
	}
	// The path without $$: systemd does not expand it, so $$ would stay
	// two. argv[0], the same word, is expanded; handline does not read it.
	args := []string{systemdQuote(spec.Program, false)}
	for _, a := range spec.Args {
		args = append(args, systemdQuote(a, true))
	}
	fmt.Fprintf(&b, "ExecStart=%s\n", strings.Join(args, " "))
	for _, e := range spec.Env {
		fmt.Fprintf(&b, "Environment=%s\n", systemdQuote(e.Key+"="+e.Value, false))
	}
	wd, err := systemdPath(spec.WorkDir)
	if err != nil {
		return nil, err
	}
	logPath, err := systemdPath(spec.Log)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(&b, "WorkingDirectory=%s\n", wd)
	fmt.Fprintf(&b, "StandardOutput=append:%s\nStandardError=append:%s\n", logPath, logPath)
	b.WriteString("Restart=always\nRestartSec=5\nUMask=0077\n\n[Install]\nWantedBy=default.target\n")
	return []byte(b.String()), nil
}

// systemdEscape escapes what systemd would expand: % specifiers.
func systemdEscape(s string) string { return strings.ReplaceAll(s, "%", "%%") }

// systemdQuote is one quoted word for ExecStart= or Environment=, with $
// doubled where systemd expands it.
func systemdQuote(s string, dollars bool) string {
	s = systemdEscape(s)
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	if dollars {
		s = strings.ReplaceAll(s, "$", "$$")
	}
	return `"` + s + `"`
}

// systemdPath is a path for a setting that takes the rest of the line
// unquoted. What that cannot hold is refused: a control character (a
// newline would start a setting of its own), space at the end (trimmed),
// a final \ (continues the line), and a start other than / (- and ~ mean
// something there).
func systemdPath(p string) (string, error) {
	switch {
	case !strings.HasPrefix(p, "/"), hasControl(p),
		strings.TrimRight(p, " \t") != p, strings.HasSuffix(p, `\`):
		return "", fmt.Errorf("%q cannot be written in a systemd unit", p)
	}
	return systemdEscape(p), nil
}

func hasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

func (s *systemd) ctl(args ...string) (string, error) {
	out, err := s.run(context.Background(), "systemctl", append([]string{"--user"}, args...)...)
	if err != nil {
		return out, &cmdError{"systemctl --user " + args[0], out, err}
	}
	return out, nil
}

func (s *systemd) State(job string) (jobState, error) {
	out, err := s.ctl("show", "--property=LoadState,ActiveState,UnitFileState,MainPID", s.unit(job))
	if err != nil {
		return jobState{}, err
	}
	p := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			p[k] = v
		}
	}
	st := jobState{}
	st.Pid, _ = strconv.Atoi(p["MainPID"])
	active := p["ActiveState"] == "active" || p["ActiveState"] == "activating" || p["ActiveState"] == "reloading"
	st.Loaded = p["LoadState"] == "loaded" && (p["UnitFileState"] == "enabled" || active)
	return st, nil
}

func (s *systemd) Load(job string) error {
	if _, err := s.ctl("daemon-reload"); err != nil {
		return err
	}
	_, err := s.ctl("enable", "--now", s.unit(job))
	return err
}

func (s *systemd) Reload(job string) error {
	if _, err := s.ctl("daemon-reload"); err != nil {
		return err
	}
	if _, err := s.ctl("enable", s.unit(job)); err != nil {
		return err
	}
	_, err := s.ctl("restart", s.unit(job))
	return err
}

func (s *systemd) Restart(job string) error {
	_, err := s.ctl("restart", s.unit(job))
	return err
}

// Unload stops the unit and disables it; the file stays for the next
// handline up.
func (s *systemd) Unload(job string) error {
	if _, err := os.Stat(s.File(job)); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	_, err := s.ctl("disable", "--now", s.unit(job))
	return err
}

func (s *systemd) Remove(job string) error {
	if err := removeFile(s.File(job)); err != nil {
		return err
	}
	_, err := s.ctl("daemon-reload")
	return err
}

// Hints says when the user's manager, and with it the service, stops at
// logout. Enabling lingering is the user's choice; handline only says how.
func (s *systemd) Hints() []string {
	out, err := s.run(context.Background(), "loginctl", "show-user", s.user, "--property=Linger")
	if err != nil || strings.TrimSpace(out) != "Linger=no" {
		return nil
	}
	return []string{fmt.Sprintf(text.LingerHint, s.user)}
}
