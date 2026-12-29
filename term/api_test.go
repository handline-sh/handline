package term

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func expectError(t *testing.T, r resp, status int, code string) {
	t.Helper()
	var e struct{ Error, Message string }
	if r.status != status {
		t.Fatalf("status %d, want %d: %s", r.status, status, r.body)
	}
	r.json(t, &e)
	if e.Error != code || e.Message == "" {
		t.Fatalf("error %q (%q), want %q", e.Error, e.Message, code)
	}
}

func TestShellEcho(t *testing.T) {
	h := newHarness(t)
	s := h.create(`{"cols": 100, "rows": 30}`)
	home, _ := filepath.EvalSymlinks(h.home)
	if !s.Running || s.Cols != 100 || s.Rows != 30 || s.Title != "sh" || s.Cwd != home || s.ExitCode != nil {
		t.Fatalf("%+v", s)
	}
	c := h.dial(s.ID, randomClientID(), -1)
	if !c.hello.Reset || c.hello.From != 0 || c.hello.InputSeq != 0 || c.hello.Session.ID != s.ID || c.hello.Session.Clients != 1 {
		t.Fatalf("hello %+v", c.hello)
	}
	// The size as the terminal has it: not every /bin/sh sets COLUMNS.
	c.send(1, "echo $((6*7))-$(stty size)\r")
	c.waitOutput("42-30 100", 5*time.Second)
	if ack := c.waitText("input-ack", 5*time.Second); ack["seq"].(float64) != 1 {
		t.Fatalf("ack %v", ack)
	}
	// On macOS /bin/sh hands over to another shell, bash unless it was
	// changed, a moment after it started.
	got, _ := h.session(s.ID)
	if !slices.Contains([]string{"sh", "bash", "dash", "zsh"}, got.Foreground) {
		t.Errorf("foreground %q", got.Foreground)
	}
}

func TestCwdAndForeground(t *testing.T) {
	h := newHarness(t)
	dir := t.TempDir()
	s := h.create(`{"cwd": "` + dir + `"}`)
	real, _ := filepath.EvalSymlinks(dir)
	if s.Cwd != dir && s.Cwd != real {
		t.Fatalf("cwd %q", s.Cwd)
	}
	c := h.dial(s.ID, randomClientID(), -1)
	sub := filepath.Join(dir, "sub")
	os.Mkdir(sub, 0o755)
	c.send(1, "cd sub && sleep 30\r")
	realSub, _ := filepath.EvalSymlinks(sub)
	waitFor(t, "cwd and foreground", 5*time.Second, func() bool {
		got, _ := h.session(s.ID)
		return got.Cwd == realSub && got.Foreground == "sleep"
	})
}

func openURLPayload(session, raw string) string {
	b, _ := json.Marshal(map[string]string{"session": session, "url": raw})
	return string(b)
}

func TestOpenURLDeliversLive(t *testing.T) {
	h := newHarness(t)
	s := h.create("")
	a := h.dial(s.ID, randomClientID(), -1)
	b := h.dial(s.ID, randomClientID(), -1)
	const raw = "https://accounts.example/oauth?code=abc&state=xyz"
	r := h.do("POST", openURLPath, openURLPayload(s.ID, raw), "X-IDE-Client", "")
	if r.status != 200 {
		t.Fatalf("post: %d %s", r.status, r.body)
	}
	var out struct{ Delivered bool }
	r.json(t, &out)
	if !out.Delivered {
		t.Fatal("not delivered")
	}
	for _, c := range []*client{a, b} {
		m := c.waitText("open-url", 5*time.Second)
		if m["url"] != raw {
			t.Fatalf("open-url %v", m)
		}
	}
	// Live only: a client connecting afterwards does not get it.
	c := h.dial(s.ID, randomClientID(), -1)
	deadline := time.Now().Add(250 * time.Millisecond)
	for time.Now().Before(deadline) {
		c.pump(time.Until(deadline))
	}
	for _, m := range c.texts {
		if m["type"] == "open-url" {
			t.Fatalf("open-url replayed: %v", m)
		}
	}
	// The log names neither the URL nor the session id.
	if logs := h.log.String(); strings.Contains(logs, raw) || strings.Contains(logs, "accounts.example") || strings.Contains(logs, s.ID) {
		t.Errorf("log leaked: %q", logs)
	} else if !strings.Contains(logs, "POST /open-url 200") {
		t.Errorf("log %q", logs)
	}
}

func TestOpenURLRateLimit(t *testing.T) {
	h := newHarness(t)
	s := h.create("")
	h.dial(s.ID, randomClientID(), -1)
	const raw = "https://example.com/rate"
	for i := 1; i <= 5; i++ {
		r := h.do("POST", openURLPath, openURLPayload(s.ID, raw), "X-IDE-Client", "")
		if r.status != 200 {
			t.Fatalf("request %d: %d %s", i, r.status, r.body)
		}
		var out struct{ Delivered bool }
		r.json(t, &out)
		if !out.Delivered {
			t.Fatalf("request %d not delivered", i)
		}
	}
	expectError(t, h.do("POST", openURLPath, openURLPayload(s.ID, raw), "X-IDE-Client", ""), 429, "rate_limited")
	// Requests with nobody attached count as well.
	s2 := h.create("")
	for i := 1; i <= 5; i++ {
		r := h.do("POST", openURLPath, openURLPayload(s2.ID, raw), "X-IDE-Client", "")
		if r.status != 200 {
			t.Fatalf("detached request %d: %d %s", i, r.status, r.body)
		}
		var out struct{ Delivered bool }
		r.json(t, &out)
		if out.Delivered {
			t.Fatalf("detached request %d delivered", i)
		}
	}
	expectError(t, h.do("POST", openURLPath, openURLPayload(s2.ID, raw), "X-IDE-Client", ""), 429, "rate_limited")
}

func TestOpenURLBurstKeepsOrder(t *testing.T) {
	h := newHarness(t)
	s := h.create("")
	c := h.dial(s.ID, randomClientID(), -1)
	var want []string
	for i := 1; i <= openURLBurst; i++ {
		raw := fmt.Sprintf("https://example.com/burst/%d", i)
		want = append(want, raw)
		r := h.do("POST", openURLPath, openURLPayload(s.ID, raw), "X-IDE-Client", "")
		if r.status != 200 {
			t.Fatalf("request %d: %d %s", i, r.status, r.body)
		}
		var out struct{ Delivered bool }
		r.json(t, &out)
		if !out.Delivered {
			t.Fatalf("request %d not delivered", i)
		}
	}
	for i, raw := range want {
		m := c.waitText("open-url", 5*time.Second)
		if m["url"] != raw {
			t.Fatalf("open-url %d: %v, want %q", i+1, m, raw)
		}
	}
}

func TestOpenURLNotReplayedAfterReconnect(t *testing.T) {
	h := newHarness(t)
	s := h.create("")
	id := randomClientID()
	c := h.dial(s.ID, id, -1)
	c.send(1, "echo before-reconnect-$((6*7))\r")
	c.waitText("input-ack", 5*time.Second)
	c.waitOutput("before-reconnect-42", 5*time.Second)
	from := c.next

	const raw = "https://accounts.example/oauth?code=once&state=xyz"
	r := h.do("POST", openURLPath, openURLPayload(s.ID, raw), "X-IDE-Client", "")
	if r.status != 200 {
		t.Fatalf("post: %d %s", r.status, r.body)
	}
	var out struct{ Delivered bool }
	r.json(t, &out)
	if !out.Delivered {
		t.Fatal("not delivered")
	}
	if m := c.waitText("open-url", 5*time.Second); m["url"] != raw {
		t.Fatalf("open-url %v", m)
	}
	c.ws.CloseNow()
	c.waitClose(5 * time.Second)
	waitFor(t, "client to disconnect", 5*time.Second, func() bool {
		got, _ := h.session(s.ID)
		return got.Clients == 0
	})

	// The same client id reconnects from where it stopped: the earlier
	// open-url belongs to the old live connection and is not replayed.
	c2 := h.dial(s.ID, id, from)
	if c2.hello.From != from || c2.hello.Reset {
		t.Fatalf("hello after reconnect %+v, want from %d without reset", c2.hello, from)
	}
	deadline := time.Now().Add(250 * time.Millisecond)
	for time.Now().Before(deadline) {
		c2.pump(time.Until(deadline))
	}
	for _, m := range c2.texts {
		if m["type"] == "open-url" {
			t.Fatalf("open-url replayed after reconnect: %v", m)
		}
	}
	c2.send(2, "echo after-reconnect-$((6*7))\r")
	c2.waitOutput("after-reconnect-42", 5*time.Second)
}

func TestOpenURLErrors(t *testing.T) {
	h := newHarness(t)
	s := h.create("")
	h.dial(s.ID, randomClientID(), -1)
	const raw = "https://example.com/ok"
	good := openURLPayload(s.ID, raw)
	for _, method := range []string{"GET", "PUT", "DELETE", "PATCH"} {
		expectError(t, h.do(method, openURLPath, "", "X-IDE-Client", ""), 405, "bad_request")
	}
	// Any Origin or X-IDE-Client header is refused.
	expectError(t, h.do("POST", openURLPath, good, "X-IDE-Client", "", "Origin", "https://evil.example"), 403, "forbidden")
	// Even an Origin header with an empty value counts as present; h.do
	// treats "" as "delete", so send this one directly.
	empty := func() resp {
		req, _ := http.NewRequest("POST", h.srv.URL+openURLPath, strings.NewReader(good))
		req.Header["Origin"] = []string{""}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return resp{res.StatusCode, b}
	}
	expectError(t, empty(), 403, "forbidden")
	expectError(t, h.do("POST", openURLPath, good), 403, "forbidden")
	expectError(t, h.do("POST", openURLPath, good, "X-IDE-Client", "", "X_IDE_Client", "1"), 403, "forbidden")
	// Body problems.
	for _, body := range []string{
		`not json`,
		`{"session":"` + s.ID + `","url":"` + raw + `","extra":1}`,
		`{"session":"` + s.ID + `","url":"` + raw + `"} {}`,
		`{"session":"` + s.ID + `"`,
		`null`,
		`{"session":"short","url":"` + raw + `"}`,
		`{"session":"` + strings.ToUpper(s.ID) + `","url":"` + raw + `"}`,
		openURLPayload(s.ID, ""),
		openURLPayload(s.ID, "file:///etc/passwd"),
		openURLPayload(s.ID, "javascript:alert(1)"),
		openURLPayload(s.ID, "ftp://example.com/"),
		openURLPayload(s.ID, "//example.com/x"),
		openURLPayload(s.ID, "http://"),
		openURLPayload(s.ID, "https:///path"),
		openURLPayload(s.ID, "https://example.com/a b"),
		openURLPayload(s.ID, "https://example.com/a\nb"),
		openURLPayload(s.ID, "https://example.com/\x00"),
		openURLPayload(s.ID, "https://example.com/a\x7fb"),
		openURLPayload(s.ID, "https://example.com/"+strings.Repeat("a", 4096)),
	} {
		expectError(t, h.do("POST", openURLPath, body, "X-IDE-Client", ""), 400, "bad_request")
	}
	expectError(t, h.do("POST", openURLPath, openURLPayload(newID(), raw), "X-IDE-Client", ""), 404, "not_found")
	// Body too large.
	big := good + strings.Repeat(" ", 9<<10)
	expectError(t, h.do("POST", openURLPath, big, "X-IDE-Client", ""), 400, "bad_request")
	// Nothing leaked to the log.
	logs := h.log.String()
	if strings.Contains(logs, raw) || strings.Contains(logs, "example.com") || strings.Contains(logs, s.ID) {
		t.Errorf("log leaked: %q", logs)
	}
}

func TestSessionOpenURL(t *testing.T) {
	now := time.Unix(0, 0)
	s := &session{
		m:       &manager{cfg: config{now: func() time.Time { return now }}},
		running: true,
		conns:   map[*conn]struct{}{},
	}
	if d, l := s.openURL("https://example.com/a"); d || l {
		t.Fatalf("detached: %v %v", d, l)
	}
	// Five per window, counted even with nobody attached.
	for i := 1; i < openURLBurst; i++ {
		if d, l := s.openURL("https://example.com/a"); d || l {
			t.Fatalf("detached %d: %v %v", i, d, l)
		}
	}
	if _, l := s.openURL("https://example.com/a"); !l {
		t.Fatal("not rate limited")
	}
	now = now.Add(openURLWindow + time.Second)
	c := &conn{wake: make(chan struct{}, 1), client: &clientState{}}
	s.conns[c] = struct{}{}
	var want []string
	for i := 1; i <= openURLPending; i++ {
		if i > 1 {
			// Advance past the window each time so only the pending cap matters.
			now = now.Add(openURLWindow + time.Second)
		}
		u := fmt.Sprintf("https://example.com/%d", i)
		want = append(want, u)
		if d, l := s.openURL(u); !d || l {
			t.Fatalf("attached %d: %v %v", i, d, l)
		}
	}
	if len(c.pendingURLs) != openURLPending || !slices.Equal(c.pendingURLs, want) {
		t.Fatalf("pending %v, want %v", c.pendingURLs, want)
	}
	// A full queue is not evicted; the request is accepted but reports that
	// it was not queued for any client.
	now = now.Add(openURLWindow + time.Second)
	if d, l := s.openURL("https://example.com/overflow"); d || l {
		t.Fatalf("full queue: delivered=%v limited=%v, want false false", d, l)
	}
	if !slices.Equal(c.pendingURLs, want) {
		t.Fatalf("pending after full queue %v, want %v", c.pendingURLs, want)
	}
	s.removed = true
	if d, l := s.openURL("https://example.com/x"); d || l {
		t.Fatalf("removed: %v %v", d, l)
	}
}

func TestShellEnvBrowserAndHome(t *testing.T) {
	base := []string{"HOME=/Users/me", "HANDLINE_HOME=/var/tmp/h", "BROWSER=/old/browser"}
	env := shellEnv(base, "/bin/sh", "/Users/me", "/var/tmp/h/open-url")
	got := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if _, dup := got[k]; dup {
			t.Fatalf("%s twice", k)
		}
		got[k] = v
	}
	if got["BROWSER"] != "/var/tmp/h/open-url" {
		t.Errorf("BROWSER=%q", got["BROWSER"])
	}
	if got["HANDLINE_HOME"] != "/var/tmp/h" {
		t.Errorf("HANDLINE_HOME=%q", got["HANDLINE_HOME"])
	}
	// A helper with whitespace or a colon is left out.
	for _, bad := range []string{"/tmp/a:b", "/tmp/a b", "/tmp/a\tb", "/tmp/a\nb", "/tmp/a\rb"} {
		for _, kv := range shellEnv(nil, "/bin/sh", "/Users/me", bad) {
			if strings.HasPrefix(kv, "BROWSER=") {
				t.Errorf("%q: BROWSER=%s", bad, kv)
			}
		}
	}
	// Empty HANDLINE_HOME is not kept; a non-empty one is.
	for _, kv := range shellEnv([]string{"HANDLINE_HOME="}, "/bin/sh", "/Users/me", "") {
		if strings.HasPrefix(kv, "HANDLINE_HOME=") {
			t.Errorf("empty HANDLINE_HOME kept: %s", kv)
		}
	}
	kept := false
	for _, kv := range shellEnv([]string{"HANDLINE_HOME=/h"}, "/bin/sh", "/Users/me", "") {
		if kv == "HANDLINE_HOME=/h" {
			kept = true
		}
	}
	if !kept {
		t.Error("HANDLINE_HOME not kept")
	}
	for _, kv := range shellEnv([]string{}, "/bin/sh", "/Users/me", "") {
		if strings.HasPrefix(kv, "BROWSER=") {
			t.Errorf("BROWSER without a helper: %s", kv)
		}
	}
}

func TestSessionTermSessionEnv(t *testing.T) {
	h := newHarness(t)
	s := h.create("")
	c := h.dial(s.ID, randomClientID(), -1)
	c.send(1, "echo TERM_SID=$HANDLINE_TERM_SESSION\r")
	c.waitOutput("TERM_SID="+s.ID, 5*time.Second)
}

func TestSessionEnvSliceNotMutated(t *testing.T) {
	h := newHarness(t)
	shared := h.testEnv()
	before := slices.Clone(shared)
	h.use(func(string) *exec.Cmd {
		c := exec.Command("/bin/sh")
		c.Env = shared
		return c
	})
	s1, err := h.m.create(h.home, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := h.m.create(h.home, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(shared, before) {
		t.Fatalf("shared env changed: %v", shared)
	}
	if s1.id == s2.id {
		t.Fatal("two sessions got the same id")
	}
	for _, s := range []*session{s1, s2} {
		want := "HANDLINE_TERM_SESSION=" + s.id
		if !slices.Contains(s.cmd.Env, want) {
			t.Errorf("env %v missing %s", s.cmd.Env, want)
		}
		for _, kv := range s.cmd.Env {
			if strings.HasPrefix(kv, "HANDLINE_TERM_SESSION=") && kv != want {
				t.Errorf("env has %q, want %q", kv, want)
			}
		}
		for _, kv := range before {
			if !slices.Contains(s.cmd.Env, kv) {
				t.Errorf("env lost %q", kv)
			}
		}
	}
}

func TestBadRequests(t *testing.T) {
	h := newHarness(t)
	file := filepath.Join(t.TempDir(), "f")
	os.WriteFile(file, nil, 0o600)
	for _, body := range []string{
		`{"cwd": "/no/such/folder"}`, `{"cwd": "relative"}`, `{"cwd": "` + file + `"}`,
		`{"cols": 1}`, `{"rows": 1001}`, `not json`, `{"cols": "80"}`,
	} {
		expectError(t, h.do("POST", prefix+"/sessions", body), 400, "bad_request")
	}
	expectError(t, h.do("DELETE", prefix+"/sessions/"+newID(), ""), 404, "not_found")
	expectError(t, h.do("DELETE", prefix+"/sessions/nope", ""), 404, "not_found")
	expectError(t, h.do("PUT", prefix+"/sessions", ""), 405, "bad_request")
	expectError(t, h.do("GET", prefix+"/sessions/"+newID(), ""), 405, "bad_request")
	expectError(t, h.do("GET", prefix+"/other", ""), 404, "not_found")
	expectError(t, h.do("GET", prefix+"/sessions?a=1&a=2", ""), 400, "bad_request")

	s := h.create("")
	for _, q := range []url.Values{
		{"client": {"short"}},
		{"client": {"bad client id with spaces"}},
		{"client": {randomClientID()}, "from": {"-1"}},
		{"client": {randomClientID()}, "cols": {"80"}},
		{"client": {randomClientID()}, "cols": {"1"}, "rows": {"24"}},
	} {
		_, res, err := h.dialRaw(s.ID, q, nil)
		if err == nil || res == nil || res.StatusCode != 400 {
			t.Errorf("%v: %v", q, err)
		}
	}
	// A session that does not exist is a close code.
	ws, _, err := h.dialRaw(newID(), url.Values{"client": {randomClientID()}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = ws.Read(t.Context())
	if websocket.CloseStatus(err) != closeNoSession {
		t.Fatalf("unknown session: %v", err)
	}
}

func TestOriginAndHeader(t *testing.T) {
	h := newHarness(t)
	expectError(t, h.do("GET", prefix+"/sessions", "", "Origin", "https://evil.example"), 403, "forbidden")
	expectError(t, h.do("POST", prefix+"/sessions", "", "Origin", "null"), 403, "forbidden")
	expectError(t, h.do("GET", prefix+"/sessions", "", "X-IDE-Client", ""), 400, "bad_request")
	s := h.create("")
	_, res, err := h.dialRaw(s.ID, url.Values{"client": {randomClientID()}}, http.Header{"Origin": {h.srv.URL}})
	if err == nil || res == nil || res.StatusCode != 403 {
		t.Fatalf("origin on the socket: %v", err)
	}
	_, res, err = h.dialRaw(s.ID, url.Values{"client": {randomClientID()}}, http.Header{"X-Ide-Client": {"0"}})
	if err == nil || res == nil || res.StatusCode != 400 {
		t.Fatalf("no header on the socket: %v", err)
	}
	if r := h.do("GET", "/healthz", "", "X-IDE-Client", "", "Cookie", ""); r.status != 200 || !strings.Contains(string(r.body), `"running":1`) {
		t.Fatalf("healthz %d %s", r.status, r.body)
	}
}

func TestSignedOut(t *testing.T) {
	h := newHarness(t)
	expectError(t, h.do("GET", prefix+"/sessions", "", "Cookie", "code-server-session=bad"), 401, "signed_out")
	s := h.create("")
	_, res, err := h.dialRaw(s.ID, url.Values{"client": {randomClientID()}}, http.Header{"Cookie": {"code-server-session=bad"}})
	if err == nil || res == nil || res.StatusCode != 401 {
		t.Fatalf("signed out at connect: %v", err)
	}
	// Signed out while connected: the next check closes with 4401, and
	// the shell goes on.
	c := h.dial(s.ID, randomClientID(), -1)
	h.cs.signedOut.Store(true)
	if code := c.waitClose(5 * time.Second); code != closeSignedOut {
		t.Fatalf("close %d", code)
	}
	h.cs.signedOut.Store(false)
	if got, ok := h.session(s.ID); !ok || !got.Running {
		t.Fatal("session ended with the sign-out")
	}
	// code-server down: a check that fails does not close.
	c = h.dial(s.ID, randomClientID(), -1)
	h.cs.broken.Store(true)
	time.Sleep(600 * time.Millisecond)
	c.send(1, "echo still-here\r")
	c.waitOutput("still-here", 5*time.Second)
}

func TestExitCodes(t *testing.T) {
	h := newHarness(t)
	h.useScript("printf 'bye\\r\\n'; exit 3")
	s := h.create("")
	c := h.dial(s.ID, randomClientID(), -1)
	exit := c.waitText("exit", 5*time.Second)
	if exit["code"] != float64(3) || !strings.Contains(string(c.out), "bye") {
		t.Fatalf("exit %v, output %q", exit, c.out)
	}
	if code := c.waitClose(5 * time.Second); code != websocket.StatusNormalClosure {
		t.Fatalf("close %d", code)
	}
	got, ok := h.session(s.ID)
	if !ok || got.Running || got.ExitCode == nil || *got.ExitCode != 3 || got.Foreground != "" {
		t.Fatalf("%+v", got)
	}
	// An ended session still replays its output, then the exit.
	c = h.dial(s.ID, randomClientID(), -1)
	c.waitText("exit", 5*time.Second)
	if !strings.Contains(string(c.out), "bye") {
		t.Fatalf("replay %q", c.out)
	}

	h.useScript("kill -9 $$")
	s = h.create("")
	waitFor(t, "end", 5*time.Second, func() bool { g, _ := h.session(s.ID); return !g.Running })
	got, _ = h.session(s.ID)
	if got.ExitCode != nil {
		t.Fatalf("signal gave code %d", *got.ExitCode)
	}
	c = h.dial(s.ID, randomClientID(), -1)
	if exit := c.waitText("exit", 5*time.Second); exit["code"] != nil {
		t.Fatalf("exit %v", exit)
	}
	// Ended sessions are forgotten after a while.
	h.m.reapEndedBefore(time.Now())
	if len(h.sessions()) != 0 {
		t.Fatal("ended sessions kept")
	}
}

func TestDeleteIgnoringHangup(t *testing.T) {
	h := newHarness(t)
	h.useScript("trap '' HUP; printf 'ready\\r\\n'; while :; do sleep 1; done")
	s := h.create("")
	c := h.dial(s.ID, randomClientID(), -1)
	c.waitOutput("ready", 5*time.Second)
	ss := h.m.get(s.ID)
	start := time.Now()
	if r := h.do("DELETE", prefix+"/sessions/"+s.ID, ""); r.status != 204 {
		t.Fatalf("delete %d", r.status)
	}
	if _, ok := h.session(s.ID); ok {
		t.Fatal("deleted session still listed")
	}
	time.Sleep(200 * time.Millisecond)
	if syscall.Kill(ss.pid, 0) != nil {
		t.Fatal("the shell ignoring SIGHUP ended before the grace")
	}
	c.waitText("exit", 5*time.Second)
	if d := time.Since(start); d < h.m.cfg.hangupGrace {
		t.Fatalf("ended after %v", d)
	}
	if code := c.waitClose(5 * time.Second); code != websocket.StatusNormalClosure {
		t.Fatalf("close %d", code)
	}
	if syscall.Kill(ss.pid, 0) == nil {
		t.Fatal("shell still there")
	}
	// A plain shell goes with the SIGHUP.
	h.use(h.shell)
	s = h.create("")
	ss = h.m.get(s.ID)
	start = time.Now()
	h.do("DELETE", prefix+"/sessions/"+s.ID, "")
	<-ss.done
	if d := time.Since(start); d > 400*time.Millisecond {
		t.Fatalf("plain shell took %v", d)
	}
}

// The shell goes with the SIGHUP, but a program in its group ignores it.
func TestHangupReachesWhatOutlivesTheShell(t *testing.T) {
	for _, end := range []string{"delete", "shutdown"} {
		t.Run(end, func(t *testing.T) {
			h := newHarness(t)
			h.useScript("sh -c 'trap \"\" HUP; printf \"child %d.\" $$; while :; do sleep 1; done' & wait")
			s := h.create("")
			c := h.dial(s.ID, randomClientID(), -1)
			c.waitOutput(".", 5*time.Second)
			_, after, _ := strings.Cut(string(c.out), "child ")
			child, err := strconv.Atoi(strings.TrimSuffix(after, "."))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })
			ss := h.m.get(s.ID)
			if end == "delete" {
				h.do("DELETE", prefix+"/sessions/"+s.ID, "")
				<-ss.done
				if syscall.Kill(child, 0) != nil {
					t.Fatal("the child went before the grace")
				}
			} else {
				h.m.shutdown()
			}
			waitFor(t, "the child's end", 2*time.Second, func() bool { return syscall.Kill(child, 0) != nil })
		})
	}
}

// TestEndWithTerminalHeld ends a shell while a program it started still has
// the terminal open, which on Linux keeps the terminal alive. The session
// ends at once all the same, with everything the shell wrote.
func TestEndWithTerminalHeld(t *testing.T) {
	const lines = 3000
	for _, c := range []struct{ name, left string }{
		{"quiet", "exec sleep 30"},
		{"writing", "exec yes"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, func(c *config) { c.ringSize, c.maxLag = 16<<20, 16<<20 })
			h.useScript(fmt.Sprintf(`i=0; while [ $i -lt %d ]; do i=$((i+1)); echo "line $i."; done
(trap '' HUP; %s) & echo "left $!."; echo last-of-all; exit 4`, lines, c.left))
			s := h.create("")
			cl := h.dial(s.ID, randomClientID(), 0)
			exit := cl.waitText("exit", 20*time.Second)
			// What yes wrote may be anywhere in between.
			out := strings.NewReplacer("y", "", "\r", "", "\n", "").Replace(string(cl.out))
			_, after, _ := strings.Cut(out, "left ")
			pid, _, _ := strings.Cut(after, ".")
			if n, err := strconv.Atoi(pid); err == nil && n > 1 {
				t.Cleanup(func() { _ = syscall.Kill(n, syscall.SIGKILL) })
			}
			if exit["code"] != float64(4) || !strings.Contains(out, fmt.Sprintf("line %d.", lines)) || !strings.Contains(out, "last-of-all") {
				t.Fatalf("exit %v, or the shell's last output is gone; tail %q", exit, tail(cl.out))
			}
		})
	}
}

func TestSessionLimit(t *testing.T) {
	h := newHarness(t)
	h.useScript("exec sleep 60")
	var ids []string
	for i := 0; i < 16; i++ {
		ids = append(ids, h.create("").ID)
	}
	expectError(t, h.do("POST", prefix+"/sessions", ""), 409, "too_many")
	h.do("DELETE", prefix+"/sessions/"+ids[0], "")
	waitFor(t, "a free slot", 5*time.Second, func() bool { return h.m.running() < 16 })
	h.create("")
	if n := len(h.sessions()); n != 16 {
		t.Fatalf("%d sessions", n)
	}
	// Ended sessions do not count.
	h.useScript("exit 0")
	for _, id := range ids[1:4] {
		h.do("DELETE", prefix+"/sessions/"+id, "")
	}
	waitFor(t, "free slots", 5*time.Second, func() bool { return h.m.running() == 13 })
	for i := 0; i < 3; i++ {
		h.create("")
	}
	waitFor(t, "ended", 5*time.Second, func() bool { return h.m.running() == 13 })
	h.useScript("exec sleep 60")
	h.create("")
}

func TestResizeByTwoClients(t *testing.T) {
	h := newHarness(t)
	h.useHelper("winch")
	s := h.create(`{"cols": 80, "rows": 24}`)
	a := h.dial(s.ID, randomClientID(), -1, "cols", "80", "rows", "24")
	a.waitOutput("SIZE 24 80", 5*time.Second)
	b := h.dial(s.ID, randomClientID(), -1, "cols", "90", "rows", "20")
	if m := a.waitText("size", 5*time.Second); m["cols"] != float64(90) || m["rows"] != float64(20) {
		t.Fatalf("size to a %v", m)
	}
	a.sendJSON(map[string]any{"type": "resize", "cols": 100, "rows": 30})
	if m := b.waitText("size", 5*time.Second); m["cols"] != float64(100) || m["rows"] != float64(30) {
		t.Fatalf("size to b %v", m)
	}
	b.waitOutput("WINCH 30 100", 5*time.Second)
	if got, _ := h.session(s.ID); got.Cols != 100 || got.Rows != 30 || got.Clients != 2 {
		t.Fatalf("%+v", got)
	}
	// b types: its size wins again.
	b.send(1, "x")
	if m := a.waitText("size", 5*time.Second); m["cols"] != float64(90) || m["rows"] != float64(20) {
		t.Fatalf("size after typing %v", m)
	}
	b.waitOutput("WINCH 20 90", 5*time.Second)
	for _, bad := range []map[string]any{{"type": "resize", "cols": 1, "rows": 30}, {"type": "resize", "cols": 10}} {
		c := h.dial(s.ID, randomClientID(), -1)
		c.sendJSON(bad)
		if code := c.waitClose(5 * time.Second); code != closeBadMsg {
			t.Fatalf("%v: close %d", bad, code)
		}
	}
	c := h.dial(s.ID, randomClientID(), -1)
	c.sendJSON(map[string]any{"type": "something-new"})
	c.ws.Write(t.Context(), websocket.MessageText, []byte("{not json"))
	if code := c.waitClose(5 * time.Second); code != closeBadMsg {
		t.Fatalf("bad JSON: close %d", code)
	}
}

func TestReplacedClient(t *testing.T) {
	h := newHarness(t)
	s := h.create("")
	id := randomClientID()
	a := h.dial(s.ID, id, -1)
	a.send(1, "echo one\r")
	a.waitText("input-ack", 5*time.Second)
	b := h.dial(s.ID, id, 0)
	if code := a.waitClose(5 * time.Second); code != closeReplaced {
		t.Fatalf("close %d", code)
	}
	// What the shell echoed before this connection is a replay.
	if b.hello.InputSeq != 1 || b.hello.Reset || b.hello.End <= b.hello.From {
		t.Fatalf("hello %+v", b.hello)
	}
	b.send(2, "echo two\r")
	b.waitOutput("two", 5*time.Second)
}

func TestGap(t *testing.T) {
	h := newHarness(t)
	s := h.create("")
	c := h.dial(s.ID, randomClientID(), -1)
	c.send(1, "echo a\r")
	c.send(3, "echo c\r")
	if code := c.waitClose(5 * time.Second); code != closeBadMsg {
		t.Fatalf("close %d", code)
	}
	// A client the service does not know starts where it says: as one it
	// forgot would, sending again what was not acknowledged.
	c = h.dial(s.ID, randomClientID(), -1)
	c.send(41, "echo for$((40+2))\r")
	c.send(42, "echo for$((40+3))\r")
	c.waitOutput("for43", 5*time.Second)
	c.send(44, "x")
	if code := c.waitClose(5 * time.Second); code != closeBadMsg {
		t.Fatalf("gap after a late start: close %d", code)
	}
	c = h.dial(s.ID, randomClientID(), -1)
	c.send(0, "x")
	if code := c.waitClose(5 * time.Second); code != closeBadMsg {
		t.Fatalf("seq 0: close %d", code)
	}
	c = h.dial(s.ID, randomClientID(), -1)
	c.send(1, strings.Repeat("x", maxInput+1))
	if code := c.waitClose(5 * time.Second); code != closeBadMsg {
		t.Fatalf("too long: close %d", code)
	}
}
