package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/handline-sh/handline/internal/state"
)

// errTempProgram and errVersionedProgram are program paths a service must
// not run: gone after a reboot, or after the package manager's next
// upgrade and cleanup.
var (
	errTempProgram      = errors.New("in a temporary folder")
	errVersionedProgram = errors.New("in a versioned folder")
)

// pathError is a program path refused, with the path.
type pathError struct {
	path string
	err  error
}

func (e *pathError) Error() string { return e.path + ": " + e.err.Error() }
func (e *pathError) Unwrap() error { return e.err }

// pathFinder holds what programPath and servicePath look at, so that
// tests can give their own.
type pathFinder struct {
	exe      string // os.Executable()
	lookPath func(string) (string, error)
	home     string
	tempDirs []string
}

func defaultPathFinder() (pathFinder, error) {
	exe, err := os.Executable()
	if err != nil {
		return pathFinder{}, err
	}
	home, _ := os.UserHomeDir()
	return pathFinder{exe: exe, lookPath: exec.LookPath, home: home, tempDirs: tempDirs()}, nil
}

// tempDirs are folders that a program must not be run from by a service.
func tempDirs() []string {
	ds := []string{os.TempDir(), "/tmp", "/var/tmp", "/private/tmp", "/private/var/tmp", "/var/folders", "/private/var/folders"}
	var out []string
	for _, d := range ds {
		out = append(out, filepath.Clean(d))
		if r, err := filepath.EvalSymlinks(d); err == nil {
			out = append(out, r)
		}
	}
	return out
}

func within(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, dir+"/")
}

func sameFile(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	return err == nil && os.SameFile(fa, fb)
}

// programPath is the path the services run handline by: the one a package
// manager links, which stays when an upgrade replaces the program behind
// it, and not the versioned one it resolves to. A program in a temporary
// folder (go run, a download) is refused.
func (f pathFinder) programPath() (string, error) {
	exe := filepath.Clean(f.exe)
	p := exe
	// handline as found on PATH, when it is this program: on Linux,
	// os.Executable has resolved the links already.
	if lp, err := f.lookPath(name); err == nil && filepath.IsAbs(lp) && sameFile(lp, exe) {
		p = filepath.Clean(lp)
	}
	if versioned(p) {
		found := ""
		for _, c := range brewLinks(p) {
			if sameFile(c, exe) {
				found = c
				break
			}
		}
		if found == "" {
			return "", &pathError{p, errVersionedProgram}
		}
		p = found
	}
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	for _, d := range f.tempDirs {
		if within(p, d) || within(resolved, d) || strings.Contains(resolved, "/go-build") {
			return "", &pathError{p, errTempProgram}
		}
	}
	return p, nil
}

// versioned is a path inside a package manager's store of versions.
func versioned(p string) bool {
	return strings.Contains(p, "/Cellar/") || strings.HasPrefix(p, "/nix/store/")
}

// brewFormula is the Homebrew formula the program at exe came from, or "".
func brewFormula(exe string) string {
	resolved, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return ""
	}
	_, rest, ok := strings.Cut(resolved, "/Cellar/")
	if !ok {
		return ""
	}
	formula, _, _ := strings.Cut(rest, "/")
	return formula
}

// brewLinks are the stable paths Homebrew links a Cellar program from:
// <prefix>/bin/handline and <prefix>/opt/<formula>/bin/handline.
func brewLinks(p string) []string {
	prefix, rest, ok := strings.Cut(p, "/Cellar/")
	if !ok {
		return nil
	}
	formula, _, _ := strings.Cut(rest, "/")
	return []string{
		filepath.Join(prefix, "bin", name),
		filepath.Join(prefix, "opt", formula, "bin", name),
	}
}

// servicePath is PATH for the services. launchd gives a job only
// /usr/bin:/bin:/usr/sbin:/sbin, so code-server and rg from Homebrew
// would not be found. Not the user's whole PATH either: the folders where
// handline, code-server and rg are now, Homebrew's and ~/.local/bin if they
// exist, then the system's. Folders others may change are left out.
func (f pathFinder) servicePath(program string) string {
	var dirs []string
	add := func(d string) {
		if d == "" || !filepath.IsAbs(d) {
			return
		}
		d = filepath.Clean(d)
		for _, t := range f.tempDirs {
			if within(d, t) {
				return
			}
		}
		for _, x := range dirs {
			if x == d {
				return
			}
		}
		fi, err := os.Stat(d)
		if err != nil || !fi.IsDir() || fi.Mode().Perm()&0o002 != 0 && fi.Mode()&fs.ModeSticky == 0 {
			return
		}
		dirs = append(dirs, d)
	}
	add(filepath.Dir(program))
	for _, tool := range []string{"code-server", "rg"} {
		if p, err := f.lookPath(tool); err == nil {
			add(filepath.Dir(p))
		}
	}
	add("/opt/homebrew/bin")
	add("/home/linuxbrew/.linuxbrew/bin")
	if f.home != "" {
		add(filepath.Join(f.home, ".local", "bin"))
	}
	for _, d := range []string{"/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		add(d)
	}
	return strings.Join(dirs, ":")
}

// jobSpecs are the two services, running program.
func jobSpecs(h *state.Home, program, path, home string) []jobSpec {
	env := []envVar{{"PATH", path}}
	termEnv := []envVar{{"PATH", "/usr/bin:/bin:/usr/sbin:/sbin"}}
	// The state folder is passed on only when it is not the default, so
	// the definitions stay the same for most people.
	if def, _ := defaultStateDir(home); h.Dir != def {
		env = append(env, envVar{"HANDLINE_HOME", h.Dir})
		termEnv = append(termEnv, envVar{"HANDLINE_HOME", h.Dir})
	}
	return []jobSpec{
		// term needs no tools: its shells get the system's PATH and then
		// their profile's, and an unchanged definition need not be
		// reloaded, which would end them.
		{Name: jobTerm, Program: program, Args: []string{"term", "--managed"}, Env: termEnv, Log: h.Path(filepath.Join(state.LogsDir, "term.log")), WorkDir: home},
		{Name: jobServe, Program: program, Args: []string{"serve", "--managed"}, Env: env, Log: h.Path(filepath.Join(state.LogsDir, "serve.log")), WorkDir: home},
	}
}

func defaultStateDir(home string) (string, error) {
	if home == "" {
		return "", errors.New("no home folder")
	}
	return filepath.Join(home, state.DirName), nil
}

// newServices is the manager of this system.
func newServices(home string) (services, error) {
	switch runtime.GOOS {
	case "darwin":
		return &launchd{dir: filepath.Join(home, "Library", "LaunchAgents"), uid: os.Getuid(), run: execRunner, gone: 20 * time.Second}, nil
	case "linux":
		u, err := user.Current()
		if err != nil {
			return nil, err
		}
		if _, err := exec.LookPath("systemctl"); err != nil {
			return nil, errors.New(text.NoSystemd)
		}
		// As sd_booted(3) tells: whether systemd runs this computer.
		_, err = os.Stat("/run/systemd/system")
		return newSystemd(home, u.Username, err == nil, execRunner)
	}
	return nil, fmt.Errorf(text.UnsupportedOS, runtime.GOOS)
}

// newSystemd is the user's systemd, if this session reaches it. systemctl
// may be there without: in a container that systemd does not run, or after
// su, which opens no session of the user's.
func newSystemd(home, username string, booted bool, run runner) (services, error) {
	if !booted {
		return nil, errors.New(text.NoSystemd)
	}
	if out, err := run(context.Background(), "systemctl", "--user", "show", "--property=Version"); err != nil {
		why, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
		if why == "" {
			why = err.Error()
		}
		return nil, fmt.Errorf(text.NoUserManager, why)
	}
	// systemd's own default; XDG_CONFIG_HOME in a shell says nothing
	// about the user manager's.
	dir := filepath.Join(home, ".config", "systemd", "user")
	return &systemd{dir: dir, user: username, run: run}, nil
}
