package main

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/handline-sh/handline/internal/gate"
	"github.com/handline-sh/handline/internal/state"
)

// The test binary doubles as handline itself (for `handline term`, which serve
// starts as a process of its own) and as a fake code-server.
func TestMain(m *testing.M) {
	switch os.Getenv("HANDLINE_TEST_HELPER") {
	case "main":
		if v := os.Getenv("HANDLINE_TEST_VERSION"); v != "" {
			Version = v
		}
		os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
	case "fake-code-server":
		fakeCodeServer(os.Args[1:])
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// fakeCodeServer answers on --socket like code-server: /healthz, an echo
// for upgrades, and a line naming everything else. FAKE_CS_RECORD gets
// its arguments and environment; FAKE_CS_OPEN_SOCKET=1 leaves its socket
// open to everyone, which handline must refuse.
func fakeCodeServer(args []string) {
	flag := func(name string) string {
		for i, a := range args {
			if a == name && i+1 < len(args) {
				return args[i+1]
			}
		}
		return ""
	}
	if rec := os.Getenv("FAKE_CS_RECORD"); rec != "" {
		os.WriteFile(rec, []byte(strings.Join(args, "\n")+"\n--env--\n"+strings.Join(os.Environ(), "\n")+"\n"), 0o600)
	}
	sock := flag("--socket")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	mode := os.FileMode(0o600)
	if os.Getenv("FAKE_CS_OPEN_SOCKET") == "1" {
		mode = 0o666
	}
	os.Chmod(sock, mode)
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	go func() { <-stop; ln.Close(); os.Exit(0) }()
	http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/healthz":
			fmt.Fprint(w, `{"status":"alive"}`)
		case r.Header.Get("Upgrade") == "websocket":
			echoUpgrade(w, r)
		default:
			fmt.Fprintf(w, "code-server %s %s host=%s client=%q", r.Method, r.URL.RequestURI(), r.Host, r.Header.Get("X-IDE-Client"))
		}
	}))
}

// echoUpgrade switches protocols and echoes every line back, upper-cased.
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

// fakeCodeServerScript is an executable that runs the fake code-server.
func fakeCodeServerScript(t *testing.T, dir string, env ...string) string {
	t.Helper()
	p := filepath.Join(dir, "code-server")
	script := "#!/bin/sh\n"
	for _, e := range env {
		script += "export " + e + "\n"
	}
	script += "HANDLINE_TEST_HELPER=fake-code-server exec " + shellQuote(os.Args[0]) + " \"$@\"\n"
	if err := os.WriteFile(p, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// shortTemp is a folder whose paths are short enough for unix sockets.
func shortTemp(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "tn")
	if err != nil {
		t.Fatal(err)
	}
	d, _ = filepath.EvalSymlinks(d)
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

// fakeTailnet answers from tables the tests change.
type fakeTailnet struct {
	mu    sync.Mutex
	self  gate.Self
	err   error
	peers map[netip.Addr]gate.Peer
}

func (f *fakeTailnet) Self(context.Context) (gate.Self, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.self, f.err
}

func (f *fakeTailnet) WhoIs(_ context.Context, ip netip.Addr) (gate.Peer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.peers[ip]
	if !ok {
		return gate.Peer{}, gate.ErrPeerNotFound
	}
	return p, nil
}

func (f *fakeTailnet) set(fn func(*fakeTailnet)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

var (
	selfIP     = netip.MustParseAddr("100.64.0.1")
	phoneIP    = netip.MustParseAddr("100.64.0.2")
	strangerIP = netip.MustParseAddr("100.64.0.3")
	label      = "nselfcntrl.localhost"
)

func newFakeTailnet() *fakeTailnet {
	return &fakeTailnet{
		self: gate.Self{UserID: 7, NodeID: "nSELFcntrl", IPs: []netip.Addr{selfIP}, Name: "mac"},
		peers: map[netip.Addr]gate.Peer{
			selfIP:     {UserID: 7, NodeID: "nSELFcntrl", Name: "mac"},
			phoneIP:    {UserID: 7, NodeID: "nPHONE", Name: "Alex's iPhone"},
			strangerIP: {UserID: 8, NodeID: "nSTRANGER", Name: "stranger"},
		},
	}
}

// fakeNet stands in for the tailnet interface: serve's listener is on
// loopback, and each connection says which tailnet address it comes from
// through the port it was dialled from.
type fakeNet struct {
	mu     sync.Mutex
	asked  []netip.AddrPort // what serve asked to listen on
	addr   string           // where the last listener really is
	ready  chan struct{}
	source sync.Map // local port of a client -> netip.Addr
}

func newFakeNet() *fakeNet { return &fakeNet{ready: make(chan struct{}, 16)} }

func (n *fakeNet) listen(ap netip.AddrPort) (net.Listener, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	n.mu.Lock()
	n.asked = append(n.asked, ap)
	n.addr = ln.Addr().String()
	n.mu.Unlock()
	n.ready <- struct{}{}
	return &mappedListener{Listener: ln, n: n}, nil
}

func (n *fakeNet) where() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.addr
}

type mappedListener struct {
	net.Listener
	n *fakeNet
}

func (l *mappedListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &mappedConn{Conn: c, n: l.n}, nil
}

type mappedConn struct {
	net.Conn
	n    *fakeNet
	once sync.Once
	addr net.Addr
}

// RemoteAddr waits for the dialler to say where it comes from.
func (c *mappedConn) RemoteAddr() net.Addr {
	c.once.Do(func() {
		port := c.Conn.RemoteAddr().(*net.TCPAddr).Port
		for range 200 {
			if v, ok := c.n.source.Load(port); ok {
				c.addr = net.TCPAddrFromAddrPort(netip.AddrPortFrom(v.(netip.Addr), uint16(port)))
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		c.addr = c.Conn.RemoteAddr()
	})
	return c.addr
}

// dial connects to serve as if from src.
func (n *fakeNet) dial(ctx context.Context, src netip.Addr) (net.Conn, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", n.where())
	if err != nil {
		return nil, err
	}
	n.source.Store(c.LocalAddr().(*net.TCPAddr).Port, src)
	return c, nil
}

// client is a device: an HTTP client whose connections come from src,
// and which sends what the app's forwarder sends.
func (n *fakeNet) client(src netip.Addr) *http.Client {
	return &http.Client{
		Transport: &appTransport{base: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return n.dial(ctx, src) },
		}},
		Timeout: 30 * time.Second,
	}
}

type appTransport struct{ base http.RoundTripper }

func (a *appTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-IDE-Client", "1")
	return a.base.RoundTrip(r)
}

// rawUpgrade opens an upgraded connection to path from src, as the IDE's
// WebSockets do, and returns it with its reader.
func (n *fakeNet) rawUpgrade(t *testing.T, src netip.Addr, path string) (net.Conn, *bufio.Reader, int) {
	t.Helper()
	c, err := n.dial(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	req, _ := http.NewRequest("GET", "http://"+label+path, nil)
	req.Header.Set("X-IDE-Client", "1")
	req.Header.Set("Origin", "http://"+label)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	req.Header.Set("Sec-WebSocket-Version", "13")
	if err := req.Write(c); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	c.SetReadDeadline(time.Now().Add(30 * time.Second))
	res, err := http.ReadResponse(br, req)
	if err != nil {
		t.Fatal(err)
	}
	c.SetReadDeadline(time.Time{})
	return c, br, res.StatusCode
}

// startServe runs serve in this process until the returned stop is
// called, and waits until it listens.
func startServe(t *testing.T, h *state.Home, deps serveDeps, n *fakeNet) (srv *server, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan *server, 1)
	deps.ready = func(s *server) { got <- s }
	done := make(chan error, 1)
	go func() { done <- runServe(ctx, h, deps) }()
	select {
	case srv = <-got:
	case err := <-done:
		t.Fatalf("serve: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("serve did not start")
	}
	select {
	case <-n.ready:
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not listen")
	}
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("serve: %v", err)
			}
		case <-time.After(20 * time.Second):
			t.Error("serve did not stop")
		}
	}
	t.Cleanup(stop)
	return srv, stop
}

// termCommand starts this test binary as `handline term`, with shells that
// are /bin/sh in a home of their own.
func termCommand(home string) func() *exec.Cmd {
	return func() *exec.Cmd {
		cmd := exec.Command(os.Args[0], "term")
		cmd.Env = append(os.Environ(), "HANDLINE_TEST_HELPER=main", "SHELL=/bin/sh", "HOME="+home, "ENV=", "HISTFILE=/dev/null")
		return cmd
	}
}

// stopTerm ends the `handline term` that serve started for this test: the
// pid comes from the term service itself, over this test's own socket.
func stopTerm(t *testing.T, h *state.Home) {
	s := &server{termSock: h.Path(state.TermSocket)}
	_, pid, ok := s.termHealth()
	if !ok {
		return
	}
	syscall.Kill(pid, syscall.SIGTERM)
	for range 100 {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("handline term (pid %d) did not stop", pid)
}

func waitFor(t *testing.T, what string, d time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
