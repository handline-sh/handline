package state

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"sync"
	"syscall"
	"time"
)

// ErrRunning is a socket another process is listening on.
var ErrRunning = errors.New("another process is listening there")

// umaskMu keeps two listens from changing the process's umask at once.
var umaskMu sync.Mutex

// Listen listens on a unix socket in the folder that only this user can
// connect to: mode 0600 from the start, in the 0700 folder, and every
// connection's peer checked to be this user. A socket left by a process
// that did not stop cleanly is replaced; a live one is ErrRunning.
func (h *Home) Listen(name string) (net.Listener, error) {
	path, err := h.SocketPath(name)
	if err != nil {
		return nil, err
	}
	if fi, err := h.root.Lstat(name); err == nil {
		if fi.Mode()&fs.ModeSocket == 0 {
			return nil, &UnsafeError{path, "exists and is not a socket"}
		}
		if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
			c.Close()
			return nil, ErrRunning
		}
		if err := h.root.Remove(name); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	umaskMu.Lock()
	old := syscall.Umask(0o177)
	ln, err := net.Listen("unix", path)
	syscall.Umask(old)
	umaskMu.Unlock()
	if err != nil {
		return nil, err
	}
	fi, err := h.root.Lstat(name)
	if err != nil || fi.Mode()&fs.ModeSocket == 0 || fi.Mode().Perm() != 0o600 || !ownedByMe(fi) {
		ln.Close()
		return nil, &UnsafeError{path, "was not made as expected"}
	}
	return &ownListener{ln.(*net.UnixListener)}, nil
}

// ownListener lets in only processes of this user. The mode of the socket
// says the same; this holds even if the mode were changed.
type ownListener struct{ *net.UnixListener }

func (l *ownListener) Accept() (net.Conn, error) {
	for {
		c, err := l.UnixListener.AcceptUnix()
		if err != nil {
			return nil, err
		}
		if uid, err := peerUID(c); err == nil && uid == os.Geteuid() {
			return c, nil
		}
		c.Close()
	}
}

// Lock takes a lock file in the folder for as long as the process holds
// it, without waiting: false when another process has it. In a folder that
// is missing nobody can have it, and there is nothing to hold.
func (h *Home) Lock(name string) (unlock func(), ok bool, err error) {
	if h.Missing() {
		return func() {}, true, nil
	}
	f, err := h.root.OpenFile(name, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("lock %s: %w", name, err)
	}
	return func() { f.Close() }, true, nil
}
