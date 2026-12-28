package term

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/creack/pty"
	"sync"
)

// A session is one shell in a pseudo-terminal. Its output goes into a ring
// with absolute offsets, which every client reads at its own pace; the pty
// is read all the time, whoever is connected. Input from clients goes
// through a bounded queue to a writer of its own, so a program that does
// not read its input blocks nothing but that writer.
type session struct {
	m        *manager
	id       string
	created  time.Time
	startCwd string
	name     string // the shell's name, the title until the program sets one
	cmd      *exec.Cmd
	pid      int
	pty      *os.File

	readDone chan struct{} // the pty reader stopped
	done     chan struct{} // the shell was reaped and the pty closed

	mu           sync.Mutex
	ring         *ring
	vt           *tracker
	lastOutput   time.Time
	cols, rows   int
	running      bool
	reaped       bool
	exitCode     *int
	endedAt      time.Time
	removed      bool
	conns        map[*conn]struct{}
	clients      map[string]*clientState
	openURLTimes []time.Time
	queue        []inputItem
	queued       int
	inputOpen    bool
	queueWake    chan struct{} // cap 1: the writer has work
	spaceGen     chan struct{} // closed whenever the queue shrinks
	nudging      bool
	proc         procCache
}

// clientState is what the service remembers about one client id, across
// its connections.
type clientState struct {
	id       string
	accepted uint64 // last input sequence number taken into the queue
	written  uint64 // last one written to the pty
	lastSeen time.Time
	conn     *conn // the current connection, if any
}

type inputItem struct {
	client *clientState
	seq    uint64
	data   []byte
}

type procCache struct {
	at  time.Time
	cwd string
	fg  string
}

var errTooMany = errors.New("too many sessions")

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// shortID is what the log shows of an id.
func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// start runs the shell in a new pty.
func (m *manager) start(cwd string, cols, rows int) (*session, error) {
	cmd := m.cfg.command(cwd)
	ptmx, tty, err := pty.Open()
	if err != nil {
		return nil, err
	}
	// The master moves to non-blocking mode under Go's poller, so that
	// closing it wakes a reader or writer stuck on it. pty.Open leaves it
	// blocking; a duplicate gets the new mode.
	nfd, _, errno := syscall.Syscall(syscall.SYS_FCNTL, ptmx.Fd(), syscall.F_DUPFD_CLOEXEC, 3)
	ptmx.Close()
	if errno != 0 {
		tty.Close()
		return nil, errno
	}
	if err := syscall.SetNonblock(int(nfd), true); err != nil {
		syscall.Close(int(nfd))
		tty.Close()
		return nil, err
	}
	master := os.NewFile(nfd, "ptmx")
	if err := setWinsize(master, cols, rows); err != nil {
		master.Close()
		tty.Close()
		return nil, err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
	// Its own session, with the pty as controlling terminal (fd 0 in the
	// child).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	id := newID()
	// A fresh slice: cmd.Env may be a shared environment reused by every
	// session, and this session's id belongs to it alone.
	env := make([]string, 0, len(cmd.Env)+1)
	for _, kv := range cmd.Env {
		if strings.HasPrefix(kv, "HANDLINE_TERM_SESSION=") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env, "HANDLINE_TERM_SESSION="+id)
	err = cmd.Start()
	tty.Close()
	if err != nil {
		master.Close()
		return nil, err
	}
	now := m.cfg.now()
	s := &session{
		m:          m,
		id:         id,
		created:    now,
		startCwd:   cwd,
		name:       filepath.Base(cmd.Path),
		cmd:        cmd,
		pid:        cmd.Process.Pid,
		pty:        master,
		readDone:   make(chan struct{}),
		done:       make(chan struct{}),
		ring:       newRing(m.cfg.ringSize),
		vt:         newTracker(),
		lastOutput: now,
		cols:       cols,
		rows:       rows,
		running:    true,
		conns:      map[*conn]struct{}{},
		clients:    map[string]*clientState{},
		inputOpen:  true,
		queueWake:  make(chan struct{}, 1),
		spaceGen:   make(chan struct{}),
	}
	m.wg.Add(3)
	go s.readLoop()
	go s.writeLoop()
	go s.waitLoop()
	return s, nil
}

// winsize is struct winsize.
type winsize struct {
	rows, cols, x, y uint16
}

func setWinsize(f *os.File, cols, rows int) error {
	ws := winsize{rows: uint16(rows), cols: uint16(cols)}
	sc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var errno syscall.Errno
	if err := sc.Control(func(fd uintptr) {
		_, _, errno = syscall.Syscall(syscall.SYS_IOCTL, fd, uintptr(syscall.TIOCSWINSZ), uintptr(unsafe.Pointer(&ws)))
	}); err != nil {
		return err
	}
	if errno != 0 {
		return errno
	}
	return nil
}

// recoverSession turns a panic in one of the session's goroutines into the
// end of this session only.
func (s *session) recoverSession(where string) {
	if p := recover(); p != nil {
		s.m.logger.Printf("session %s: panic in %s: %T\n%s", shortID(s.id), where, p, debug.Stack())
		s.kill()
		s.pty.Close()
	}
}

// testHookOutput, when set by a test, sees every chunk of output.
var testHookOutput func(*session, []byte)

func (s *session) readLoop() {
	defer s.m.wg.Done()
	defer close(s.readDone)
	defer s.recoverSession("the pty reader")
	buf := make([]byte, 32<<10)
	for {
		n, err := s.pty.Read(buf)
		if n > 0 {
			s.output(buf[:n])
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			s.drain(buf)
			return
		}
		if err != nil {
			return
		}
	}
}

// maxLeft is more than any system holds of what was written to a terminal
// and not read yet.
const maxLeft = 1 << 20

// drain reads what the shell left in the terminal when it ended, without
// waiting for more: once the terminal has nothing to give, everything the
// shell wrote has been read. Linux hands over what is still on its way to
// this end before it says so. A program the shell left behind may go on
// writing, so there is a bound.
func (s *session) drain(buf []byte) {
	sc, err := s.pty.SyscallConn()
	if err != nil {
		return
	}
	for left := maxLeft; left > 0; {
		n := 0
		if cerr := sc.Control(func(fd uintptr) { n, err = syscall.Read(int(fd), buf) }); cerr != nil {
			return
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if n <= 0 {
			return
		}
		s.output(buf[:n])
		left -= n
	}
}

func (s *session) output(p []byte) {
	if testHookOutput != nil {
		testHookOutput(s, p)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ring.write(p)
	titleChanged := s.vt.feed(p)
	start := s.ring.start()
	s.vt.prune(start)
	s.lastOutput = s.m.cfg.now()
	end := s.ring.end
	for c := range s.conns {
		// A client this far behind would hold the shell back or lose
		// output; it reconnects with from instead. A replay may start
		// further back; the client is judged once it has caught up, or
		// when what it still needs falls out of the ring.
		behind := end - c.sent
		if behind <= int64(s.m.cfg.maxLag) {
			c.caughtUp = true
		}
		if (c.caughtUp && behind > int64(s.m.cfg.maxLag)) || c.sent < start {
			s.dropLocked(c, closeTooSlow, "too slow")
			continue
		}
		if titleChanged {
			c.titleMsg = true
		}
		c.wakeup()
	}
}

func (s *session) writeLoop() {
	defer s.m.wg.Done()
	defer func() {
		// Whatever is still queued can never be written: drop it, and
		// wake anyone waiting for room.
		s.mu.Lock()
		s.inputOpen = false
		s.queue, s.queued = nil, 0
		close(s.spaceGen)
		s.spaceGen = make(chan struct{})
		s.mu.Unlock()
	}()
	defer s.recoverSession("the pty writer")
	for {
		s.mu.Lock()
		for len(s.queue) == 0 && s.inputOpen {
			s.mu.Unlock()
			select {
			case <-s.queueWake:
			case <-s.readDone:
				// The pty is gone; nothing more can be written.
				return
			}
			s.mu.Lock()
		}
		if !s.inputOpen {
			s.mu.Unlock()
			return
		}
		item := s.queue[0]
		s.queue[0] = inputItem{}
		s.queue = s.queue[1:]
		s.mu.Unlock()

		err := writeAll(s.pty, item.data)

		s.mu.Lock()
		s.queued -= len(item.data)
		close(s.spaceGen)
		s.spaceGen = make(chan struct{})
		if err == nil && item.seq > item.client.written {
			item.client.written = item.seq
			if c := item.client.conn; c != nil {
				c.wakeup()
			}
		}
		s.mu.Unlock()
		if err != nil {
			return
		}
	}
}

func writeAll(f *os.File, p []byte) error {
	for len(p) > 0 {
		n, err := f.Write(p)
		if err != nil {
			return err
		}
		p = p[n:]
	}
	return nil
}

// waitLoop reaps the shell, lets the rest of its output arrive, and marks
// the session ended.
func (s *session) waitLoop() {
	defer s.m.wg.Done()
	defer close(s.done)
	defer s.recoverSession("the shell waiter")
	_ = s.cmd.Wait()
	s.mu.Lock()
	s.reaped = true
	s.mu.Unlock()
	var code *int
	if ws, ok := s.cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Exited() {
		c := ws.ExitStatus()
		code = &c
	}
	// macOS revokes the terminal when the shell, its session leader,
	// exits. On Linux it stays open for as long as a program the shell left
	// behind has it, so the reader is told to read what is there and stop.
	// Should that hang, the pty is closed anyway.
	_ = s.pty.SetReadDeadline(time.Now())
	select {
	case <-s.readDone:
	case <-time.After(s.m.cfg.drainWait):
	}
	s.pty.Close()
	<-s.readDone

	s.mu.Lock()
	s.running = false
	s.exitCode = code
	s.endedAt = s.m.cfg.now()
	s.inputOpen = false
	select {
	case s.queueWake <- struct{}{}:
	default:
	}
	for c := range s.conns {
		c.wakeup()
	}
	s.mu.Unlock()
	if code != nil {
		s.m.logger.Printf("session %s ended: exit %d", shortID(s.id), *code)
	} else {
		s.m.logger.Printf("session %s ended: signal", shortID(s.id))
	}
	s.m.ended(s)
}

// hangup sends SIGHUP to the shell's process group and the terminal's
// foreground group, and SIGKILL after grace to what is left of them: the
// shell usually goes at once, and a program in it that ignores SIGHUP must
// not outlive it. Jobs in other groups (nohup, &) are left alone, as when
// a terminal window closes. The channel closes when both groups are gone
// or were killed.
func (s *session) hangup(grace time.Duration) <-chan struct{} {
	groups := s.signal(syscall.SIGHUP)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		deadline := time.Now().Add(grace)
		for {
			// Looked at often, so that a group seen gone is never
			// signalled later, when its number may be someone else's.
			groups = slices.DeleteFunc(groups, func(g int) bool { return syscall.Kill(-g, 0) != nil })
			if len(groups) == 0 {
				break
			}
			if time.Now().After(deadline) {
				for _, g := range groups {
					_ = syscall.Kill(-g, syscall.SIGKILL)
				}
				break
			}
			time.Sleep(min(50*time.Millisecond, grace))
		}
		// The shell itself, should it have moved to another group.
		select {
		case <-s.done:
		case <-time.After(time.Until(deadline)):
			s.kill()
		}
	}()
	return finished
}

func (s *session) kill() { s.signal(syscall.SIGKILL) }

// signal reaches the shell's process group and the terminal's foreground
// group, and returns them.
func (s *session) signal(sig syscall.Signal) []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Once reaped, the pid may belong to someone else.
	if s.reaped {
		return nil
	}
	groups := []int{s.pid}
	_ = syscall.Kill(-s.pid, sig)
	_ = syscall.Kill(s.pid, sig)
	if fg := foregroundGroup(s.pty); fg > 1 && fg != s.pid {
		_ = syscall.Kill(-fg, sig)
		groups = append(groups, fg)
	}
	return groups
}

const (
	openURLWindow  = 10 * time.Second
	openURLBurst   = 5
	openURLPending = openURLBurst
)

// openURL queues a URL for every attached client whose pending list has
// room, and reports delivered true when it was queued for at least one of
// them. Earlier accepted URLs are never evicted from a full list. It is
// live only: nothing is written to the ring or kept for a client that
// connects later. Every accepted request counts against the session's
// limit, even one with nobody attached, so a runaway shell cannot flood
// the service.
func (s *session) openURL(rawURL string) (delivered, rateLimited bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running || s.removed {
		return false, false
	}
	now := s.m.cfg.now()
	cutoff := now.Add(-openURLWindow)
	kept := s.openURLTimes[:0]
	for _, t := range s.openURLTimes {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	s.openURLTimes = kept
	if len(s.openURLTimes) >= openURLBurst {
		return false, true
	}
	s.openURLTimes = append(s.openURLTimes, now)
	for c := range s.conns {
		if c.closed || len(c.pendingURLs) >= openURLPending {
			continue
		}
		c.pendingURLs = append(c.pendingURLs, rawURL)
		c.wakeup()
		delivered = true
	}
	return delivered, false
}

// --- state for clients ----------------------------------------------------

// title is the program's title, else the shell's name.
func (s *session) titleLocked() string {
	if s.vt.title != "" {
		return s.vt.title
	}
	return s.name
}

type sessionJSON struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	Cwd        string `json:"cwd"`
	Created    string `json:"created"`
	LastOutput string `json:"lastOutput"`
	Cols       int    `json:"cols"`
	Rows       int    `json:"rows"`
	Running    bool   `json:"running"`
	ExitCode   *int   `json:"exitCode"`
	Clients    int    `json:"clients"`
	Foreground string `json:"foreground"`
}

func formatTime(t time.Time) string {
	return t.UTC().Truncate(time.Second).Format(time.RFC3339)
}

// infoLocked describes the session. The folder and the foreground program
// are looked up at most once a second.
func (s *session) infoLocked() sessionJSON {
	now := s.m.cfg.now()
	if s.running && now.Sub(s.proc.at) >= time.Second {
		s.proc.at = now
		if cwd := processCwd(s.pid); cwd != "" {
			s.proc.cwd = cwd
		}
		s.proc.fg = processName(foregroundGroup(s.pty))
	}
	cwd := s.proc.cwd
	if cwd == "" {
		cwd = s.startCwd
	}
	fg := s.proc.fg
	if !s.running {
		fg = ""
	}
	return sessionJSON{
		ID:         s.id,
		Title:      s.titleLocked(),
		Cwd:        cwd,
		Created:    formatTime(s.created),
		LastOutput: formatTime(s.lastOutput),
		Cols:       s.cols,
		Rows:       s.rows,
		Running:    s.running,
		ExitCode:   s.exitCode,
		Clients:    len(s.conns),
		Foreground: fg,
	}
}

func (s *session) info() sessionJSON {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.infoLocked()
}

// setSizeLocked changes the terminal's size for everyone and tells the
// other clients.
func (s *session) setSizeLocked(cols, rows int, from *conn) {
	if cols == s.cols && rows == s.rows {
		return
	}
	s.cols, s.rows = cols, rows
	if s.running && !s.nudging {
		_ = setWinsize(s.pty, cols, rows)
	}
	for c := range s.conns {
		if c != from {
			c.sizeMsg = true
			c.wakeup()
		}
	}
}

// nudgeLocked makes a full-screen program draw its screen again, by
// changing the size for a moment: a client whose replay was cut short has
// only part of it.
func (s *session) nudgeLocked() {
	if s.nudging || !s.running {
		return
	}
	s.nudging = true
	cols, rows := s.cols, s.rows-1
	if rows < 2 {
		rows = s.rows + 1
	}
	_ = setWinsize(s.pty, cols, rows)
	time.AfterFunc(s.m.cfg.nudgeDelay, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.nudging = false
		if s.running {
			_ = setWinsize(s.pty, s.cols, s.rows)
		}
	})
}

// pruneClientsLocked forgets client ids not seen for clientTTL, and the
// least recently seen ones beyond maxClients.
func (s *session) pruneClientsLocked() {
	now := s.m.cfg.now()
	for id, c := range s.clients {
		if c.conn == nil && now.Sub(c.lastSeen) > s.m.cfg.clientTTL {
			delete(s.clients, id)
		}
	}
	for len(s.clients) > s.m.cfg.maxClients {
		var oldest *clientState
		for _, c := range s.clients {
			if c.conn == nil && (oldest == nil || c.lastSeen.Before(oldest.lastSeen)) {
				oldest = c
			}
		}
		if oldest == nil {
			return
		}
		delete(s.clients, oldest.id)
	}
}
