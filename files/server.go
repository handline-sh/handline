// Package files is the app's file service: browse, search and preview
// files under the configured folders, and save a file the app edited.
// API.md is the contract.
//
// How a request is authorised is passed in: host/start.sh's tn-files asks
// code-server about the session cookie; handline's gate has decided before
// the request gets here.
package files

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// prefix is where Tailscale Serve mounts the service. Serve strips the
	// mount and puts the target's path back, so requests arrive with it.
	prefix = "/__ide/v1"
	// healthPath answers on the loopback address only: Serve forwards
	// nothing outside /__ide here.
	healthPath = "/healthz"

	// opTimeout bounds one piece of file system work. macOS may hold a read
	// of a protected folder until someone answers a privacy prompt on the
	// Mac, and a sleeping or vanished volume can hang too.
	opTimeout = 10 * time.Second
	// opsPerRoot bounds the reads running at once in one root, counting
	// ones that hang, so a stuck folder cannot pile up threads.
	opsPerRoot = 8
	// rootTimeout bounds the look at one root in /roots: a root that
	// answers later is left out of that answer, so one folder stuck behind
	// a question macOS asks on the Mac does not keep the app from the
	// others.
	rootTimeout = 1500 * time.Millisecond
	// lateAnswerFor is how long the answer of a look at a root that came
	// after rootTimeout is used by the next /roots: long enough for the
	// app's next ask, which comes 3 to 10 s later while one is pending,
	// and short enough that a folder revoked since is noticed soon.
	lateAnswerFor = 30 * time.Second

	maxPathLen  = 4096
	maxQueryLen = 1000
)

// Auth decides whether a request may be served, after the checks API.md
// makes on the request itself.
type Auth interface {
	// SignedIn reports whether r may be served. An error means it could
	// not be decided, and is answered 502 host_error.
	SignedIn(r *http.Request) (bool, error)
}

// Trusted lets every request in: for a caller that has decided already.
type Trusted struct{}

func (Trusted) SignedIn(*http.Request) (bool, error) { return true, nil }

// Config says how the service is reached and what it serves.
type Config struct {
	Auth Auth
	// ClientHeader requires X-IDE-Client: 1 on every request. handline's gate
	// checks the header itself and removes it before passing a request on.
	ClientHeader bool
	// RootsFile and DefaultRoot are host/start.sh's: a file listing the
	// folders, read again when it changes, or one folder without it.
	RootsFile   string
	DefaultRoot string
	// Folders, when set, replaces both: it is asked for the folders on
	// every look, and log lines then name no folder.
	Folders func() []string
	// Pending, when set, says that something in the folders cannot be
	// read yet although the roots answered, as /roots then tells the app:
	// handline knows when macOS is asking about a guarded folder inside a
	// root. /roots waits for it, so it must answer within a few seconds.
	Pending func() bool
	RgPath  string
	Logger  *log.Logger
}

type server struct {
	logger       *log.Logger
	auth         Auth
	clientHeader bool
	roots        *roots
	search       *searcher
	hashes       *hashCache
	routes       map[string]func(http.ResponseWriter, *http.Request) error

	opTimeout time.Duration
	gatesMu   sync.Mutex
	gates     map[string]chan struct{}

	rootTimeout time.Duration
	// readable is checkReadable; tests make it slow.
	readable func(dir string) error
	checksMu sync.Mutex
	checks   map[string]*rootCheck // by root path: the look running now, or a late answer
	// lateAnswerFor is how long an answer that came after its requests
	// stopped waiting is good for the next request.
	lateAnswerFor time.Duration
	pending       func() bool

	saveSlots   chan struct{}
	fileLocks   *fileLocks
	bodyIdle    time.Duration
	bodyTimeout time.Duration
	// saveHook, for tests, runs at the named steps of a save; an error
	// from it fails the save there.
	saveHook func(step string) error
	// swap is swapNames; tests take it away, as on a volume without it.
	swap func(dfd int, a, b string) error
	// now is the clock, and fileTime a time as the file system gives it,
	// in ns. Tests make the file system's clock stand still, as Linux's
	// does for a few milliseconds at a time.
	now      func() time.Time
	fileTime func(ns int64) int64
}

// New makes the service.
func New(c Config) http.Handler { return newServer(c) }

func newServer(c Config) *server {
	r := newRoots(c.RootsFile, c.DefaultRoot, c.Logger)
	r.folders = c.Folders
	s := &server{
		logger:       c.Logger,
		auth:         c.Auth,
		clientHeader: c.ClientHeader,
		roots:        r,
		search:       newSearcher(c.RgPath, c.Logger),
		hashes:       newHashCache(),
		opTimeout:    opTimeout,
		gates:        map[string]chan struct{}{},
		rootTimeout:  rootTimeout,
		readable:     checkReadable,
		checks:       map[string]*rootCheck{},

		saveSlots:   make(chan struct{}, maxSaves),
		fileLocks:   &fileLocks{m: map[lockKey]*fileLock{}},
		bodyIdle:    bodyIdle,
		bodyTimeout: bodyTimeout,

		swap:     swapNames,
		now:      time.Now,
		fileTime: func(ns int64) int64 { return ns },
	}
	s.lateAnswerFor, s.pending = lateAnswerFor, c.Pending
	s.routes = map[string]func(http.ResponseWriter, *http.Request) error{
		prefix + "/roots":     s.serveRoots,
		prefix + "/list":      s.serveList,
		prefix + "/find":      s.serveFind,
		prefix + "/find-dirs": s.serveFindDirs,
		prefix + "/grep":      s.serveGrep,
		prefix + "/stat":      s.serveStat,
		prefix + "/raw":       s.serveRaw,
		prefix + "/file":      s.serveFile,
	}
	return s
}

// apiError is an answer from the table in API.md.
type apiError struct {
	status  int
	code    string
	message string
}

func (e *apiError) Error() string { return e.code + ": " + e.message }

func errBadRequest(format string, a ...any) *apiError {
	return &apiError{http.StatusBadRequest, "bad_request", fmt.Sprintf(format, a...)}
}

var (
	errSignedOut = &apiError{http.StatusUnauthorized, "signed_out", "Not signed in to code-server."}
	errNotFound  = &apiError{http.StatusNotFound, "not_found", "No such file or folder."}
	errNoRoot    = &apiError{http.StatusNotFound, "not_found", "No such root."}
	errForbidden = &apiError{http.StatusForbidden, "forbidden", "The computer refused to read this."}
	errStuck     = &apiError{http.StatusForbidden, "forbidden",
		"The computer did not finish reading this in time. " + whyStuck(runtime.GOOS)}
	errNotFile  = &apiError{http.StatusConflict, "wrong_type", "This is not a file."}
	errNotDir   = &apiError{http.StatusConflict, "wrong_type", "This is not a folder."}
	errTooLarge = &apiError{http.StatusRequestEntityTooLarge, "too_large", "The file is over 20 MB."}
	errBusy     = &apiError{http.StatusServiceUnavailable, "busy", "Too many searches at once. Try again."}
	errInternal = &apiError{http.StatusInternalServerError, "internal", "Something went wrong on the computer."}
	// errCancelled is logged when the client went away; nobody reads it.
	errCancelled = &apiError{499, "cancelled", "The request was cancelled."}
	errNoRg      = &apiError{http.StatusBadGateway, "host_error", "ripgrep was not found on the computer."}
	errOrigin    = &apiError{http.StatusForbidden, "forbidden", "Requests from web pages may not write files."}
)

// whyStuck is why the disk may take so long. Only macOS holds a read or a
// write while it asks someone about it.
func whyStuck(goos string) string {
	if goos == "darwin" {
		return "macOS may be asking for permission on the computer's screen, or the disk is not answering."
	}
	return "The disk may not be answering."
}

// changedError is 412 changed, with the file's present version when it
// has one.
type changedError struct{ version string }

func (e *changedError) Error() string { return "changed" }

// setSafetyHeaders marks every answer as data that must never run as a page
// on code-server's origin.
func setSafetyHeaders(h http.Header) {
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		status = http.StatusInternalServerError
		body = []byte(`{"error":"internal","message":"could not encode the answer"}`)
	}
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(body)+1))
	w.WriteHeader(status)
	_, _ = w.Write(append(body, '\n'))
}

func writeError(w http.ResponseWriter, err error) {
	var e *apiError
	var ce *changedError
	switch {
	case errors.As(err, &ce):
		e = &apiError{http.StatusPreconditionFailed, "changed", "The file is not what the save expected: it was changed, made or removed since it was read."}
	case errors.As(err, &e):
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		e = errCancelled
	default:
		e = errInternal
	}
	h := w.Header()
	for _, k := range []string{"Etag", "Last-Modified", "Content-Disposition", "X-Ide-Kind", "Accept-Ranges", "Content-Range"} {
		h.Del(k)
	}
	body := map[string]string{"error": e.code, "message": e.message}
	if ce != nil && ce.version != "" {
		body["version"] = ce.version
	}
	writeJSON(w, e.status, body)
}

// statusWriter remembers the status for the log line.
type statusWriter struct {
	http.ResponseWriter
	status  int
	written bool
}

func (w *statusWriter) WriteHeader(code int) {
	if !w.written {
		w.status, w.written = code, true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if !w.written {
		w.status, w.written = http.StatusOK, true
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// endpoint names the route for the log without the query.
func endpoint(p string) string {
	if p == healthPath {
		return p
	}
	if strings.HasPrefix(p, prefix+"/") {
		switch rest := p[len(prefix):]; rest {
		case "/roots", "/list", "/find", "/find-dirs", "/grep", "/stat", "/raw", "/file":
			return rest
		}
	}
	return "other"
}

func (s *server) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	start := time.Now()
	w := &statusWriter{ResponseWriter: rw}
	defer func() {
		if p := recover(); p != nil {
			if p == http.ErrAbortHandler {
				panic(p)
			}
			s.logger.Printf("panic in %s: %T\n%s", endpoint(r.URL.Path), p, debug.Stack())
			if !w.written {
				setSafetyHeaders(w.Header())
				writeError(w, errInternal)
			}
		}
		// Method, endpoint, status, duration. Never the query, cookies or
		// file contents.
		status := w.status
		if !w.written {
			status = http.StatusOK
		}
		s.logger.Printf("%s %s %d %s", r.Method, endpoint(r.URL.Path), status, time.Since(start).Round(time.Microsecond))
	}()
	setSafetyHeaders(w.Header())
	if err := s.handle(w, r); err != nil {
		writeError(w, err)
	}
}

// methods lists what an endpoint answers to: PUT on /file, which writes,
// and GET and HEAD everywhere else.
func methods(p string) []string {
	if p == prefix+"/file" {
		return []string{http.MethodPut}
	}
	return []string{http.MethodGet, http.MethodHead}
}

func (s *server) handle(w http.ResponseWriter, r *http.Request) error {
	if allowed := methods(r.URL.Path); !slices.Contains(allowed, r.Method) {
		w.Header().Set("Allow", strings.Join(allowed, ", "))
		return &apiError{http.StatusMethodNotAllowed, "bad_request", "Only " + strings.Join(allowed, " and ") + "."}
	}
	if r.URL.Path == healthPath {
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	if s.clientHeader && r.Header.Get("X-IDE-Client") != "1" {
		return errBadRequest("The X-IDE-Client header is missing.")
	}
	// Browsers send Origin with every PUT and the app never does: a page
	// on code-server's origin, or any other, cannot write. Checked before
	// the body is read or code-server is asked.
	if _, ok := r.Header["Origin"]; ok && r.Method == http.MethodPut {
		return errOrigin
	}
	switch ok, err := s.auth.SignedIn(r); {
	case err != nil && r.Context().Err() != nil:
		return errCancelled
	case err != nil:
		s.logger.Printf("could not ask code-server about the session: %v", err)
		return &apiError{http.StatusBadGateway, "host_error", "code-server could not be asked whether you are signed in."}
	case !ok:
		return errSignedOut
	}
	h, ok := s.routes[r.URL.Path]
	if !ok {
		return &apiError{http.StatusNotFound, "not_found", "No such endpoint."}
	}
	return h(w, r)
}

// query reads the parameters, refusing a query string that does not parse
// or repeats a name.
func query(r *http.Request) (url.Values, error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, errBadRequest("The query string does not parse.")
	}
	for k, v := range q {
		if len(v) > 1 {
			return nil, errBadRequest("%q is given more than once.", k)
		}
	}
	return q, nil
}

// intParam reads an optional whole number in [lo, hi].
func intParam(q url.Values, name string, def, lo, hi int) (int, error) {
	if !q.Has(name) {
		return def, nil
	}
	n, err := strconv.Atoi(q.Get(name))
	if err != nil || n < lo || n > hi {
		return 0, errBadRequest("%s must be a whole number from %d to %d.", name, lo, hi)
	}
	return n, nil
}

// rootParam finds the root named by the root parameter.
func (s *server) rootParam(q url.Values) (rootEntry, error) {
	id := q.Get("root")
	if id == "" {
		return rootEntry{}, errBadRequest("root is missing.")
	}
	e, ok := s.roots.lookup(id)
	if !ok {
		return rootEntry{}, errNoRoot
	}
	return e, nil
}

// pathParam reads path: relative to the root, '/' separated, "" for the
// root itself, never absolute and never with "." or ".." parts. It returns
// the name to use with os.Root ("." for the root).
func pathParam(q url.Values) (string, error) {
	return cleanRelPath(q.Get("path"))
}

func cleanRelPath(p string) (string, error) {
	if p == "" {
		return ".", nil
	}
	if len(p) > maxPathLen {
		return "", errBadRequest("path is too long.")
	}
	if !utf8.ValidString(p) || strings.ContainsRune(p, 0) {
		return "", errBadRequest("path must be UTF-8 without NUL.")
	}
	if strings.HasPrefix(p, "/") {
		return "", errBadRequest("path must be relative to the root.")
	}
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." {
			return "", errBadRequest("path must not have empty, \".\" or \"..\" parts.")
		}
	}
	return p, nil
}

// gate returns the semaphore for one root.
func (s *server) gate(key string) chan struct{} {
	s.gatesMu.Lock()
	defer s.gatesMu.Unlock()
	g, ok := s.gates[key]
	if !ok {
		g = make(chan struct{}, opsPerRoot)
		s.gates[key] = g
	}
	return g
}

// fsRun runs fn, which touches the file system under root, on its own
// goroutine and waits at most s.opTimeout for it. A call that hangs keeps
// its slot in the root's gate until it returns, so a stuck folder holds a
// few threads at most, and its result, if it ever comes, goes to discard.
func fsRun[T any](s *server, ctx context.Context, root string, fn func() (T, error), discard func(T)) (T, error) {
	return fsRunOp(s, ctx, root, func(*fsOp) (T, error) { return fn() }, discard)
}

// fsOp is shared by file system work and the request waiting for it. Work
// that changes something calls commit right before its last step: after
// that the request can no longer call it off, and if it gives up anyway it
// must say the outcome is unknown.
type fsOp struct {
	mu         sync.Mutex
	abandoned  bool
	committing bool
	gone       chan struct{} // closed when the request gives up
}

// commit reports whether the request still waits; if so, the work may
// take its last step and the request will not call it off.
func (o *fsOp) commit() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.abandoned {
		return false
	}
	o.committing = true
	return true
}

// abandon is the request giving up. It reports whether the work had
// already begun its last step.
func (o *fsOp) abandon() (committing bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.abandoned {
		o.abandoned = true
		close(o.gone)
	}
	return o.committing
}

// fsRunOp is fsRun for work that needs to know whether the request is
// still waiting. A timeout after the work committed is errUnknown.
func fsRunOp[T any](s *server, ctx context.Context, root string, fn func(*fsOp) (T, error), discard func(T)) (T, error) {
	var zero T
	g := s.gate(root)
	timer := time.NewTimer(s.opTimeout)
	defer timer.Stop()
	select {
	case g <- struct{}{}:
	case <-timer.C:
		return zero, errStuck
	case <-ctx.Done():
		return zero, ctx.Err()
	}

	type result struct {
		v   T
		err error
	}
	ch := make(chan result, 1)
	op := &fsOp{gone: make(chan struct{})}
	go func() {
		defer func() { <-g }()
		var res result
		func() {
			defer func() {
				if p := recover(); p != nil {
					s.logger.Printf("panic in file system work: %T\n%s", p, debug.Stack())
					res = result{err: errInternal}
				}
			}()
			v, err := fn(op)
			res = result{v, err}
		}()
		op.mu.Lock()
		defer op.mu.Unlock()
		if op.abandoned {
			if res.err == nil && discard != nil {
				discard(res.v)
			}
			return
		}
		ch <- res
	}()

	var err error
	select {
	case res := <-ch:
		return res.v, res.err
	case <-timer.C:
		err = errStuck
	case <-ctx.Done():
		err = ctx.Err()
	}
	committing := op.abandon()
	// The result may have arrived just before we gave up on it. Work that
	// had committed has an answer worth giving; anything else is dropped,
	// as the request has given up.
	select {
	case res := <-ch:
		if committing {
			return res.v, res.err
		}
		if res.err == nil && discard != nil {
			discard(res.v)
		}
	default:
	}
	if committing && err == errStuck {
		return zero, errUnknown
	}
	return zero, err
}
