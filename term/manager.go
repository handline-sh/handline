package term

import (
	"context"
	"log"
	"os/exec"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// config holds the limits; tests shorten the times.
type config struct {
	// command makes the shell for a session in cwd.
	command func(cwd string) *exec.Cmd
	home    string
	now     func() time.Time

	ringSize     int           // output kept per session
	maxLag       int           // a client further behind is dropped
	maxRunning   int           // sessions with a running shell
	maxEnded     int           // ended sessions kept for their output
	keepEnded    time.Duration // how long an ended session is kept
	hangupGrace  time.Duration // SIGHUP, then SIGKILL after this
	drainWait    time.Duration // for the last output, after the shell's end
	maxQueued    int           // input bytes waiting for the pty
	clientTTL    time.Duration // how long a client id is remembered
	maxClients   int           // client ids remembered per session
	pingInterval time.Duration
	pingTimeout  time.Duration
	recheck      time.Duration // how often an open socket's session is checked
	nudgeDelay   time.Duration
	closeTimeout time.Duration // close handshake
}

func defaultConfig(shell string, env []string, home string, browserHelper ...string) config {
	shellEnvironment := shellEnv(env, shell, home, browserHelper...)
	return config{
		command: func(cwd string) *exec.Cmd {
			// A login shell: argv[0] starts with '-'.
			return &exec.Cmd{
				Path: shell,
				Args: []string{"-" + filepath.Base(shell)},
				Env:  shellEnvironment,
				Dir:  cwd,
			}
		},
		home:         home,
		now:          time.Now,
		ringSize:     2 << 20,
		maxLag:       1 << 20,
		maxRunning:   16,
		maxEnded:     16,
		keepEnded:    10 * time.Minute,
		hangupGrace:  3 * time.Second,
		drainWait:    2 * time.Second,
		maxQueued:    1 << 20,
		clientTTL:    24 * time.Hour,
		maxClients:   256,
		pingInterval: 10 * time.Second,
		pingTimeout:  30 * time.Second,
		recheck:      60 * time.Second,
		nudgeDelay:   150 * time.Millisecond,
		closeTimeout: 5 * time.Second,
	}
}

type manager struct {
	cfg    config
	logger *log.Logger
	wg     sync.WaitGroup // the sessions' goroutines

	mu       sync.Mutex
	sessions map[string]*session
	starting int
	closing  bool
	stop     chan struct{}
}

func newManager(cfg config, logger *log.Logger) *manager {
	m := &manager{
		cfg:      cfg,
		logger:   logger,
		sessions: map[string]*session{},
		stop:     make(chan struct{}),
	}
	m.wg.Add(1)
	go m.reaper()
	return m
}

func (m *manager) runningLocked() int {
	n := 0
	for _, s := range m.sessions {
		s.mu.Lock()
		if s.running {
			n++
		}
		s.mu.Unlock()
	}
	return n
}

func (m *manager) running() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runningLocked()
}

var errStopping = errStr("the service is stopping")

type errStr string

func (e errStr) Error() string { return string(e) }

// create starts a session, unless maxRunning shells already run.
func (m *manager) create(cwd string, cols, rows int) (*session, error) {
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		return nil, errStopping
	}
	if m.runningLocked()+m.starting >= m.cfg.maxRunning {
		m.mu.Unlock()
		return nil, errTooMany
	}
	m.starting++
	m.mu.Unlock()

	s, err := m.start(cwd, cols, rows)

	m.mu.Lock()
	m.starting--
	if err == nil {
		if m.closing {
			// Shut down while it started.
			m.mu.Unlock()
			s.hangup(m.cfg.hangupGrace)
			return nil, errStopping
		}
		m.sessions[s.id] = s
	}
	m.mu.Unlock()
	if err == nil {
		m.logger.Printf("session %s started", shortID(s.id))
	}
	return s, err
}

func (m *manager) get(id string) *session {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[id]
}

// list gives the sessions, oldest first.
func (m *manager) list() []*session {
	m.mu.Lock()
	out := make([]*session, 0, len(m.sessions))
	for _, s := range m.sessions {
		out = append(out, s)
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].created.Equal(out[j].created) {
			return out[i].created.Before(out[j].created)
		}
		return out[i].id < out[j].id
	})
	return out
}

// remove takes a session out of the list and hangs up its shell. Its
// clients get the exit when the shell has gone.
func (m *manager) remove(id string) bool {
	m.mu.Lock()
	s := m.sessions[id]
	delete(m.sessions, id)
	m.mu.Unlock()
	if s == nil {
		return false
	}
	s.mu.Lock()
	s.removed = true
	s.mu.Unlock()
	m.logger.Printf("session %s: hanging up", shortID(s.id))
	s.hangup(m.cfg.hangupGrace)
	return true
}

// ended is called when a session's shell has gone. Only maxEnded ended
// sessions are kept.
func (m *manager) ended(s *session) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var ended []*session
	for _, o := range m.sessions {
		o.mu.Lock()
		if !o.running {
			ended = append(ended, o)
		}
		o.mu.Unlock()
	}
	if len(ended) <= m.cfg.maxEnded {
		return
	}
	sort.Slice(ended, func(i, j int) bool { return ended[i].endedAt.Before(ended[j].endedAt) })
	for _, o := range ended[:len(ended)-m.cfg.maxEnded] {
		m.forgetLocked(o)
	}
}

// forgetLocked drops an ended session and its clients.
func (m *manager) forgetLocked(s *session) {
	delete(m.sessions, s.id)
	s.mu.Lock()
	s.removed = true
	for c := range s.conns {
		s.dropLocked(c, closeEnded, "ended")
	}
	s.mu.Unlock()
}

// reaper forgets ended sessions after keepEnded.
func (m *manager) reaper() {
	defer m.wg.Done()
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-t.C:
		}
		m.reap()
	}
}

func (m *manager) reap() {
	m.reapEndedBefore(m.cfg.now().Add(-m.cfg.keepEnded))
}

func (m *manager) reapEndedBefore(cutoff time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sessions {
		s.mu.Lock()
		old := !s.running && !s.endedAt.After(cutoff)
		s.mu.Unlock()
		if old {
			m.forgetLocked(s)
		}
	}
}

// shutdown closes every client with 1001 and hangs up every shell, then
// waits for them, killing what is left after hangupGrace. It returns
// within about hangupGrace plus one second, and reports how many shells
// were running.
func (m *manager) shutdown() int {
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		return 0
	}
	m.closing = true
	all := make([]*session, 0, len(m.sessions))
	for _, s := range m.sessions {
		all = append(all, s)
	}
	m.mu.Unlock()
	close(m.stop)

	running := 0
	hungUp := make([]<-chan struct{}, 0, len(all))
	for _, s := range all {
		s.mu.Lock()
		if s.running {
			running++
		}
		for c := range s.conns {
			s.dropLocked(c, closeStopping, "service stopping")
		}
		s.removed = true
		s.mu.Unlock()
		hungUp = append(hungUp, s.hangup(m.cfg.hangupGrace))
	}
	ctx, cancel := context.WithTimeout(context.Background(), m.cfg.hangupGrace+time.Second)
	defer cancel()
	for i, s := range all {
		// The shell, and what ran in front in it: after this the service
		// exits, and nobody would be left to kill that.
		for _, ended := range []<-chan struct{}{s.done, hungUp[i]} {
			select {
			case <-ended:
			case <-ctx.Done():
				m.logger.Printf("session %s: shell did not end in time", shortID(s.id))
			}
		}
	}
	return running
}
