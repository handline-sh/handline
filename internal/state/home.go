// Package state is handline's folder: ~/.handline, or HANDLINE_HOME. It holds
// config.json, devices.json, the unix sockets, the logs and code-server's
// own data. Anyone who can write there can open a shell, so the folder is
// refused unless this user owns it and nobody else can write to it, and
// every file in it is read and written through it without following links
// out.
package state

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// DirName is the folder under the home folder when HANDLINE_HOME is not set.
const DirName = ".handline"

// maxSocketPath is the longest unix socket path that works on macOS (104
// bytes with the terminating NUL); Linux allows 108.
const maxSocketPath = 103

// Home is the state folder, checked.
type Home struct {
	Dir  string
	root *os.Root // nil when Look found no folder
}

// UnsafeError says why a folder is refused.
type UnsafeError struct {
	Path, Why string
}

func (e *UnsafeError) Error() string { return e.Path + ": " + e.Why }

// DefaultDir is HANDLINE_HOME, else ~/.handline.
func DefaultDir() (string, error) {
	if d := os.Getenv("HANDLINE_HOME"); d != "" {
		if !filepath.IsAbs(d) {
			return "", fmt.Errorf("HANDLINE_HOME must be an absolute path")
		}
		return filepath.Clean(d), nil
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(h, DirName), nil
}

// Open checks the folder, making it (0700) if it is missing and its
// parent exists. It refuses a folder that is a link, that another user
// owns, or that others may write to, and one in a parent others may
// write to (unless sticky, as /tmp is): from there they could swap it.
// A folder others may only read is made 0700.
func Open(dir string) (*Home, error) { return open(dir, true) }

// Look is Open for a command that only looks: it does not make a missing
// folder. Such a Home reads as an empty one and cannot be written to.
func Look(dir string) (*Home, error) { return open(dir, false) }

// Missing reports whether Look found no folder.
func (h *Home) Missing() bool { return h.root == nil }

func open(dir string, create bool) (*Home, error) {
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("%s is not an absolute path", dir)
	}
	dir = filepath.Clean(dir)
	parent := filepath.Dir(dir)
	if err := checkAncestors(parent); err != nil {
		return nil, err
	}
	resolved, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return nil, err
	}
	if resolved != parent {
		if err := checkAncestors(resolved); err != nil {
			return nil, err
		}
	}
	fi, err := os.Lstat(dir)
	made := false
	if errors.Is(err, fs.ErrNotExist) && !create {
		return &Home{Dir: dir}, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		err = os.Mkdir(dir, 0o700)
		made = err == nil
		if err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		fi, err = os.Lstat(dir)
	}
	if err != nil {
		return nil, err
	}
	if err := checkOwnDir(dir, fi); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	// The folder opened is the one checked, not one swapped in between.
	now, err := root.Stat(".")
	if err != nil || !os.SameFile(fi, now) {
		root.Close()
		return nil, &UnsafeError{dir, "changed while it was being checked"}
	}
	if fi.Mode().Perm()&0o077 != 0 {
		if err := root.Chmod(".", 0o700); err != nil {
			root.Close()
			return nil, err
		}
	}
	h := &Home{Dir: dir, root: root}
	if made {
		// Only a folder made here is marked: one that was there before
		// may be anything, and uninstall removes only marked ones.
		if err := h.WriteFile(MarkerFile, []byte(markerText)); err != nil {
			root.Close()
			return nil, err
		}
	}
	for _, sub := range []string{LogsDir, CodeServerDir} {
		if err := h.ensureDir(sub); err != nil {
			root.Close()
			return nil, err
		}
	}
	return h, nil
}

// MarkerFile says that handline made the folder: handline uninstall removes a
// folder only when it holds this file, ~/.handline included, since a
// ~/.handline that was there before handline may be anything too.
const MarkerFile = ".handline-state"

const markerText = "This folder holds handline's state. 'handline uninstall' removes it.\n"

// Marked reports whether handline made the folder (it holds MarkerFile).
func (h *Home) Marked() bool {
	b, err := h.ReadFile(MarkerFile)
	return err == nil && string(b) == markerText
}

// CheckMarked checks, just before uninstall removes it, that dir is a
// folder of this user's, not a link, and holds the marker: what is
// removed is the folder as it is now, not as Open saw it when the command
// started.
func CheckMarked(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if err := checkOwnDir(dir, fi); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if now, err := root.Stat("."); err != nil || !os.SameFile(fi, now) {
		return &UnsafeError{dir, "changed while it was being checked"}
	}
	if !(&Home{Dir: dir, root: root}).Marked() {
		return &UnsafeError{dir, "handline did not make it (no " + MarkerFile + ")"}
	}
	return nil
}

// RemoveMarked removes dir after checking, with the folder still open, that
// it is a marked folder of this user's. Every entry is removed through the
// open folder (the marker last, so a partial failure leaves the folder
// removable on retry), and the empty folder itself is checked once more
// before directory-only removal.
func RemoveMarked(dir string) error {
	return removeMarked(dir, nil)
}

func removeMarked(dir string, beforeRmdir func()) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if err := checkOwnDir(dir, fi); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if now, err := root.Stat("."); err != nil || !os.SameFile(fi, now) {
		return &UnsafeError{dir, "changed while it was being checked"}
	}
	if !(&Home{Dir: dir, root: root}).Marked() {
		return &UnsafeError{dir, "handline did not make it (no " + MarkerFile + ")"}
	}
	f, err := root.Open(".")
	if err != nil {
		return err
	}
	entries, err := f.ReadDir(-1)
	f.Close()
	if err != nil {
		return err
	}
	hasMarker := false
	for _, e := range entries {
		if e.Name() == MarkerFile {
			hasMarker = true
			continue
		}
		if err := root.RemoveAll(e.Name()); err != nil {
			return err
		}
	}
	if hasMarker {
		if err := root.Remove(MarkerFile); err != nil {
			return err
		}
	}
	if beforeRmdir != nil {
		beforeRmdir()
	}
	// Verify dir still refers to the open verified directory, and use
	// directory-only rmdir so a replacement file or symlink is never unlinked.
	cur, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !os.SameFile(fi, cur) {
		return &UnsafeError{dir, "changed while it was being removed"}
	}
	return syscall.Rmdir(dir)
}

// Close lets the folder go.
func (h *Home) Close() error {
	if h.Missing() {
		return nil
	}
	return h.root.Close()
}

// Path is the full path of a name in the folder.
func (h *Home) Path(name string) string { return filepath.Join(h.Dir, name) }

// Names in the folder.
const (
	ConfigFile    = "config.json"
	DevicesFile   = "devices.json"
	ControlSocket = "serve.sock"
	TermSocket    = "term.sock"
	IDESocket     = "ide.sock"
	ServeLock     = "serve.lock"
	TermLock      = "term.lock"
	IDELock       = "ide.lock"
	LogsDir       = "logs"
	CodeServerDir = "code-server"
	OpenURLHelper = "open-url"
	// IDEDir holds handline's own managed code-server install: releases/
	// holds each release with its .version, and current is a relative
	// symlink to the active release.
	IDEDir = "ide"
)

// SocketPath is the path of a socket in the folder, refused when it is too
// long for a unix socket.
func (h *Home) SocketPath(name string) (string, error) {
	p := h.Path(name)
	if len(p) > maxSocketPath {
		return "", &UnsafeError{p, fmt.Sprintf("is %d bytes, too long for a unix socket (%d at most); choose a shorter HANDLINE_HOME", len(p), maxSocketPath)}
	}
	return p, nil
}

// ensureDir makes a folder of ours in the folder, or checks the one there.
func (h *Home) ensureDir(name string) error {
	err := h.root.Mkdir(name, 0o700)
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	fi, err := h.root.Lstat(name)
	if err != nil {
		return err
	}
	return checkOwnDir(h.Path(name), fi)
}

// EnsureDir makes a folder (and its parents) under the folder, 0700.
func (h *Home) EnsureDir(name string) (string, error) {
	if err := h.root.MkdirAll(name, 0o700); err != nil {
		return "", err
	}
	fi, err := h.root.Lstat(name)
	if err != nil {
		return "", err
	}
	if err := checkOwnDir(h.Path(name), fi); err != nil {
		return "", err
	}
	return h.Path(name), nil
}

func checkOwnDir(path string, fi fs.FileInfo) error {
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		return &UnsafeError{path, "is a symbolic link"}
	case !fi.IsDir():
		return &UnsafeError{path, "is not a folder"}
	case !ownedByMe(fi):
		return &UnsafeError{path, "belongs to another user"}
	case fi.Mode().Perm()&0o022 != 0:
		return &UnsafeError{path, fmt.Sprintf("may be changed by other users (mode %04o)", fi.Mode().Perm())}
	}
	return nil
}

// checkAncestors checks each folder from parent up to /: another user must
// not be able to change it (a sticky folder such as /tmp excepted), nor own
// it. A link in the path is allowed only when root or this user made it, and
// its target is checked as a folder in its own right.
func checkAncestors(parent string) error {
	for a := filepath.Clean(parent); ; a = filepath.Dir(a) {
		fi, err := os.Lstat(a)
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			st, ok := fi.Sys().(*syscall.Stat_t)
			if !ok || (st.Uid != 0 && int(st.Uid) != os.Geteuid()) {
				return &UnsafeError{a, "is a symbolic link owned by another user"}
			}
			target, err := os.Stat(a)
			if err != nil {
				return err
			}
			if err := checkParent(a, target); err != nil {
				return err
			}
		} else if err := checkParent(a, fi); err != nil {
			return err
		}
		if a == "/" || a == filepath.Dir(a) {
			return nil
		}
	}
}

func checkParent(path string, fi fs.FileInfo) error {
	if !fi.IsDir() {
		return &UnsafeError{path, "is not a folder"}
	}
	if fi.Mode().Perm()&0o022 != 0 && fi.Mode()&fs.ModeSticky == 0 {
		return &UnsafeError{path, fmt.Sprintf("may be changed by other users (mode %04o)", fi.Mode().Perm())}
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if ok && st.Uid != 0 && int(st.Uid) != os.Geteuid() {
		return &UnsafeError{path, "belongs to another user"}
	}
	return nil
}

func ownedByMe(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}
