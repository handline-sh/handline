package term

import (
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
)

// Options says how the service is reached.
type Options struct {
	Auth Auth
	// ClientHeader requires X-IDE-Client: 1 on every request but /healthz.
	ClientHeader bool
	Logger       *log.Logger
	// Version is what /healthz says, so that an update can tell an older
	// service it should not end without asking.
	Version string
	// BrowserHelper is the executable to give shells as BROWSER, empty for
	// none. It runs `handline open-url <url>` to hand a URL to the app.
	BrowserHelper string
}

// Service holds the shells and answers the API.
type Service struct {
	m *manager
	s *server
}

// New starts the service's bookkeeping. Call PrepareProcess first, once,
// before anything else in the process.
func New(o Options) *Service {
	env := os.Environ()
	shell := loginShell(env)
	home, _ := os.UserHomeDir()
	m := newManager(defaultConfig(shell, env, home, o.BrowserHelper), o.Logger)
	return &Service{m: m, s: &server{logger: o.Logger, auth: o.Auth, clientHeader: o.ClientHeader, m: m, version: o.Version}}
}

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.s.ServeHTTP(w, r) }

// Shutdown hangs up every shell, within about 3 s, and says how many were
// running. Connected clients get 1001.
func (s *Service) Shutdown() int { return s.m.shutdown() }

// PrepareProcess makes sure nothing the process inherited reaches a
// shell: descriptors, and signals left ignored.
func PrepareProcess() {
	markFDsCloseOnExec()
	catchInheritedSignals()
}

// catchInheritedSignals undoes what start.sh's nohup and background
// start leave: SIGHUP, and in a non-interactive shell SIGINT and SIGQUIT,
// ignored. An ignored signal stays ignored in every program a shell
// starts, so ^C would do nothing there. A signal the service catches is
// back to its default in a new program. SIGINT and SIGTERM stop the
// service; these are caught and dropped.
func catchInheritedSignals() {
	ch := make(chan os.Signal, 4)
	signal.Notify(ch, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGPIPE, syscall.SIGTSTP, syscall.SIGTTIN, syscall.SIGTTOU)
	go func() {
		for range ch {
		}
	}()
}
