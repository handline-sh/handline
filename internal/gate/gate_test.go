package gate

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeTailnet answers from tables the tests change, and counts questions.
type fakeTailnet struct {
	mu      sync.Mutex
	self    Self
	selfErr error
	peers   map[netip.Addr]Peer
	peerErr error
	whois   atomic.Int32
}

func (f *fakeTailnet) Self(context.Context) (Self, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.self, f.selfErr
}

func (f *fakeTailnet) WhoIs(_ context.Context, ip netip.Addr) (Peer, error) {
	f.whois.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.peerErr != nil {
		return Peer{}, f.peerErr
	}
	p, ok := f.peers[ip]
	if !ok {
		return Peer{}, ErrPeerNotFound
	}
	return p, nil
}

func (f *fakeTailnet) set(fn func(*fakeTailnet)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

var (
	strangerIP = netip.MustParseAddr("100.64.0.3")
	taggedIP   = netip.MustParseAddr("100.64.0.4")
	sharedIP   = netip.MustParseAddr("100.64.0.5")
	laptopIP   = netip.MustParseAddr("100.64.0.6")
)

func newFakeTailnet() *fakeTailnet {
	return &fakeTailnet{
		self: me,
		peers: map[netip.Addr]Peer{
			phoneIP:    phone,
			selfIP:     {UserID: 7, NodeID: me.NodeID},
			strangerIP: {UserID: 8, NodeID: "nOTHER"},
			taggedIP:   {UserID: 7, NodeID: "nTAG", Tagged: true},
			sharedIP:   {UserID: 9, NodeID: "nSHARED", Shared: true},
			laptopIP:   {UserID: 7, NodeID: "nLAPTOP", Name: "laptop\x1b[31m"},
		},
	}
}

// fakeApprovals approves the nodes in its set and records the waiting.
type fakeApprovals struct {
	mu       sync.Mutex
	approved map[string]bool
	waiting  []string
}

func (a *fakeApprovals) Approved(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.approved[id]
}

func (a *fakeApprovals) Waiting(id, name string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.waiting = append(a.waiting, id+" "+name)
	return "listed " + name
}

func (a *fakeApprovals) set(id string, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.approved[id] = ok
}

// upstream is a stand-in for code-server on a unix socket. It records the
// last request and echoes WebSocket-style upgrades.
type upstream struct {
	socket string
	mu     sync.Mutex
	last   *http.Request
	calls  int
}

func (u *upstream) seen() (*http.Request, int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.last, u.calls
}

func startUpstream(t *testing.T) *upstream {
	t.Helper()
	// t.TempDir is too long for a unix socket path (104 bytes on macOS).
	dir, err := os.MkdirTemp("", "gate")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	u := &upstream{socket: filepath.Join(dir, "cs.sock")}
	ln, err := net.Listen("unix", u.socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.last, u.calls = r.Clone(context.Background()), u.calls+1
		u.mu.Unlock()
		if r.Header.Get("Upgrade") == "websocket" {
			echoUpgrade(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprintf(w, "code-server %s %s", r.Method, r.URL.RequestURI())
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return u
}

// echoUpgrade switches protocols and echoes every line back, upper-cased,
// enough to tell that bytes flow both ways after the upgrade.
func echoUpgrade(w http.ResponseWriter, r *http.Request) {
	conn, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	fmt.Fprintf(brw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
	brw.Flush()
	for {
		line, err := brw.ReadString('\n')
		if err != nil {
			return
		}
		brw.WriteString(strings.ToUpper(line))
		brw.Flush()
	}
}

// recorder is a stand-in for the file and terminal handlers.
type recorder struct {
	name string
	mu   sync.Mutex
	last *http.Request
	// serve, if set, answers instead.
	serve func(http.ResponseWriter, *http.Request)
}

func (rc *recorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rc.mu.Lock()
	rc.last = r.Clone(context.Background())
	serve := rc.serve
	rc.mu.Unlock()
	if serve != nil {
		serve(w, r)
		return
	}
	fmt.Fprintf(w, "%s %s", rc.name, r.URL.Path)
}

func (rc *recorder) seen() *http.Request {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return rc.last
}

type harness struct {
	tn          *fakeTailnet
	ap          *fakeApprovals
	up          *upstream
	files, term *recorder
	gate        *Gate
	logs        *bytes.Buffer
	url         string
	// from is the source address the next connections appear to come from.
	from atomic.Value
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{
		tn:    newFakeTailnet(),
		ap:    &fakeApprovals{approved: map[string]bool{phone.NodeID: true}},
		up:    startUpstream(t),
		files: &recorder{name: "files"},
		term:  &recorder{name: "term"},
		logs:  &bytes.Buffer{},
	}
	h.from.Store(phoneIP)
	logger := log.New(lockedWriter{w: h.logs}, "", 0)
	h.gate = &Gate{
		Tailnet:   h.tn,
		Approvals: h.ap,
		Version:   "test",
		Status:    func(context.Context) Status { return Status{Terminal: true, IDE: "ready"} },
		Files:     h.files,
		Term:      h.term,
		IDE: NewUnixProxy(h.up.socket, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "code-server did not answer", http.StatusBadGateway)
		}),
		NeedsApproval: "Allow this device on the computer.",
		Logger:        logger,
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// httptest listens on loopback; make the connection look as if it
		// came over the tailnet.
		r.RemoteAddr = netip.AddrPortFrom(h.from.Load().(netip.Addr), 50000).String()
		h.gate.ServeHTTP(w, r)
	}))
	srv.Config.DisableGeneralOptionsHandler = true
	srv.Start()
	t.Cleanup(srv.Close)
	h.url = srv.URL
	return h
}

var logMu sync.Mutex

type lockedWriter struct{ w io.Writer }

func (l lockedWriter) Write(p []byte) (int, error) {
	logMu.Lock()
	defer logMu.Unlock()
	return l.w.Write(p)
}

func (h *harness) logText() string {
	logMu.Lock()
	defer logMu.Unlock()
	return h.logs.String()
}

// appRequest is what the app's forwarder sends.
func appRequest(t *testing.T, method, url string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	req.Header.Set("X-IDE-Client", "1")
	req.Header.Set("Origin", "http://"+host)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	return req
}

func do(t *testing.T, req *http.Request) (int, string) {
	t.Helper()
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func TestProxiesAllowedRequest(t *testing.T) {
	h := newHarness(t)
	req := appRequest(t, "GET", h.url+"/static/main.js?v=1")
	req.Header.Set("Cookie", "vscode-tkn=abc")
	code, body := do(t, req)
	if code != 200 || body != "code-server GET /static/main.js?v=1" {
		t.Fatalf("got %d %q", code, body)
	}
	got, _ := h.up.seen()
	if got.Host != host {
		t.Errorf("Host = %q, want it unchanged", got.Host)
	}
	if got.Header.Get("Cookie") != "vscode-tkn=abc" || got.Header.Get("Origin") != "http://"+host {
		t.Errorf("headers code-server needs were dropped: %v", got.Header)
	}
}

func TestRoutes(t *testing.T) {
	h := newHarness(t)
	for _, tc := range []struct{ path, want string }{
		{"/__ide/v1/roots", "files /__ide/v1/roots"},
		{"/__ide/v1", "files /__ide/v1"},
		{"/__ide/term/v1/sessions", "term /__ide/term/v1/sessions"},
		{"/__ide/v1x", ""},
		{"/__ide/other", ""},
		{"/__ide/term/v2/x", ""},
		{"/?folder=/Users/me/proj", "code-server GET /?folder=/Users/me/proj"},
	} {
		code, body := do(t, appRequest(t, "GET", h.url+tc.path))
		if tc.want == "" {
			if code != 404 || !strings.Contains(body, `"not_found"`) {
				t.Errorf("%s: %d %q, want 404", tc.path, code, body)
			}
			continue
		}
		if code != 200 || body != tc.want {
			t.Errorf("%s: %d %q, want %q", tc.path, code, body, tc.want)
		}
	}
	if _, n := h.up.seen(); n != 1 {
		t.Errorf("code-server asked %d times, want 1", n)
	}
}

func TestAuthRoutes(t *testing.T) {
	h := newHarness(t)
	callback := AuthPrefix + "/callback"
	// With no Auth handler, the prefix is 404 like other unknown APIs.
	code, body := do(t, appRequest(t, "POST", h.url+callback))
	if code != 404 || !strings.Contains(body, `"not_found"`) {
		t.Fatalf("without Auth: %d %q, want 404", code, body)
	}
	auth := &recorder{name: "auth"}
	h.gate.Auth = auth
	for _, path := range []string{callback, AuthPrefix, AuthPrefix + "/other"} {
		code, body := do(t, appRequest(t, "POST", h.url+path))
		if code != 200 || body != "auth "+path {
			t.Errorf("%s: %d %q", path, code, body)
		}
	}
	if got := auth.seen(); got == nil || got.URL.Path != AuthPrefix+"/other" {
		t.Errorf("auth saw %+v", got)
	}
	for _, path := range []string{"/__ide/auth/v2/callback", "/__ide/auth/v1x"} {
		if code, body := do(t, appRequest(t, "POST", h.url+path)); code != 404 || !strings.Contains(body, `"not_found"`) {
			t.Errorf("%s: %d %q, want 404", path, code, body)
		}
	}
	if _, n := h.up.seen(); n != 0 {
		t.Errorf("code-server asked %d times", n)
	}
	if h.files.seen() != nil || h.term.seen() != nil {
		t.Error("the request reached another API")
	}
}

func TestRemovesHeaders(t *testing.T) {
	h := newHarness(t)
	for _, path := range []string{"/x", "/__ide/v1/roots", "/__ide/term/v1/sessions"} {
		req := appRequest(t, "POST", h.url+path)
		// Names on no list: what Tailscale or a proxy may add later.
		for _, k := range []string{"Tailscale-User-Login", "Tailscale-Next-Thing", "TAILSCALE_ODD", "X-Forwarded-Port",
			"X_Forwarded_Prefix", "Forwarded", "X_REAL_IP", "Tailscale_User_Login"} {
			req.Header[k] = []string{"forged"}
		}
		code, _ := do(t, req)
		if code != 200 {
			t.Fatalf("%s: status %d", path, code)
		}
		var got *http.Request
		switch path {
		case "/x":
			got, _ = h.up.seen()
		case "/__ide/v1/roots":
			got = h.files.seen()
		default:
			got = h.term.seen()
		}
		for k := range got.Header {
			n := strings.ToLower(strings.ReplaceAll(k, "_", "-"))
			if sameHeader(k, clientHeader) || strings.HasPrefix(n, "tailscale-") || strings.HasPrefix(n, "x-forwarded-") ||
				n == "forwarded" || n == "x-real-ip" {
				t.Errorf("%s got %s: %v", path, k, got.Header[k])
			}
		}
		if got.Header.Get("Sec-Fetch-Site") == "" || got.Header.Get("Origin") == "" {
			t.Errorf("%s: headers the services read were dropped: %v", path, got.Header)
		}
	}
}

func TestRefusals(t *testing.T) {
	tests := []struct {
		name  string
		from  netip.Addr
		setup func(*fakeTailnet)
		edit  func(*http.Request)
		want  reason
	}{
		{"this computer", selfIP, nil, nil, refuseSelf},
		{"loopback", netip.MustParseAddr("127.0.0.1"), nil, nil, refuseSelf},
		{"other user", strangerIP, nil, nil, refuseOtherUser},
		{"tagged", taggedIP, nil, nil, refuseTagged},
		{"shared in", sharedIP, nil, nil, refuseShared},
		{"unknown address", netip.MustParseAddr("100.64.0.99"), nil, nil, refuseUnknown},
		{"LAN address", netip.MustParseAddr("192.168.1.5"), nil, nil, refuseNotTailnet},
		{"whois fails", phoneIP, func(f *fakeTailnet) { f.peerErr = errors.New("dial tcp 127.0.0.1:1: connection refused") }, nil, refuseLookup},
		{"self lookup fails", phoneIP, func(f *fakeTailnet) { f.selfErr = ErrNotRunning }, nil, refuseSelfLookup},
		{"this computer tagged", phoneIP, func(f *fakeTailnet) { f.self.Tagged = true }, nil, refuseSelfTagged},
		{"no client header", phoneIP, nil, func(r *http.Request) { r.Header.Del("X-IDE-Client") }, refuseClientHeader},
		{"client header with underscores", phoneIP, nil, func(r *http.Request) {
			r.Header.Del("X-IDE-Client")
			r.Header["X_IDE_Client"] = []string{"1"}
		}, refuseClientHeader},
		{"client header in both spellings", phoneIP, nil, func(r *http.Request) { r.Header["X_IDE_Client"] = []string{"1"} }, refuseClientHeader},
		{"plain localhost", phoneIP, nil, func(r *http.Request) { r.Host = "localhost"; r.Header.Del("Origin") }, refuseHost},
		{"rebinding host", phoneIP, nil, func(r *http.Request) { r.Host = "attacker.example:8790"; r.Header.Del("Origin") }, refuseHost},
		{"tailnet address host", phoneIP, nil, func(r *http.Request) { r.Host = "100.64.0.1:8790"; r.Header.Del("Origin") }, refuseHost},
		{"cross origin", phoneIP, nil, func(r *http.Request) { r.Header.Set("Origin", "http://attacker.example") }, refuseOrigin},
		{"cross site", phoneIP, nil, func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }, refuseFetchSite},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.from.Store(tc.from)
			if tc.setup != nil {
				h.tn.set(tc.setup)
			}
			req := appRequest(t, "GET", h.url+"/secret?q=1")
			if tc.edit != nil {
				tc.edit(req)
			}
			code, body := do(t, req)
			if code != 403 || body != "forbidden\n" {
				t.Errorf("got %d %q, want a bare 403", code, body)
			}
			if _, n := h.up.seen(); n != 0 {
				t.Errorf("code-server was asked %d times", n)
			}
			logs := h.logText()
			if want := "refused: " + string(tc.want) + "\n"; logs != want {
				t.Errorf("log %q, want %q", logs, want)
			}
			if strings.Contains(logs, "secret") || strings.Contains(logs, tc.from.String()) {
				t.Errorf("log names the URL or the source: %q", logs)
			}
			if len(h.ap.waiting) != 0 {
				t.Errorf("put on the waiting list: %v", h.ap.waiting)
			}
		})
	}
}

// rawRequest sends text as it is and reads the answer.
func rawRequest(t *testing.T, url, text string) (int, string) {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, text); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// OPTIONS * reaches the gate, with NewHTTPServer's settings, and is
// refused like everything else, even from an approved node with every
// header right.
func TestOptionsStar(t *testing.T) {
	h := newHarness(t)
	srv := NewHTTPServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = netip.AddrPortFrom(phoneIP, 50000).String()
		h.gate.ServeHTTP(w, r)
	}))
	if !srv.DisableGeneralOptionsHandler {
		t.Fatal("Go's server would answer OPTIONS * itself")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	url := "http://" + ln.Addr().String()
	headers := "Host: " + host + "\r\nX-IDE-Client: 1\r\nConnection: close\r\n\r\n"
	code, body := rawRequest(t, url, "OPTIONS * HTTP/1.1\r\n"+headers)
	if code != 403 || body != "forbidden\n" {
		t.Errorf("OPTIONS *: %d %q", code, body)
	}
	code, _ = rawRequest(t, url, "GET http://"+host+"/x HTTP/1.1\r\n"+headers)
	if code != 403 {
		t.Errorf("absolute form: %d", code)
	}
	code, _ = rawRequest(t, url, "GET /x HTTP/1.1\r\n"+headers)
	if code != 200 {
		t.Errorf("an ordinary request: %d", code)
	}
	if _, n := h.up.seen(); n != 1 {
		t.Errorf("code-server asked %d times, want 1", n)
	}
	if !strings.Contains(h.logText(), "refused: request-target") {
		t.Errorf("log %q", h.logText())
	}
}

func TestNeedsApproval(t *testing.T) {
	h := newHarness(t)
	h.from.Store(laptopIP)
	for range 2 {
		code, body := do(t, appRequest(t, "GET", h.url+"/__gate/v1/hello"))
		var got map[string]string
		if err := json.Unmarshal([]byte(body), &got); err != nil || code != 403 || got["error"] != "needs_approval" || got["message"] == "" {
			t.Fatalf("got %d %q", code, body)
		}
		// The name it waits under, and nothing about this computer.
		if got["device"] != "listed laptop\x1b[31m" || len(got) != 3 || strings.Contains(body, me.NodeID) || strings.Contains(body, me.Name) {
			t.Errorf("needs_approval body %q", body)
		}
	}
	if len(h.ap.waiting) != 2 || !strings.HasPrefix(h.ap.waiting[0], "nLAPTOP ") {
		t.Errorf("waiting %q", h.ap.waiting)
	}
	if _, n := h.up.seen(); n != 0 || h.files.seen() != nil {
		t.Error("passed on")
	}
	if logs := h.logText(); logs != "refused: not-approved\n" || strings.Contains(logs, "laptop") {
		t.Errorf("log %q", logs)
	}
	// Not for the wrong host: that is a bare 403 and no waiting.
	req := appRequest(t, "GET", h.url+"/")
	req.Host = "localhost"
	req.Header.Del("Origin")
	if code, body := do(t, req); code != 403 || body != "forbidden\n" {
		t.Errorf("wrong host: %d %q", code, body)
	}
	if len(h.ap.waiting) != 2 {
		t.Errorf("waiting %q", h.ap.waiting)
	}
	// Approved: in at once.
	h.ap.set("nLAPTOP", true)
	if code, _ := do(t, appRequest(t, "GET", h.url+"/")); code != 200 {
		t.Errorf("approved: %d", code)
	}
}

func TestHello(t *testing.T) {
	h := newHarness(t)
	code, body := do(t, appRequest(t, "GET", h.url+"/__gate/v1/hello"))
	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil || code != 200 {
		t.Fatalf("got %d %q", code, body)
	}
	want := map[string]any{"ok": true, "name": "mac", "version": "test", "files": true, "terminal": true, "ide": "ready"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
	res, err := http.DefaultClient.Do(appRequest(t, "GET", h.url+"/__gate/v1/hello"))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control %q", res.Header.Get("Cache-Control"))
	}
	if code, _ := do(t, appRequest(t, "POST", h.url+"/__gate/v1/hello")); code != 405 {
		t.Errorf("POST: %d", code)
	}
	if code, _ := do(t, appRequest(t, "GET", h.url+"/__gate/v1/other")); code != 404 {
		t.Errorf("other gate path: %d", code)
	}
	if code, _ := do(t, appRequest(t, "GET", h.url+"/__gate")); code != 404 {
		t.Errorf("bare gate path: %d", code)
	}
	if _, n := h.up.seen(); n != 0 {
		t.Errorf("gate paths reached code-server %d times", n)
	}
	h.from.Store(strangerIP)
	if code, _ := do(t, appRequest(t, "GET", h.url+"/__gate/v1/hello")); code != 403 {
		t.Errorf("stranger: %d", code)
	}
}

// Sources that fail without a lookup are not looked up.
func TestNoLookupForSelf(t *testing.T) {
	h := newHarness(t)
	h.from.Store(selfIP)
	do(t, appRequest(t, "GET", h.url+"/"))
	if n := h.tn.whois.Load(); n != 0 {
		t.Errorf("WhoIs asked %d times", n)
	}
}

// dialUpgrade sends an upgrade request over a raw connection, so the test
// sees exactly what comes back.
func dialUpgrade(t *testing.T, url string, edit func(*http.Request)) (net.Conn, *bufio.Reader, *http.Response) {
	t.Helper()
	req := appRequest(t, "GET", url+"/stable/socket?reconnectionToken=x")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	req.Header.Set("Sec-WebSocket-Version", "13")
	if edit != nil {
		edit(req)
	}
	conn, err := net.Dial("tcp", strings.TrimPrefix(url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := req.Write(conn); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	res, err := http.ReadResponse(br, req)
	if err != nil {
		t.Fatal(err)
	}
	return conn, br, res
}

func echo(t *testing.T, conn net.Conn, br *bufio.Reader, msg string) error {
	t.Helper()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, msg); err != nil {
		return err
	}
	line, err := br.ReadString('\n')
	if err != nil {
		return err
	}
	if line != strings.ToUpper(msg) {
		t.Fatalf("echo %q", line)
	}
	return nil
}

func TestWebSocketPassThrough(t *testing.T) {
	h := newHarness(t)
	conn, br, res := dialUpgrade(t, h.url, nil)
	if res.StatusCode != 101 {
		t.Fatalf("status %d", res.StatusCode)
	}
	for _, msg := range []string{"hello\n", "again\n"} {
		if err := echo(t, conn, br, msg); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := h.up.seen()
	if got.Host != host || got.Header.Get("Upgrade") != "websocket" || got.Header.Get(clientHeader) != "" {
		t.Errorf("upstream saw Host %q, headers %v", got.Host, got.Header)
	}
}

func TestWebSocketRefused(t *testing.T) {
	h := newHarness(t)
	_, _, res := dialUpgrade(t, h.url, func(r *http.Request) { r.Header.Set("Origin", "http://attacker.example") })
	if res.StatusCode != 403 {
		t.Fatalf("status %d", res.StatusCode)
	}
	if _, n := h.up.seen(); n != 0 {
		t.Errorf("code-server was asked")
	}
}

// waitClosed reports whether the connection ends within a few seconds.
func waitClosed(conn net.Conn, br *bufio.Reader) bool {
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, err := br.ReadByte()
	var ne net.Error
	return err != nil && !(errors.As(err, &ne) && ne.Timeout())
}

// Everything open is checked again; a clear "no" ends it, a failed lookup
// does not.
func TestRecheck(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(h *harness)
		ended bool
	}{
		{"nothing changed", func(h *harness) {}, false},
		{"lookup fails", func(h *harness) { h.tn.set(func(f *fakeTailnet) { f.peerErr = errors.New("down") }) }, false},
		{"tailscale stopped", func(h *harness) { h.tn.set(func(f *fakeTailnet) { f.selfErr = ErrNotRunning }) }, false},
		{"no longer approved", func(h *harness) { h.ap.set(phone.NodeID, false) }, true},
		{"another user now", func(h *harness) {
			h.tn.set(func(f *fakeTailnet) { p := f.peers[phoneIP]; p.UserID = 8; f.peers[phoneIP] = p })
		}, true},
		{"tagged now", func(h *harness) {
			h.tn.set(func(f *fakeTailnet) { p := f.peers[phoneIP]; p.Tagged = true; f.peers[phoneIP] = p })
		}, true},
		{"address moved to another node", func(h *harness) {
			h.tn.set(func(f *fakeTailnet) { f.peers[phoneIP] = Peer{UserID: 7, NodeID: "nLAPTOP"} })
			h.ap.set("nLAPTOP", true)
		}, true},
		{"node gone", func(h *harness) { h.tn.set(func(f *fakeTailnet) { delete(f.peers, phoneIP) }) }, true},
		{"this computer tagged now", func(h *harness) { h.tn.set(func(f *fakeTailnet) { f.self.Tagged = true }) }, true},
		// What this computer knows counts without Tailscale.
		{"not approved, tailscale stopped", func(h *harness) {
			h.ap.set(phone.NodeID, false)
			h.tn.set(func(f *fakeTailnet) { f.selfErr = ErrNotRunning })
		}, true},
		{"not approved, lookup fails", func(h *harness) {
			h.ap.set(phone.NodeID, false)
			h.tn.set(func(f *fakeTailnet) { f.peerErr = errors.New("down") })
		}, true},
		{"this computer tagged, lookup fails", func(h *harness) {
			h.tn.set(func(f *fakeTailnet) { f.self.Tagged = true; f.peerErr = errors.New("down") })
		}, true},
		{"this computer has no user, lookup fails", func(h *harness) {
			h.tn.set(func(f *fakeTailnet) { f.self.UserID = 0; f.peerErr = errors.New("down") })
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			conn, br, res := dialUpgrade(t, h.url, nil)
			if res.StatusCode != 101 {
				t.Fatalf("status %d", res.StatusCode)
			}
			if err := echo(t, conn, br, "one\n"); err != nil {
				t.Fatal(err)
			}
			tc.edit(h)
			h.gate.RecheckNow(context.Background())
			if tc.ended {
				if !waitClosed(conn, br) {
					t.Fatal("still open")
				}
				if !strings.Contains(h.logText(), "ended an open request: rechecked") {
					t.Errorf("log %q", h.logText())
				}
				return
			}
			if err := echo(t, conn, br, "two\n"); err != nil {
				t.Fatalf("ended: %v", err)
			}
			if tc.name != "nothing changed" {
				// What is open stays; nothing new gets in.
				if code, _ := do(t, appRequest(t, "GET", h.url+"/")); code != 403 {
					t.Errorf("a new request: %d", code)
				}
			}
		})
	}
}

// The recheck runs on its own every interval.
func TestRecheckLoop(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.gate.Recheck(ctx, 50*time.Millisecond)
	conn, br, res := dialUpgrade(t, h.url, nil)
	if res.StatusCode != 101 {
		t.Fatalf("status %d", res.StatusCode)
	}
	h.ap.set(phone.NodeID, false)
	if !waitClosed(conn, br) {
		t.Fatal("still open")
	}
}

// Removing a node ends what it has open at once, including a download
// whose handler does not watch its context.
func TestEndNode(t *testing.T) {
	h := newHarness(t)
	started := make(chan struct{})
	h.files.serve = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100000000")
		w.WriteHeader(200)
		close(started)
		chunk := bytes.Repeat([]byte("x"), 1000)
		for range 100000 {
			if _, err := w.Write(chunk); err != nil {
				return
			}
			http.NewResponseController(w).Flush()
			time.Sleep(time.Millisecond)
		}
	}
	res, err := http.DefaultClient.Do(appRequest(t, "GET", h.url+"/__ide/v1/raw"))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	<-started
	conn, br, wres := dialUpgrade(t, h.url, nil)
	if wres.StatusCode != 101 {
		t.Fatalf("status %d", wres.StatusCode)
	}
	if n := h.gate.OpenCount(); n != 2 {
		t.Errorf("open %d", n)
	}
	h.ap.set(phone.NodeID, false)
	if n := h.gate.EndNode(phone.NodeID); n != 2 {
		t.Errorf("ended %d", n)
	}
	done := make(chan error, 1)
	go func() { _, err := io.Copy(io.Discard, res.Body); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("the download looked complete")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the download went on")
	}
	if !waitClosed(conn, br) {
		t.Fatal("the WebSocket is still open")
	}
	if h.gate.EndNode("nOTHER") != 0 {
		t.Error("ended another node's")
	}
}

// removingApprovals is a removal that lands between the gate's decision
// and the request going in: the first question is answered yes, and then
// the node is removed as `handline devices remove` does it, approval first,
// then EndNode, which finds nothing open yet.
type removingApprovals struct {
	*fakeApprovals
	g    *Gate
	once sync.Once
}

func (a *removingApprovals) Approved(id string) bool {
	ok := a.fakeApprovals.Approved(id)
	a.once.Do(func() {
		a.set(id, false)
		a.g.EndNode(id)
	})
	return ok
}

func TestRemovedWhileGoingIn(t *testing.T) {
	h := newHarness(t)
	h.gate.Approvals = &removingApprovals{fakeApprovals: h.ap, g: h.gate}
	code, body := do(t, appRequest(t, "GET", h.url+"/secret"))
	if code != 403 || !strings.Contains(body, `"needs_approval"`) {
		t.Errorf("got %d %q", code, body)
	}
	if _, n := h.up.seen(); n != 0 {
		t.Error("code-server was asked")
	}
	if n := h.gate.OpenCount(); n != 0 {
		t.Errorf("open %d", n)
	}
}

func TestUpstreamDown(t *testing.T) {
	h := newHarness(t)
	os.Remove(h.up.socket)
	code, _ := do(t, appRequest(t, "GET", h.url+"/secret"))
	if code != 502 {
		t.Errorf("status %d", code)
	}
	if logs := h.logText(); strings.Contains(logs, "secret") || strings.Contains(logs, h.up.socket) {
		t.Errorf("log %q", logs)
	}
}

func TestLimitedLog(t *testing.T) {
	var buf bytes.Buffer
	l := newLimitedLog(log.New(&buf, "", 0), 10*time.Second)
	now := time.Unix(0, 0)
	l.now = func() time.Time { return now }
	l.printf("self", "refused: self")
	l.printf("self", "refused: self")
	l.printf("self", "refused: self")
	l.printf("host", "refused: host")
	now = now.Add(11 * time.Second)
	l.printf("self", "refused: self")
	want := "refused: self\nrefused: host\nrefused: self (and 2 more since the last line)\n"
	if buf.String() != want {
		t.Errorf("got %q, want %q", buf.String(), want)
	}
}

func TestCachedTailnet(t *testing.T) {
	f := newFakeTailnet()
	// Asked for more than the contract allows: kept 5 s.
	c := NewCachedTailnet(f, time.Minute)
	now := time.Unix(0, 0)
	c.now = func() time.Time { return now }
	ctx := context.Background()
	for range 3 {
		if p, err := c.WhoIs(ctx, phoneIP); err != nil || p != phone {
			t.Fatal(p, err)
		}
	}
	if n := f.whois.Load(); n != 1 {
		t.Errorf("asked %d times within the window", n)
	}
	now = now.Add(4 * time.Second)
	c.WhoIs(ctx, phoneIP)
	if n := f.whois.Load(); n != 1 {
		t.Errorf("asked again after 4 s: %d", n)
	}
	now = now.Add(1 * time.Second)
	c.WhoIs(ctx, phoneIP)
	if n := f.whois.Load(); n != 2 {
		t.Errorf("asked %d times after 5 s", n)
	}
	// Failures are not kept.
	f.set(func(f *fakeTailnet) { f.peerErr = errors.New("down") })
	now = now.Add(6 * time.Second)
	if _, err := c.WhoIs(ctx, phoneIP); err == nil {
		t.Fatal("want the error")
	}
	f.set(func(f *fakeTailnet) { f.peerErr = nil })
	if _, err := c.WhoIs(ctx, phoneIP); err != nil {
		t.Errorf("error was cached: %v", err)
	}
}
