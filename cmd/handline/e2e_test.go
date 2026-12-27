package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/handline-sh/handline/internal/state"
)

// e2e is one computer running handline, with a fake tailnet in front.
type e2e struct {
	t     *testing.T
	h     *state.Home
	tn    *fakeTailnet
	net   *fakeNet
	deps  serveDeps
	logs  *syncBuffer
	proj  string
	home  string
	phone *http.Client
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func newSyncBuffer() *syncBuffer { return &syncBuffer{} }

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func newE2E(t *testing.T) *e2e {
	t.Helper()
	base := shortTemp(t)
	e := &e2e{t: t, tn: newFakeTailnet(), net: newFakeNet(), logs: newSyncBuffer()}
	e.home = filepath.Join(base, "user")
	e.proj = filepath.Join(base, "proj")
	os.Mkdir(e.home, 0o700)
	os.Mkdir(e.proj, 0o700)
	os.WriteFile(filepath.Join(e.proj, "README.md"), []byte("hello\n"), 0o600)
	t.Setenv("HANDLINE_HOME", filepath.Join(base, "h"))
	h, err := state.Open(filepath.Join(base, "h"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	e.h = h
	cs := fakeCodeServerScript(t, base, "FAKE_CS_RECORD="+filepath.Join(base, "cs-args"))
	if err := h.WriteConfig(state.Config{Folders: []string{e.proj}, CodeServer: cs}); err != nil {
		t.Fatal(err)
	}
	e.deps = serveDeps{
		tailnet:      e.tn,
		listen:       e.net.listen,
		termCommand:  termCommand(e.home),
		logger:       log.New(e.logs, "serve: ", 0),
		addrEvery:    50 * time.Millisecond,
		recheckEvery: 200 * time.Millisecond,
	}
	e.phone = e.net.client(phoneIP)
	t.Cleanup(func() { stopTerm(t, h) })
	return e
}

func (e *e2e) get(c *http.Client, path string) (int, string) {
	e.t.Helper()
	return e.do(c, "GET", path, nil, nil)
}

func (e *e2e) do(c *http.Client, method, path string, body io.Reader, header http.Header) (int, string) {
	e.t.Helper()
	req, _ := http.NewRequest(method, "http://"+label+path, body)
	for k, v := range header {
		req.Header[k] = v
	}
	res, err := c.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// cli runs a handline command in this process, against the same folder.
func (e *e2e) cli(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(args, &out, &errb)
	return code, out.String(), errb.String()
}

// termConn is a terminal WebSocket, as the app speaks it.
type termConn struct {
	ws  *websocket.Conn
	out []byte
	end int64
	seq uint64
}

func (e *e2e) dialTerm(id, client string, from int64, seq uint64) *termConn {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	u := "ws://" + label + "/__ide/term/v1/sessions/" + id + "/socket?client=" + client
	if from >= 0 {
		u += "&from=" + strconv.FormatInt(from, 10)
	}
	ws, _, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPClient: e.phone})
	if err != nil {
		e.t.Fatalf("terminal WebSocket: %v", err)
	}
	ws.SetReadLimit(4 << 20)
	tc := &termConn{ws: ws, seq: seq}
	_, msg, err := ws.Read(ctx)
	if err != nil || !bytes.Contains(msg, []byte(`"hello"`)) {
		e.t.Fatalf("hello: %q %v", msg, err)
	}
	var hello struct{ From, End int64 }
	json.Unmarshal(msg, &hello)
	tc.end = hello.From
	return tc
}

func (tc *termConn) send(t *testing.T, s string) {
	t.Helper()
	tc.seq++
	msg := make([]byte, 8+len(s))
	binary.BigEndian.PutUint64(msg, tc.seq)
	copy(msg[8:], s)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tc.ws.Write(ctx, websocket.MessageBinary, msg); err != nil {
		t.Fatal(err)
	}
}

// waitOutput reads until the output holds want.
func (tc *termConn) waitOutput(t *testing.T, want string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for !bytes.Contains(tc.out, []byte(want)) {
		typ, msg, err := tc.ws.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for %q: %v; got %q", want, err, tc.out)
		}
		if typ == websocket.MessageBinary && len(msg) >= 8 {
			tc.out = append(tc.out, msg[8:]...)
			tc.end = int64(binary.BigEndian.Uint64(msg)) + int64(len(msg)-8)
		}
	}
}

// closed reports whether the server ends the connection soon.
func (tc *termConn) closed() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		_, _, err := tc.ws.Read(ctx)
		if err != nil {
			return ctx.Err() == nil
		}
	}
}

func lineClosed(c net.Conn, br *bufio.Reader) bool {
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err := br.ReadByte()
	var ne net.Error
	return err != nil && !(errors.As(err, &ne) && ne.Timeout())
}

func TestEndToEnd(t *testing.T) {
	e := newE2E(t)
	srv, stopServe := startServe(t, e.h, e.deps, e.net)
	if got := e.net.asked[0]; got != netip.AddrPortFrom(selfIP, state.DefaultPort) {
		t.Errorf("listened on %v, want the tailnet address", got)
	}
	if fi, err := os.Lstat(e.h.Path(state.ControlSocket)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("control socket: %v %v", fi, err)
	}

	// Refused: another user's node, and this computer itself. A bare 403.
	for _, src := range []netip.Addr{strangerIP, selfIP} {
		code, body := e.get(e.net.client(src), "/__gate/v1/hello")
		if code != 403 || body != "forbidden\n" {
			t.Errorf("from %v: %d %q", src, code, body)
		}
	}
	// The wrong name, from the phone: a bare 403 too, and no waiting.
	req, _ := http.NewRequest("GET", "http://localhost/__gate/v1/hello", nil)
	if res, err := e.phone.Do(req); err != nil || res.StatusCode != 403 {
		t.Errorf("plain localhost: %v %v", res, err)
	}

	// Waiting: the user's phone, not approved yet.
	code, body := e.get(e.phone, "/__gate/v1/hello")
	if code != 403 || !strings.Contains(body, `"needs_approval"`) {
		t.Fatalf("not approved: %d %q", code, body)
	}
	code, out, _ := e.cli("devices")
	if code != 0 || !strings.Contains(out, "Waiting for approval") || !strings.Contains(out, "Alex's iPhone") || !strings.Contains(out, "nPHONE") {
		t.Fatalf("devices: %d %q", code, out)
	}
	if strings.Contains(out, "stranger") {
		t.Errorf("another user's node is waiting: %q", out)
	}

	// Allowed, from the terminal, by name.
	if code, out, errs := e.cli("devices", "allow", "Alex's iPhone"); code != 0 || !strings.Contains(out, "Approved Alex's iPhone") {
		t.Fatalf("allow: %d %q %q", code, out, errs)
	}
	code, body = e.get(e.phone, "/__gate/v1/hello")
	var hello map[string]any
	json.Unmarshal([]byte(body), &hello)
	if code != 200 || hello["name"] != "mac" || hello["terminal"] != true || hello["files"] != true || hello["ide"] != "ready" {
		t.Fatalf("hello: %d %q", code, body)
	}

	// Files: only the folder in config.json, read and write.
	code, body = e.get(e.phone, "/__ide/v1/roots")
	var roots struct {
		Roots []struct{ ID, Name, Path string }
	}
	json.Unmarshal([]byte(body), &roots)
	if code != 200 || len(roots.Roots) != 1 || roots.Roots[0].Name != "proj" || strings.Contains(body, e.home) {
		t.Fatalf("roots: %d %q", code, body)
	}
	// The id is made from the folder's own path: the app keeps drafts by
	// it, so it must not pass to another folder of the same name.
	root := roots.Roots[0].ID
	if !strings.HasPrefix(root, "proj-") {
		t.Errorf("root id %q", root)
	}
	code, body = e.do(e.phone, "PUT", "/__ide/v1/file?root="+root+"&path=new.txt", strings.NewReader("written\n"), http.Header{"If-None-Match": {"*"}})
	if code != 201 {
		t.Fatalf("save: %d %q", code, body)
	}
	if b, _ := os.ReadFile(filepath.Join(e.proj, "new.txt")); string(b) != "written\n" {
		t.Fatalf("saved %q", b)
	}
	// A web page on the same origin cannot write: Origin on a PUT.
	code, _ = e.do(e.phone, "PUT", "/__ide/v1/file?root="+root+"&path=page.txt", strings.NewReader("x"),
		http.Header{"If-None-Match": {"*"}, "Origin": {"http://" + label}})
	if code != 403 {
		t.Errorf("PUT with Origin: %d", code)
	}

	// A terminal over a WebSocket.
	code, body = e.do(e.phone, "POST", "/__ide/term/v1/sessions", strings.NewReader(`{"cwd":"`+e.proj+`"}`), nil)
	var sess struct{ ID string }
	if json.Unmarshal([]byte(body), &sess); code != 201 || sess.ID == "" {
		t.Fatalf("new session: %d %q", code, body)
	}
	const client = "e2e-client-0123456789"
	tc := e.dialTerm(sess.ID, client, -1, 0)
	tc.send(t, "echo e2e-$((40+2))\n")
	tc.waitOutput(t, "e2e-42")
	var st statusJSON
	if err := e.control().call("GET", "/v1/status", nil, &st); err != nil || !st.Terminal || st.TermPid == 0 || st.Shells != 1 {
		t.Fatalf("status: %+v %v", st, err)
	}
	termPid := st.TermPid

	// Restart serve: the shell goes on, in the same `handline term`.
	stopServe()
	if !tc.closed() {
		t.Error("the terminal WebSocket outlived serve")
	}
	if syscall.Kill(termPid, 0) != nil {
		t.Fatal("handline term ended with serve")
	}
	srv, stopServe = startServe(t, e.h, e.deps, e.net)
	if err := e.control().call("GET", "/v1/status", nil, &st); err != nil || st.TermPid != termPid || st.Shells != 1 {
		t.Fatalf("after restart: %+v %v", st, err)
	}
	tc2 := e.dialTerm(sess.ID, client, tc.end, tc.seq)
	tc2.send(t, "echo again-$((1+1))\n")
	tc2.waitOutput(t, "again-2")

	// The IDE: code-server starts when first asked for, on a private
	// socket, and gets the request and its WebSocket as they were, without
	// the app's header.
	code, body = e.get(e.phone, "/?folder="+e.proj)
	if code != 200 || body != `code-server GET /?folder=`+e.proj+` host=`+label+` client=""` {
		t.Fatalf("IDE: %d %q", code, body)
	}
	if fi, err := os.Lstat(e.h.Path(state.IDESocket)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("code-server socket: %v %v", fi, err)
	}
	idePid := srv.ide.Pid()
	if idePid == 0 {
		t.Fatal("no code-server pid")
	}
	ide, br, status := e.net.rawUpgrade(t, phoneIP, "/stable-x/socket")
	if status != 101 {
		t.Fatalf("IDE WebSocket: %d", status)
	}
	ide.SetDeadline(time.Now().Add(5 * time.Second))
	io.WriteString(ide, "ping\n")
	if line, err := br.ReadString('\n'); err != nil || line != "PING\n" {
		t.Fatalf("IDE WebSocket echo %q %v", line, err)
	}
	ide.SetDeadline(time.Time{})

	// Removed while open: both WebSockets end at once, and the phone
	// waits for approval again.
	code, out, _ = e.cli("devices", "remove", "nphone")
	if code != 0 || !strings.Contains(out, "ended 2 open connection") {
		t.Fatalf("remove: %d %q", code, out)
	}
	if !tc2.closed() {
		t.Error("the terminal WebSocket stayed open")
	}
	if !lineClosed(ide, br) {
		t.Error("the IDE WebSocket stayed open")
	}
	if code, body := e.get(e.phone, "/__gate/v1/hello"); code != 403 || !strings.Contains(body, "needs_approval") {
		t.Errorf("after remove: %d %q", code, body)
	}

	// Stopping serve stops code-server and removes its socket; the
	// terminal service goes on.
	stopServe()
	if syscall.Kill(idePid, 0) == nil {
		t.Error("code-server outlived serve")
	}
	if _, err := os.Lstat(e.h.Path(state.IDESocket)); err == nil {
		t.Error("code-server's socket was left")
	}
	if _, err := os.Lstat(e.h.Path(state.ControlSocket)); err == nil {
		t.Error("the control socket was left")
	}
	if syscall.Kill(termPid, 0) != nil {
		t.Error("handline term ended with serve")
	}

	// Nothing the log should not have.
	logs := e.logs.String()
	for _, bad := range []string{"iPhone", "nPHONE", "stranger", "new.txt", e.proj, "e2e-", "folder=", "100.64.0.2", "100.64.0.3"} {
		if strings.Contains(logs, bad) {
			t.Errorf("log has %q:\n%s", bad, logs)
		}
	}
	for _, want := range []string{"refused: other-user", "refused: self", "refused: not-approved", "a device was approved", "a device was removed"} {
		if !strings.Contains(logs, want) {
			t.Errorf("log lacks %q:\n%s", want, logs)
		}
	}
}

func (e *e2e) control() control { return control{sock: e.h.Path(state.ControlSocket)} }

// A node that turns into another user's while it has a WebSocket open is
// ended by the recheck, and so is one whose approval goes from
// devices.json by hand.
func TestEndToEndRecheck(t *testing.T) {
	e := newE2E(t)
	_, _ = startServe(t, e.h, e.deps, e.net)
	e.get(e.phone, "/__gate/v1/hello")
	if code, _, errs := e.cli("devices", "allow", "nPHONE"); code != 0 {
		t.Fatal(errs)
	}
	c, br, status := e.net.rawUpgrade(t, phoneIP, "/x")
	if status != 101 {
		t.Fatalf("status %d", status)
	}
	e.tn.set(func(f *fakeTailnet) { p := f.peers[phoneIP]; p.UserID = 9; f.peers[phoneIP] = p })
	// Within the cache's 5 s and the 200 ms recheck.
	start := time.Now()
	if !lineClosedWithin(c, br, 8*time.Second) {
		t.Fatal("still open")
	}
	t.Logf("ended after %v", time.Since(start).Round(time.Millisecond))
	e.tn.set(func(f *fakeTailnet) { p := f.peers[phoneIP]; p.UserID = 7; f.peers[phoneIP] = p })

	waitFor(t, "the phone back in", 8*time.Second, func() bool { code, _ := e.get(e.phone, "/__gate/v1/hello"); return code == 200 })
	c, br, status = e.net.rawUpgrade(t, phoneIP, "/x")
	if status != 101 {
		t.Fatalf("status %d", status)
	}
	// devices.json emptied by hand: nobody is approved, and what is open
	// ends at the next recheck.
	os.WriteFile(e.h.Path(state.DevicesFile), []byte(`{"version":1,"devices":[]}`), 0o600)
	if !lineClosedWithin(c, br, 5*time.Second) {
		t.Fatal("still open after devices.json changed")
	}
	// Corrupt: nobody, never everybody.
	os.WriteFile(e.h.Path(state.DevicesFile), []byte(`{"version":1,"devices":[{"id":"nPHONE"`), 0o600)
	if code, _ := e.get(e.phone, "/__gate/v1/hello"); code != 403 {
		t.Errorf("corrupt devices.json let the phone in: %d", code)
	}
	if code, _, errs := e.cli("devices", "allow", "nPHONE"); code == 0 || !strings.Contains(errs, "cannot be read") {
		t.Errorf("allow over a corrupt file: %d %q", code, errs)
	}
}

func lineClosedWithin(c net.Conn, br *bufio.Reader, d time.Duration) bool {
	c.SetReadDeadline(time.Now().Add(d))
	_, err := br.ReadByte()
	var ne net.Error
	return err != nil && !(errors.As(err, &ne) && ne.Timeout())
}

// While macOS asks about a guarded folder inside a shared one (here the
// shared folder's own look stands for ~/Documents inside the home folder:
// the file service can read the folder itself), /roots lists the folder
// and says something is pending, without waiting; answered, that goes.
func TestEndToEndRootsPendingWhileMacOSAsks(t *testing.T) {
	e := newE2E(t)
	q := &fakeQuestion{}
	docs := filepath.Join(e.proj, "Documents")
	t.Cleanup(func() { q.say(e.proj, true); q.say(docs, true) })
	e.deps.lookPaths = func(folders []string, _ string) []string {
		return append(append([]string{}, folders...), docs)
	}
	e.deps.denied = q.denied
	e.deps.askingAfter = 0
	_, _ = startServe(t, e.h, e.deps, e.net)
	e.get(e.phone, "/__gate/v1/hello")
	if code, _, errs := e.cli("devices", "allow", "nPHONE"); code != 0 {
		t.Fatal(errs)
	}
	type rootsBody struct {
		Roots   []struct{ Path string }
		Pending bool
	}
	roots := func() (rootsBody, time.Duration) {
		start := time.Now()
		code, body := e.get(e.phone, "/__ide/v1/roots")
		var r rootsBody
		if code != 200 || json.Unmarshal([]byte(body), &r) != nil {
			t.Fatalf("roots: %d %q", code, body)
		}
		return r, time.Since(start)
	}
	q.say(e.proj, true)
	r, took := roots()
	if len(r.Roots) != 1 || r.Roots[0].Path != e.proj || !r.Pending || took > time.Second {
		t.Errorf("while asking: %+v after %v", r, took)
	}
	q.say(docs, true)
	waitFor(t, "pending gone", 5*time.Second, func() bool { r, _ := roots(); return !r.Pending })
	if r, _ := roots(); len(r.Roots) != 1 {
		t.Errorf("after the answer: %+v", r)
	}
}
