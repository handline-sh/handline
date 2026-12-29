// Package term is the app's terminal service: login shells in
// pseudo-terminals, reached over a WebSocket. API.md is the contract.
//
// How a request is authorised is passed in: host/start.sh's tn-term asks
// code-server about the session cookie; under handline, reaching the unix
// socket is the permission, and the gate in front has decided.
package term

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/coder/websocket"
)

const (
	// prefix is where Tailscale Serve mounts the service. Serve strips the
	// mount and puts the target's path back, so requests arrive with it.
	prefix = "/__ide/term/v1"
	// healthPath answers on the loopback address only: Serve forwards
	// nothing outside /__ide/term here. host/start.sh and host/stop.sh
	// read the number of running sessions from it.
	healthPath = "/healthz"
	// openURLPath is on the unix socket only, like healthPath: it is how
	// `handline open-url` in a shell hands a URL to the app, and Serve
	// never forwards it.
	openURLPath = "/open-url"
)

// Auth decides whether a request may be served, after the checks API.md
// makes on the request itself.
type Auth interface {
	// SignedIn reports whether r may be served. An error means it could
	// not be decided, and is answered 502 host_error.
	SignedIn(r *http.Request) (bool, error)
	// Watch gives what an open WebSocket opened by r asks every so often;
	// a clear no closes it with 4401. Nil: it is never asked.
	Watch(r *http.Request) func(context.Context) (bool, error)
}

// Trusted lets every request in and never asks again: for a caller that
// has decided already.
type Trusted struct{}

func (Trusted) SignedIn(*http.Request) (bool, error) { return true, nil }

func (Trusted) Watch(*http.Request) func(context.Context) (bool, error) { return nil }

type server struct {
	logger *log.Logger
	auth   Auth
	// clientHeader requires X-IDE-Client: 1. handline's gate checks the
	// header itself and removes it before passing a request on.
	clientHeader bool
	m            *manager
	version      string
}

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
	errForbidden = &apiError{http.StatusForbidden, "forbidden", "Requests from web pages are refused."}
	errNotFound  = &apiError{http.StatusNotFound, "not_found", "No such session."}
	errNoRoute   = &apiError{http.StatusNotFound, "not_found", "No such endpoint."}
	errMany      = &apiError{http.StatusConflict, "too_many", "16 sessions are running already. End one first."}
	errInternal  = &apiError{http.StatusInternalServerError, "internal", "Something went wrong on the computer."}
	errCancelled = &apiError{499, "cancelled", "The request was cancelled."}
)

func errMethod(allow string) *apiError {
	return &apiError{http.StatusMethodNotAllowed, "bad_request", "Only " + allow + "."}
}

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
	switch {
	case errors.As(err, &e):
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		e = errCancelled
	default:
		e = errInternal
	}
	writeJSON(w, e.status, map[string]string{"error": e.code, "message": e.message})
}

// statusWriter remembers the status for the log line, and lets the
// WebSocket take the connection over.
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

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("cannot hijack")
	}
	if !w.written {
		w.status, w.written = http.StatusSwitchingProtocols, true
	}
	return hj.Hijack()
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// route splits a path into the endpoint for the log and the session id.
func route(p string) (endpoint, id string) {
	if p == healthPath || p == openURLPath {
		return p, ""
	}
	rest, ok := strings.CutPrefix(p, prefix+"/sessions")
	if !ok {
		return "other", ""
	}
	if rest == "" {
		return "/sessions", ""
	}
	parts := strings.Split(rest, "/")
	// rest is "/ID" or "/ID/socket".
	switch {
	case len(parts) == 2 && validID(parts[1]):
		return "/sessions/ID", parts[1]
	case len(parts) == 3 && validID(parts[1]) && parts[2] == "socket":
		return "/sessions/ID/socket", parts[1]
	case len(parts) == 2 || (len(parts) == 3 && parts[2] == "socket"):
		return "/sessions/ID", "-"
	}
	return "other", ""
}

var idPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

func validID(s string) bool { return idPattern.MatchString(s) }

func validOpenURL(raw string) bool {
	if len(raw) == 0 || len(raw) > 4096 {
		return false
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return false
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return true
	}
	return false
}

func headerPresent(h http.Header, name string) bool {
	for k := range h {
		if strings.EqualFold(k, name) || strings.EqualFold(strings.ReplaceAll(k, "_", "-"), name) {
			return true
		}
	}
	return false
}

var clientPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)

func (s *server) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	start := time.Now()
	w := &statusWriter{ResponseWriter: rw}
	ep, _ := route(r.URL.Path)
	defer func() {
		if p := recover(); p != nil {
			if p == http.ErrAbortHandler {
				panic(p)
			}
			s.logger.Printf("panic in %s: %T\n%s", ep, p, debug.Stack())
			if !w.written {
				setSafetyHeaders(w.Header())
				writeError(w, errInternal)
			}
		}
		status := w.status
		if !w.written {
			status = http.StatusOK
		}
		// Method, endpoint, status, duration. Never ids, queries, cookies,
		// folders or anything typed or shown.
		s.logger.Printf("%s %s %d %s", r.Method, ep, status, time.Since(start).Round(time.Microsecond))
	}()
	setSafetyHeaders(w.Header())
	if err := s.handle(w, r); err != nil {
		writeError(w, err)
	}
}

func (s *server) handle(w http.ResponseWriter, r *http.Request) error {
	ep, id := route(r.URL.Path)
	if ep == healthPath {
		if r.Method != http.MethodGet {
			return errMethod("GET")
		}
		h := map[string]any{"running": s.m.running(), "pid": os.Getpid()}
		if s.version != "" {
			h["version"] = s.version
		}
		writeJSON(w, http.StatusOK, h)
		return nil
	}
	if ep == openURLPath {
		return s.serveOpenURL(w, r)
	}
	// A browser always sends Origin on a WebSocket and on a cross-site
	// POST or DELETE; the app never does.
	if _, ok := r.Header["Origin"]; ok {
		return errForbidden
	}
	if s.clientHeader && r.Header.Get("X-IDE-Client") != "1" {
		return errBadRequest("The X-IDE-Client header is missing.")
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
	switch ep {
	case "/sessions":
		switch r.Method {
		case http.MethodGet:
			return s.serveList(w, r)
		case http.MethodPost:
			return s.serveCreate(w, r)
		}
		return errMethod("GET and POST")
	case "/sessions/ID":
		if r.Method != http.MethodDelete {
			return errMethod("DELETE")
		}
		if id == "-" || !s.m.remove(id) {
			return errNotFound
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	case "/sessions/ID/socket":
		if r.Method != http.MethodGet {
			return errMethod("GET")
		}
		return s.serveSocket(w, r, id)
	}
	return errNoRoute
}

// serveOpenURL takes a URL from `handline open-url` in one of our shells
// and sends it live to that session's attached clients. It is on the unix
// socket only; Origin and X-IDE-Client are refused as well, in case it is
// ever reached through a proxy.
func (s *server) serveOpenURL(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return errMethod("POST")
	}
	if headerPresent(r.Header, "Origin") || headerPresent(r.Header, "X-IDE-Client") {
		return errForbidden
	}
	var req struct {
		Session string `json:"session"`
		URL     string `json:"url"`
	}
	body := http.MaxBytesReader(w, r.Body, 8<<10)
	defer body.Close()
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return errBadRequest("The body is not the JSON expected.")
	}
	if _, err := dec.Token(); err != io.EOF {
		return errBadRequest("The body is not the JSON expected.")
	}
	if !validID(req.Session) || !validOpenURL(req.URL) {
		return errBadRequest("The session or URL is not valid.")
	}
	ss := s.m.get(req.Session)
	if ss == nil {
		return errNotFound
	}
	delivered, limited := ss.openURL(req.URL)
	if limited {
		return &apiError{http.StatusTooManyRequests, "rate_limited", "Too many open-url requests."}
	}
	writeJSON(w, http.StatusOK, map[string]bool{"delivered": delivered})
	return nil
}

func (s *server) serveList(w http.ResponseWriter, r *http.Request) error {
	if _, err := query(r); err != nil {
		return err
	}
	out := []sessionJSON{}
	for _, ss := range s.m.list() {
		out = append(out, ss.info())
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": out})
	return nil
}

func (s *server) serveCreate(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Cwd  *string `json:"cwd"`
		Cols *int    `json:"cols"`
		Rows *int    `json:"rows"`
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<10))
	if err != nil {
		return errBadRequest("The body is too long.")
	}
	if len(strings.TrimSpace(string(data))) > 0 {
		if err := json.Unmarshal(data, &body); err != nil {
			return errBadRequest("The body is not the JSON expected.")
		}
	}
	cols, rows := 80, 24
	if body.Cols != nil {
		cols = *body.Cols
	}
	if body.Rows != nil {
		rows = *body.Rows
	}
	if !sizeOK(cols) || !sizeOK(rows) {
		return errBadRequest("cols and rows must be from 2 to 1000.")
	}
	cwd := s.m.cfg.home
	if body.Cwd != nil && *body.Cwd != "" {
		cwd = *body.Cwd
	}
	if !filepath.IsAbs(cwd) || strings.ContainsRune(cwd, 0) {
		return errBadRequest("cwd must be an absolute path.")
	}
	cwd = filepath.Clean(cwd)
	if err := checkDir(cwd); err != nil {
		return err
	}
	ss, err := s.m.create(cwd, cols, rows)
	switch {
	case errors.Is(err, errTooMany):
		s.logger.Printf("session refused: too many")
		return errMany
	case errors.Is(err, errStopping):
		return &apiError{http.StatusBadGateway, "host_error", "The terminal service is stopping."}
	case err != nil:
		var pe *os.PathError
		if errors.As(err, &pe) && pe.Op == "chdir" {
			return errBadRequest("The folder cannot be opened.")
		}
		s.logger.Printf("could not start a shell: %v", err)
		return &apiError{http.StatusBadGateway, "host_error", "The shell could not be started."}
	}
	writeJSON(w, http.StatusCreated, ss.info())
	return nil
}

// checkDir makes sure cwd is a folder. It gives up after a few seconds: a
// sleeping disk, or a question macOS asks on the screen, can hold it.
func checkDir(cwd string) error {
	ch := make(chan error, 1)
	go func() {
		fi, err := os.Stat(cwd)
		switch {
		case err != nil:
			ch <- errBadRequest("No such folder.")
		case !fi.IsDir():
			ch <- errBadRequest("Not a folder.")
		default:
			ch <- nil
		}
	}()
	select {
	case err := <-ch:
		return err
	case <-time.After(5 * time.Second):
		return errBadRequest("The folder did not answer in time.")
	}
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

func (s *server) serveSocket(w http.ResponseWriter, r *http.Request, id string) error {
	q, err := query(r)
	if err != nil {
		return err
	}
	clientID := q.Get("client")
	if !clientPattern.MatchString(clientID) {
		return errBadRequest("client must be 16 to 64 of A-Z, a-z, 0-9, _ and -.")
	}
	var from int64
	hasFrom := q.Has("from")
	if hasFrom {
		from, err = strconv.ParseInt(q.Get("from"), 10, 64)
		if err != nil || from < 0 {
			return errBadRequest("from must be a whole number, 0 or more.")
		}
	}
	cols, rows := 0, 0
	if q.Has("cols") || q.Has("rows") {
		cols, err = strconv.Atoi(q.Get("cols"))
		if err != nil || !sizeOK(cols) {
			return errBadRequest("cols must be from 2 to 1000.")
		}
		rows, err = strconv.Atoi(q.Get("rows"))
		if err != nil || !sizeOK(rows) {
			return errBadRequest("rows must be from 2 to 1000.")
		}
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		// Accept has answered already.
		return nil
	}
	ws.SetReadLimit(2 * (8 + maxInput))
	ss := s.m.get(id)
	if ss == nil {
		_ = ws.Close(closeNoSession, "no such session")
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &conn{
		s:      ss,
		ws:     ws,
		client: &clientState{id: clientID},
		ctx:    ctx,
		cancel: cancel,
		wake:   make(chan struct{}, 1),
		watch:  s.auth.Watch(r),
	}
	hello, ok := ss.attach(c, from, hasFrom, cols, rows)
	if !ok {
		cancel()
		_ = ws.Close(closeNoSession, "no such session")
		return nil
	}
	c.serve(hello)
	return nil
}
