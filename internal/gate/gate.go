// Package gate decides who gets past handline serve. docs/host-service.md is
// the contract: getting past is equal to a shell as the user.
//
// It answers only a node that Tailscale says belongs to the same user as
// this computer, never this computer itself, only requests that carry the
// app's header and name this computer under localhost, and only from a
// node approved on this computer. Everything else gets a bare 403, or the
// needs_approval answer for a node that is the user's but not approved.
// What it lets in is checked again every 30 s while it is open.
package gate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// Prefix is the gate's own; nothing under it is passed on.
	Prefix    = "/__gate"
	helloPath = Prefix + "/v1/hello"
	// FilesPrefix, TermPrefix and AuthPrefix are the file, terminal and
	// OAuth callback APIs.
	FilesPrefix = "/__ide/v1"
	TermPrefix  = "/__ide/term/v1"
	AuthPrefix  = "/__ide/auth/v1"
	idePrefix   = "/__ide"

	// lookupTimeout bounds one question to Tailscale. A slow answer is a
	// refusal, not a hung page.
	lookupTimeout = 3 * time.Second
	// RecheckEvery is how often everything open is checked again.
	RecheckEvery = 30 * time.Second
)

// Approvals is the list of approved nodes and the waiting list.
type Approvals interface {
	// Approved reports whether the node, by stable ID, is approved. Any
	// doubt (an unreadable list) is false.
	Approved(nodeID string) bool
	// Waiting notes a node of the user's that asked without approval and
	// gives the name it is listed under on this computer, or "".
	Waiting(nodeID, name string) string
}

// Status is what /hello says about the services behind the gate.
type Status struct {
	Terminal bool
	// IDE is ready, missing, starting or failed.
	IDE string
}

// Gate is the handler in front of everything handline serve answers.
type Gate struct {
	Tailnet   Tailnet // cached; see NewCachedTailnet
	Approvals Approvals
	Version   string
	// Status is asked for each /hello.
	Status func(context.Context) Status
	// Files, Term, Auth and IDE get what passed: the file API, the
	// terminal API, the OAuth callback API, and everything else.
	Files, Term, Auth, IDE http.Handler
	// NeedsApproval is the message of the needs_approval answer.
	NeedsApproval string
	Logger        *log.Logger

	refusals *limitedLog
	once     sync.Once
	nextID   atomic.Uint64
	mu       sync.Mutex
	open     map[uint64]*openRequest
}

// openRequest is a request let in and not yet answered in full: a
// download, a long poll, a WebSocket.
type openRequest struct {
	node   string
	source netip.Addr
	cancel context.CancelFunc
	ended  atomic.Bool
}

func (g *Gate) init() {
	g.once.Do(func() {
		g.refusals = newLimitedLog(g.Logger, 10*time.Second)
		g.open = map[uint64]*openRequest{}
	})
}

func (g *Gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.init()
	f := g.facts(r)
	switch why := decide(f); why {
	case allow:
	case refuseNotApproved:
		g.refusals.printf(string(why), "refused: %s", why)
		g.needsApproval(w, f)
		return
	default:
		g.refusals.printf(string(why), "refused: %s", why)
		Forbid(w)
		return
	}

	for k := range r.Header {
		if isIdentityHeader(k) {
			delete(r.Header, k)
		}
	}

	ctx, cancel := context.WithCancel(r.Context())
	o := &openRequest{node: f.Peer.NodeID, source: f.Source.Unmap(), cancel: cancel}
	id := g.nextID.Add(1)
	g.mu.Lock()
	g.open[id] = o
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(g.open, id)
		g.mu.Unlock()
		cancel()
	}()
	// The node may have been removed since it was found approved, with
	// EndNode run before this request was in g.open to be found. Removal
	// drops the approval first and then ends what is open, so asking once
	// more after going in closes that gap: either EndNode sees this
	// request, or this sees the approval gone.
	if !g.Approvals.Approved(o.node) {
		g.refusals.printf(string(refuseNotApproved), "refused: %s", refuseNotApproved)
		g.needsApproval(w, f)
		return
	}
	ew := &endWriter{ResponseWriter: w, o: o}
	g.route(ew, r.WithContext(ctx), f)
	if o.ended.Load() {
		// Whatever the handler left half sent must not look complete:
		// the connection goes.
		panic(http.ErrAbortHandler)
	}
}

// needsApproval is the answer to a node of the user's that is not
// approved. It names the node's own name, as `handline devices allow` will
// ask about it: that tells the node nothing about this computer.
func (g *Gate) needsApproval(w http.ResponseWriter, f facts) {
	body := map[string]string{"error": "needs_approval", "message": g.NeedsApproval}
	if name := g.Approvals.Waiting(f.Peer.NodeID, f.Peer.Name); name != "" {
		body["device"] = name
	}
	writeJSON(w, http.StatusForbidden, body)
}

func (g *Gate) route(w http.ResponseWriter, r *http.Request, f facts) {
	p := r.URL.Path
	switch {
	case under(p, Prefix):
		g.serveOwn(w, r, f)
	case under(p, FilesPrefix):
		g.Files.ServeHTTP(w, r)
	case under(p, TermPrefix):
		g.Term.ServeHTTP(w, r)
	case under(p, AuthPrefix):
		if g.Auth != nil {
			g.Auth.ServeHTTP(w, r)
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "message": "No such endpoint."})
	case under(p, idePrefix):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "message": "No such endpoint."})
	default:
		g.IDE.ServeHTTP(w, r)
	}
}

func under(p, prefix string) bool {
	return p == prefix || strings.HasPrefix(p, prefix+"/")
}

func (g *Gate) serveOwn(w http.ResponseWriter, r *http.Request, f facts) {
	if r.URL.Path != helloPath {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "message": "No such endpoint."})
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "bad_request", "message": "Only GET and HEAD."})
		return
	}
	st := Status{IDE: "failed"}
	if g.Status != nil {
		st = g.Status(r.Context())
	}
	writeJSON(w, http.StatusOK, struct {
		OK       bool   `json:"ok"`
		Name     string `json:"name"`
		Version  string `json:"version"`
		Files    bool   `json:"files"`
		Terminal bool   `json:"terminal"`
		IDE      string `json:"ide"`
	}{true, f.Self.Name, g.Version, true, st.Terminal, st.IDE})
}

// facts gathers what decide needs, asking Tailscale only about sources
// that pass the checks that need no lookup.
func (g *Gate) facts(r *http.Request) facts {
	f := facts{Target: r.RequestURI, Header: r.Header, Host: r.Host}
	if ap, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
		f.Source = ap.Addr().Unmap()
	}
	ctx, cancel := context.WithTimeout(r.Context(), lookupTimeout)
	defer cancel()
	f.Self, f.SelfErr = g.Tailnet.Self(ctx)
	if !needsPeer(f) {
		return f
	}
	p, err := g.Tailnet.WhoIs(ctx, f.Source)
	if err != nil {
		f.PeerErr = err
	} else {
		f.Peer = &p
	}
	if identityReason(f) == allow {
		f.Approved = g.Approvals.Approved(p.NodeID)
	}
	return f
}

// Recheck runs until ctx ends, checking everything open every interval.
func (g *Gate) Recheck(ctx context.Context, every time.Duration) {
	g.init()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		g.RecheckNow(ctx)
	}
}

// RecheckNow asks again about everything open and ends what gets a clear
// "no": no longer approved, this computer tagged or without a user,
// another node at the address, another user, tagged, shared in, or no
// node at all. What this computer knows by itself, approval, counts even
// when Tailscale cannot be asked; so does a "no" about this computer when
// only the peer lookup fails. Any other failed lookup ends nothing.
func (g *Gate) RecheckNow(ctx context.Context) {
	g.init()
	g.mu.Lock()
	open := make([]*openRequest, 0, len(g.open))
	for _, o := range g.open {
		open = append(open, o)
	}
	g.mu.Unlock()
	if len(open) == 0 {
		return
	}
	lctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	self, selfErr := g.Tailnet.Self(lctx)
	selfNo := selfErr == nil && (self.Tagged || self.UserID == 0)
	type verdict struct{ peer *Peer }
	answers := map[netip.Addr]verdict{}
	for _, o := range open {
		if selfNo || !g.Approvals.Approved(o.node) {
			g.end(o, "rechecked")
			continue
		}
		if selfErr != nil {
			continue
		}
		v, ok := answers[o.source]
		if !ok {
			p, err := g.Tailnet.WhoIs(lctx, o.source)
			switch {
			case err == nil:
				v = verdict{&p}
			case errors.Is(err, ErrPeerNotFound):
				v = verdict{&Peer{}}
			default:
				// Not a clear answer: ask again next time.
				answers[o.source] = verdict{}
				continue
			}
			answers[o.source] = v
		}
		if v.peer == nil {
			continue
		}
		if v.peer.NodeID != o.node || peerReason(self, v.peer, nil) != allow {
			g.end(o, "rechecked")
		}
	}
}

// EndNode ends at once everything open from the node, as when it is
// removed from the approved list.
func (g *Gate) EndNode(nodeID string) int {
	g.init()
	g.mu.Lock()
	var ended []*openRequest
	for _, o := range g.open {
		if o.node == nodeID {
			ended = append(ended, o)
		}
	}
	g.mu.Unlock()
	for _, o := range ended {
		g.end(o, "removed")
	}
	return len(ended)
}

// EndAll ends everything open, as when serve stops.
func (g *Gate) EndAll() {
	g.init()
	g.mu.Lock()
	all := make([]*openRequest, 0, len(g.open))
	for _, o := range g.open {
		all = append(all, o)
	}
	g.mu.Unlock()
	for _, o := range all {
		if !o.ended.Swap(true) {
			o.cancel()
		}
	}
}

func (g *Gate) end(o *openRequest, why string) {
	if o.ended.Swap(true) {
		return
	}
	g.refusals.printf("ended-"+why, "ended an open request: %s", why)
	o.cancel()
}

// OpenCount is how many requests are open, for status.
func (g *Gate) OpenCount() int {
	g.init()
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.open)
}

// endWriter fails writes once the gate has ended the request, so that a
// handler that does not watch its context, such as a file download,
// stops.
type endWriter struct {
	http.ResponseWriter
	o *openRequest
}

var errEnded = errors.New("ended by the gate")

func (w *endWriter) Write(b []byte) (int, error) {
	if w.o.ended.Load() {
		return 0, errEnded
	}
	return w.ResponseWriter.Write(b)
}

func (w *endWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Forbid is the bare refusal.
func Forbid(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte("forbidden\n"))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	body, _ := json.Marshal(v)
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(append(body, '\n'))
}

// WriteError answers JSON {"error": code, "message": message}.
func WriteError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{"error": code, "message": message})
}

// NewUnixProxy passes requests to an HTTP server on a unix socket. Host
// stays as the client sent it (code-server compares it with Origin), and
// Upgrade requests (WebSockets) are passed through by
// httputil.ReverseProxy itself, which also ends one when the request's
// context ends. onError answers when the server does not.
func NewUnixProxy(socket string, onError func(http.ResponseWriter, *http.Request)) http.Handler {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
		Proxy:                 nil,
		MaxIdleConns:          32,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 2 * time.Minute,
	}
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			// Rewrite starts from a copy of the request without the
			// X-Forwarded-* headers; none is added.
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = "handline"
			pr.Out.Host = pr.In.Host
		},
		Transport:     tr,
		FlushInterval: -1,
		// The default logs the error, which can carry the URL.
		ErrorLog: log.New(Discard{}, "", 0),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, _ error) {
			onError(w, r)
		},
	}
}

// Discard is a log destination for what may quote a request.
type Discard struct{}

func (Discard) Write(p []byte) (int, error) { return len(p), nil }

// limitedLog prints at most one line per key and interval, and says how
// many it held back.
type limitedLog struct {
	logger *log.Logger
	every  time.Duration
	now    func() time.Time

	mu   sync.Mutex
	last map[string]time.Time
	held map[string]int
}

func newLimitedLog(logger *log.Logger, every time.Duration) *limitedLog {
	return &limitedLog{logger: logger, every: every, now: time.Now, last: map[string]time.Time{}, held: map[string]int{}}
}

func (l *limitedLog) printf(key, format string, args ...any) {
	l.mu.Lock()
	now := l.now()
	if at, ok := l.last[key]; ok && now.Sub(at) < l.every {
		l.held[key]++
		l.mu.Unlock()
		return
	}
	n := l.held[key]
	l.last[key], l.held[key] = now, 0
	l.mu.Unlock()
	msg := fmt.Sprintf(format, args...)
	if n > 0 {
		msg += fmt.Sprintf(" (and %d more since the last line)", n)
	}
	l.logger.Print(msg)
}
