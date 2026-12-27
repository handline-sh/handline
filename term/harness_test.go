package term

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/handline-sh/handline/internal/cookieauth"
)

const goodCookie = "code-server-session=ok"

// fakeCodeServer answers /login like code-server: a redirect for a good
// session cookie, the form for anything else.
type fakeCodeServer struct {
	srv       *httptest.Server
	signedOut atomic.Bool
	broken    atomic.Bool
	asks      atomic.Int64
}

func newFakeCodeServer(t *testing.T) *fakeCodeServer {
	f := &fakeCodeServer{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.asks.Add(1)
		if f.broken.Load() {
			w.WriteHeader(500)
			return
		}
		if r.URL.Path != "/login" {
			w.WriteHeader(404)
			return
		}
		if !f.signedOut.Load() && strings.Contains(r.Header.Get("Cookie"), goodCookie) {
			w.Header().Set("Location", "./")
			w.WriteHeader(302)
			return
		}
		w.WriteHeader(200)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

type harness struct {
	t    *testing.T
	m    *manager
	srv  *httptest.Server
	cs   *fakeCodeServer
	home string
	log  *lockedBuffer

	mu  sync.Mutex
	cmd func(cwd string) *exec.Cmd
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func testConfig(h *harness) config {
	return config{
		command: func(cwd string) *exec.Cmd {
			h.mu.Lock()
			f := h.cmd
			h.mu.Unlock()
			c := f(cwd)
			c.Dir = cwd
			return c
		},
		home:         h.home,
		now:          time.Now,
		ringSize:     64 << 10,
		maxLag:       32 << 10,
		maxRunning:   16,
		maxEnded:     16,
		keepEnded:    10 * time.Minute,
		hangupGrace:  500 * time.Millisecond,
		drainWait:    time.Minute, // a session whose end waits for this fails its test
		maxQueued:    256 << 10,
		clientTTL:    24 * time.Hour,
		maxClients:   256,
		pingInterval: 200 * time.Millisecond,
		pingTimeout:  2 * time.Second,
		recheck:      200 * time.Millisecond,
		nudgeDelay:   100 * time.Millisecond,
		closeTimeout: time.Second,
	}
}

func newHarness(t *testing.T, mod ...func(*config)) *harness {
	t.Helper()
	h := &harness{t: t, cs: newFakeCodeServer(t), home: t.TempDir(), log: &lockedBuffer{}}
	h.cmd = h.shell
	cfg := testConfig(h)
	for _, f := range mod {
		f(&cfg)
	}
	u, _ := url.Parse(h.cs.srv.URL)
	auth := cookieauth.New(u)
	// Short, so that a sign-out shows at the next check.
	auth.TTL = 100 * time.Millisecond
	logger := log.New(io.MultiWriter(h.log), "", 0)
	h.m = newManager(cfg, logger)
	h.srv = httptest.NewServer(&server{logger: logger, auth: auth, clientHeader: true, m: h.m})
	t.Cleanup(h.close)
	return h
}

func (h *harness) close() {
	h.srv.CloseClientConnections()
	h.srv.Close()
	h.m.shutdown()
	h.m.wg.Wait()
}

// testEnv is the environment of test shells: a home of their own, so
// that nothing reads or writes the real one's history or settings.
func (h *harness) testEnv(extra ...string) []string {
	return append([]string{
		"PATH=/usr/bin:/bin:/usr/sbin:/sbin",
		"HOME=" + h.home,
		"TERM=xterm-256color",
		"LANG=en_US.UTF-8",
		"PS1=$ ",
		"HISTFILE=/dev/null",
		"ENV=",
	}, extra...)
}

// shell is an interactive /bin/sh.
func (h *harness) shell(string) *exec.Cmd {
	c := exec.Command("/bin/sh")
	c.Env = h.testEnv()
	return c
}

func (h *harness) use(f func(cwd string) *exec.Cmd) {
	h.mu.Lock()
	h.cmd = f
	h.mu.Unlock()
}

func (h *harness) useScript(script string) {
	h.use(func(string) *exec.Cmd {
		c := exec.Command("/bin/sh", "-c", script)
		c.Env = h.testEnv()
		return c
	})
}

func (h *harness) useHelper(mode string, env ...string) {
	exe, err := os.Executable()
	if err != nil {
		h.t.Fatal(err)
	}
	h.use(func(string) *exec.Cmd {
		c := exec.Command(exe)
		c.Env = h.testEnv(append([]string{"TERM_TEST_HELPER=" + mode}, env...)...)
		return c
	})
}

type resp struct {
	status int
	body   []byte
}

func (r resp) json(t *testing.T, v any) {
	t.Helper()
	if err := json.Unmarshal(r.body, v); err != nil {
		t.Fatalf("decode %q: %v", r.body, err)
	}
}

func (h *harness) do(method, path string, body string, hdr ...string) resp {
	h.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, h.srv.URL+path, rd)
	req.Header.Set("X-IDE-Client", "1")
	req.Header.Set("Cookie", goodCookie)
	for i := 0; i+1 < len(hdr); i += 2 {
		if hdr[i+1] == "" {
			req.Header.Del(hdr[i])
		} else {
			req.Header.Set(hdr[i], hdr[i+1])
		}
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{res.StatusCode, b}
}

func (h *harness) create(body string) sessionJSON {
	h.t.Helper()
	r := h.do("POST", prefix+"/sessions", body)
	if r.status != 201 {
		h.t.Fatalf("create: %d %s (log: %s)", r.status, r.body, strings.TrimSpace(h.log.String()))
	}
	var s sessionJSON
	r.json(h.t, &s)
	return s
}

func (h *harness) sessions() []sessionJSON {
	h.t.Helper()
	r := h.do("GET", prefix+"/sessions", "")
	if r.status != 200 {
		h.t.Fatalf("list: %d %s", r.status, r.body)
	}
	var b struct{ Sessions []sessionJSON }
	r.json(h.t, &b)
	return b.Sessions
}

func (h *harness) session(id string) (sessionJSON, bool) {
	for _, s := range h.sessions() {
		if s.ID == id {
			return s, true
		}
	}
	return sessionJSON{}, false
}

// --- a test client --------------------------------------------------------

type wsMsg struct {
	typ  websocket.MessageType
	data []byte
	err  error
}

type client struct {
	t     *testing.T
	ws    *websocket.Conn
	id    string
	msgs  chan wsMsg
	hello helloMsg
	next  int64
	out   []byte
	texts []map[string]any
	err   error // set when the connection ended
}

func randomClientID() string {
	return "client-" + newID()[:20]
}

func (h *harness) dialRaw(sessionID string, q url.Values, hdr http.Header) (*websocket.Conn, *http.Response, error) {
	if hdr == nil {
		hdr = http.Header{}
	}
	if _, ok := hdr["X-Ide-Client"]; !ok {
		hdr.Set("X-IDE-Client", "1")
	}
	if _, ok := hdr["Cookie"]; !ok {
		hdr.Set("Cookie", goodCookie)
	}
	u := "ws" + strings.TrimPrefix(h.srv.URL, "http") + prefix + "/sessions/" + sessionID + "/socket?" + q.Encode()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, res, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPHeader: hdr, CompressionMode: websocket.CompressionDisabled})
	if ws != nil {
		ws.SetReadLimit(1 << 20)
	}
	return ws, res, err
}

// dial connects and reads the hello. from < 0 leaves it out.
func (h *harness) dial(sessionID, clientID string, from int64, extra ...string) *client {
	h.t.Helper()
	c, err := h.tryDial(sessionID, clientID, from, extra...)
	if err != nil {
		h.t.Fatalf("no hello: %v", err)
	}
	return c
}

// tryDial is dial for a session that may drop the client before its hello,
// as one does that writes faster than the hello gets out.
func (h *harness) tryDial(sessionID, clientID string, from int64, extra ...string) (*client, error) {
	h.t.Helper()
	q := url.Values{"client": {clientID}}
	if from >= 0 {
		q.Set("from", itoa64(from))
	}
	for i := 0; i+1 < len(extra); i += 2 {
		q.Set(extra[i], extra[i+1])
	}
	ws, _, err := h.dialRaw(sessionID, q, nil)
	if err != nil {
		h.t.Fatalf("dial: %v", err)
	}
	c := &client{t: h.t, ws: ws, id: clientID, msgs: make(chan wsMsg, 1024)}
	go func() {
		for {
			typ, data, err := ws.Read(context.Background())
			c.msgs <- wsMsg{typ, data, err}
			if err != nil {
				return
			}
		}
	}()
	m := c.recv(5 * time.Second)
	if m.err != nil {
		ws.CloseNow()
		return nil, m.err
	}
	if m.typ != websocket.MessageText {
		h.t.Fatal("no hello: a binary message")
	}
	if err := json.Unmarshal(m.data, &c.hello); err != nil || c.hello.Type != "hello" {
		h.t.Fatalf("bad hello %s", m.data)
	}
	c.next = c.hello.From
	h.t.Cleanup(func() { ws.CloseNow() })
	return c, nil
}

func itoa64(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func (c *client) recv(timeout time.Duration) wsMsg {
	select {
	case m := <-c.msgs:
		return m
	case <-time.After(timeout):
		return wsMsg{err: context.DeadlineExceeded}
	}
}

// pump handles one message: output is checked for contiguous offsets and
// kept. It returns false when the connection has ended or nothing came.
func (c *client) pump(timeout time.Duration) bool {
	c.t.Helper()
	if c.err != nil {
		return false
	}
	m := c.recv(timeout)
	if m.err != nil {
		if m.err != context.DeadlineExceeded {
			c.err = m.err
		}
		return false
	}
	switch m.typ {
	case websocket.MessageBinary:
		if len(m.data) < 8 {
			c.t.Fatalf("short binary message")
		}
		off := int64(binary.BigEndian.Uint64(m.data[:8]))
		if off != c.next {
			c.t.Fatalf("output at %d, expected %d", off, c.next)
		}
		c.out = append(c.out, m.data[8:]...)
		c.next += int64(len(m.data) - 8)
	case websocket.MessageText:
		var v map[string]any
		if err := json.Unmarshal(m.data, &v); err != nil {
			c.t.Fatalf("bad text %s", m.data)
		}
		c.texts = append(c.texts, v)
	}
	return true
}

// until pumps until cond holds, failing after timeout.
func (c *client) until(what string, timeout time.Duration, cond func() bool) {
	c.t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		left := time.Until(deadline)
		if left <= 0 {
			c.t.Fatalf("timed out waiting for %s; output tail %q; err %v", what, tail(c.out), c.err)
		}
		if !c.pump(left) && c.err != nil && !cond() {
			c.t.Fatalf("connection ended waiting for %s: %v; output tail %q", what, c.err, tail(c.out))
		}
	}
}

func tail(b []byte) []byte {
	if len(b) > 300 {
		return b[len(b)-300:]
	}
	return b
}

func (c *client) waitOutput(s string, timeout time.Duration) {
	c.t.Helper()
	c.until("output "+s, timeout, func() bool { return bytes.Contains(c.out, []byte(s)) })
}

// text returns the first unseen text message of the type.
func (c *client) waitText(typ string, timeout time.Duration) map[string]any {
	c.t.Helper()
	var found map[string]any
	c.until("message "+typ, timeout, func() bool {
		for i, m := range c.texts {
			if m["type"] == typ {
				found = m
				c.texts = append(c.texts[:i:i], c.texts[i+1:]...)
				return true
			}
		}
		return false
	})
	return found
}

// waitClose reads until the connection ends and returns the close code.
func (c *client) waitClose(timeout time.Duration) websocket.StatusCode {
	c.t.Helper()
	deadline := time.Now().Add(timeout)
	for c.err == nil {
		if time.Now().After(deadline) {
			c.t.Fatalf("connection did not close")
		}
		c.pump(time.Until(deadline))
	}
	return websocket.CloseStatus(c.err)
}

func (c *client) send(seq uint64, data string) error {
	b := make([]byte, 8+len(data))
	binary.BigEndian.PutUint64(b, seq)
	copy(b[8:], data)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return c.ws.Write(ctx, websocket.MessageBinary, b)
}

func (c *client) sendJSON(v any) error {
	b, _ := json.Marshal(v)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return c.ws.Write(ctx, websocket.MessageText, b)
}

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
