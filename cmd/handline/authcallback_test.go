package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/handline-sh/handline/internal/gate"
	"github.com/handline-sh/handline/internal/state"
)

func authRequestBody(host string, port int, uri string) string {
	b, _ := json.Marshal(authCallbackRequest{host, port, uri})
	return string(b)
}

func authRequest(method, path, body string, hdr ...string) *http.Request {
	req := httptest.NewRequest(method, "http://"+label+path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	return req
}

func callAuth(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func checkAuthHeaders(t *testing.T, rr *httptest.ResponseRecorder) {
	t.Helper()
	h := rr.Header()
	if h.Get("Cache-Control") != "no-store" || h.Get("X-Content-Type-Options") != "nosniff" ||
		h.Get("Content-Security-Policy") != "sandbox; default-src 'none'" {
		t.Errorf("safety headers missing: %v", h)
	}
	if ct := h.Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("Content-Type %q", ct)
	}
}

func decodeAuthResponse(t *testing.T, rr *httptest.ResponseRecorder) authCallbackResponse {
	t.Helper()
	checkAuthHeaders(t, rr)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	var out authCallbackResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("response %q: %v", rr.Body.String(), err)
	}
	return out
}

func expectAuthError(t *testing.T, rr *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	checkAuthHeaders(t, rr)
	if rr.Code != status {
		t.Fatalf("status %d, want %d: %s", rr.Code, status, rr.Body.String())
	}
	var e struct{ Error, Message string }
	if err := json.Unmarshal(rr.Body.Bytes(), &e); err != nil || e.Error != code || e.Message == "" {
		t.Fatalf("body %q: %v", rr.Body.String(), err)
	}
}

func decodeAuthBody(t *testing.T, out authCallbackResponse) string {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(out.Body)
	if err != nil {
		t.Fatalf("body base64: %v", err)
	}
	return string(b)
}

func startAuthLoopback(t *testing.T, handler http.Handler) int {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	addr := srv.Listener.Addr().(*net.TCPAddr)
	if !addr.IP.Equal(net.ParseIP("127.0.0.1")) {
		t.Fatalf("test listener is on %v, not 127.0.0.1", addr.IP)
	}
	return addr.Port
}

func newAuthTestServer(servePort int, logs *syncBuffer) *server {
	return &server{cfg: state.Config{Port: servePort}, logger: log.New(logs, "", 0)}
}

func TestAuthCallbackForwardsLoopback(t *testing.T) {
	var (
		mu      sync.Mutex
		got     *http.Request
		gotBody []byte
		calls   int
	)
	port := startAuthLoopback(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got, gotBody, calls = r.Clone(context.Background()), b, calls+1
		mu.Unlock()
		w.Header().Set("Content-Type", "text/html; charset=UTF-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<p>ok</p>"))
	}))
	logs := newSyncBuffer()
	h := newAuthTestServer(9000, logs).authCallbackHandler()
	const uri = "/callback?code=a%20b&state=x%2Fy&empty=&flag"
	req := authRequest("POST", authCallbackPath, authRequestBody(" 127.0.0.1 ", port, uri),
		"Content-Type", "application/json; charset=utf-8",
		"Cookie", "secret=1", "Authorization", "Bearer x", "X-IDE-Client", "1",
		"X-Custom", "v", "User-Agent", "evil")
	rr := callAuth(h, req)
	out := decodeAuthResponse(t, rr)
	if out.Status != 200 || out.ContentType != "text/html; charset=UTF-8" || out.Location != "" || decodeAuthBody(t, out) != "<p>ok</p>" {
		t.Fatalf("answer %+v", out)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 || got == nil {
		t.Fatalf("upstream called %d times", calls)
	}
	if got.Method != http.MethodGet {
		t.Errorf("method %q", got.Method)
	}
	if got.RequestURI != uri {
		t.Errorf("request URI %q, want %q", got.RequestURI, uri)
	}
	wantHost := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	if got.Host != wantHost {
		t.Errorf("Host %q, want %q", got.Host, wantHost)
	}
	if got.Header.Get("Accept") != "text/html,application/xhtml+xml,text/plain;q=0.9,*/*;q=0.8" {
		t.Errorf("Accept %q", got.Header.Get("Accept"))
	}
	if !got.Close {
		t.Error("Connection: close not sent")
	}
	for _, k := range []string{"Cookie", "Authorization", "X-Ide-Client", "X-Custom", "User-Agent", "Content-Type"} {
		if v := got.Header.Get(k); v != "" {
			t.Errorf("forwarded %s: %q", k, v)
		}
	}
	if len(gotBody) != 0 {
		t.Errorf("forwarded body %q", gotBody)
	}
	if !strings.Contains(logs.String(), "auth-callback: POST /__ide/auth/v1/callback 200 ") {
		t.Errorf("log %q", logs.String())
	}
	for _, secret := range []string{":" + strconv.Itoa(port), uri, "code=", "state=", "a%20b", "secret=1", "Bearer"} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("log leaked %q: %q", secret, logs.String())
		}
	}
}

func TestAuthCallbackLocalhostAndEncoding(t *testing.T) {
	var (
		mu       sync.Mutex
		uris     []string
		hosts    []string
		seenPath string
	)
	port := startAuthLoopback(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		uris = append(uris, r.RequestURI)
		hosts = append(hosts, r.Host)
		seenPath = r.URL.Path
		mu.Unlock()
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok"))
	}))
	h := newAuthTestServer(9000, newSyncBuffer()).authCallbackHandler()
	const uri = "/auth%2Fcallback?q=a%2Bb&x=1&y=%2F"
	rr := callAuth(h, authRequest("POST", authCallbackPath, authRequestBody(" LocalHost ", port, uri)))
	out := decodeAuthResponse(t, rr)
	if decodeAuthBody(t, out) != "ok" {
		t.Fatalf("answer %+v", out)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(uris) != 1 || uris[0] != uri {
		t.Errorf("request URI %q, want %q", uris, uri)
	}
	if len(hosts) != 1 || hosts[0] != "localhost:"+strconv.Itoa(port) {
		t.Errorf("Host %q", hosts)
	}
	if seenPath != "/auth/callback" {
		t.Errorf("upstream path %q", seenPath)
	}
}

func TestAuthCallbackIPv6(t *testing.T) {
	ln, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("v6"))
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	h := newAuthTestServer(9000, newSyncBuffer()).authCallbackHandler()
	for _, host := range []string{"::1"} {
		out := decodeAuthResponse(t, callAuth(h, authRequest("POST", authCallbackPath, authRequestBody(host, port, "/cb"))))
		if decodeAuthBody(t, out) != "v6" {
			t.Fatalf("%s: answer %+v", host, out)
		}
	}
	// localhost falls back from 127.0.0.1 to [::1]. If something happens to
	// listen on the IPv4 port, there is no fallback to test.
	probe, err := net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		t.Skip("IPv4 port is taken; cannot test localhost fallback")
	}
	probe.Close()
	out := decodeAuthResponse(t, callAuth(h, authRequest("POST", authCallbackPath, authRequestBody("localhost", port, "/cb"))))
	if decodeAuthBody(t, out) != "v6" {
		t.Fatalf("localhost fallback: answer %+v", out)
	}
}

func TestAuthCallbackNoRetryAfterConnect(t *testing.T) {
	ln4, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln4.Close()
	port := ln4.Addr().(*net.TCPAddr).Port
	ln6, err := net.Listen("tcp6", "[::1]:"+strconv.Itoa(port))
	if err != nil {
		t.Skipf("cannot bind both loopbacks on one port: %v", err)
	}
	defer ln6.Close()
	var v4Requests atomic.Int32
	go func() {
		for {
			conn, err := ln4.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				req, err := http.ReadRequest(bufio.NewReader(c))
				if err != nil {
					return
				}
				v4Requests.Add(1)
				_ = req.Body.Close()
				// Close after reading the request, without answering: the
				// callback may have been acted on already, so it must not
				// be sent again to IPv6.
			}(conn)
		}
	}()
	var v6Accepts atomic.Int32
	go func() {
		for {
			conn, err := ln6.Accept()
			if err != nil {
				return
			}
			v6Accepts.Add(1)
			conn.Close()
		}
	}()
	h := newAuthTestServer(9000, newSyncBuffer()).authCallbackHandler()
	rr := callAuth(h, authRequest("POST", authCallbackPath, authRequestBody("localhost", port, "/cb?code=1")))
	expectAuthError(t, rr, http.StatusBadGateway, "bad_gateway")
	if n := v4Requests.Load(); n != 1 {
		t.Errorf("IPv4 received %d requests, want 1", n)
	}
	// Let an erroneous IPv6 accept run before checking that none happened.
	time.Sleep(100 * time.Millisecond)
	if n := v6Accepts.Load(); n != 0 {
		t.Errorf("IPv6 saw %d connections after IPv4 connected, want 0", n)
	}
}

func TestAuthCallbackKeepsEmptyQuery(t *testing.T) {
	var (
		mu   sync.Mutex
		uris []string
	)
	port := startAuthLoopback(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		uris = append(uris, r.RequestURI)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok"))
	}))
	h := newAuthTestServer(9000, newSyncBuffer()).authCallbackHandler()
	out := decodeAuthResponse(t, callAuth(h, authRequest("POST", authCallbackPath, authRequestBody("127.0.0.1", port, "/callback?"))))
	if decodeAuthBody(t, out) != "ok" {
		t.Fatalf("answer %+v", out)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(uris) != 1 || uris[0] != "/callback?" {
		t.Fatalf("request URI %q, want %q", uris, "/callback?")
	}
}

func TestAuthCallbackRejects101Promptly(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	hold := make(chan struct{})
	defer close(hold)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		req, err := http.ReadRequest(bufio.NewReader(conn))
		if err != nil {
			return
		}
		_ = req.Body.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		<-hold
	}()

	h := newAuthTestServer(9000, newSyncBuffer()).authCallbackHandler()
	start := time.Now()
	rr := callAuth(h, authRequest("POST", authCallbackPath, authRequestBody("127.0.0.1", port, "/cb")))
	elapsed := time.Since(start)
	expectAuthError(t, rr, http.StatusBadGateway, "bad_gateway")
	if elapsed > 2*time.Second {
		t.Fatalf("101 rejection took %v, want prompt failure", elapsed)
	}
}

func TestAuthCallbackLocalhostPrefersIPv4(t *testing.T) {
	ln4, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln4.Addr().(*net.TCPAddr).Port
	ln6, err := net.Listen("tcp6", "[::1]:"+strconv.Itoa(port))
	if err != nil {
		ln4.Close()
		t.Skipf("cannot bind both loopbacks on one port: %v", err)
	}
	var v6Calls atomic.Int32
	s4 := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("v4"))
	})}
	s6 := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v6Calls.Add(1)
		_, _ = w.Write([]byte("v6"))
	})}
	go s4.Serve(ln4)
	go s6.Serve(ln6)
	t.Cleanup(func() { s4.Close(); s6.Close() })
	h := newAuthTestServer(9000, newSyncBuffer()).authCallbackHandler()
	out := decodeAuthResponse(t, callAuth(h, authRequest("POST", authCallbackPath, authRequestBody("localhost", port, "/cb"))))
	if got := decodeAuthBody(t, out); got != "v4" {
		t.Fatalf("localhost gave %q, want v4", got)
	}
	if n := v6Calls.Load(); n != 0 {
		t.Errorf("IPv6 called %d times", n)
	}
}

func TestAuthCallbackSanitizesResponse(t *testing.T) {
	var (
		mu    sync.Mutex
		paths []string
		port  int
	)
	big := bytes.Repeat([]byte("A"), 300*1024)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/html":
			w.Header().Set("Content-Type", "text/html; charset=iso-8859-1")
			_, _ = w.Write([]byte("<b>hi</b>"))
		case "/plain":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("plain"))
		case "/js":
			w.Header().Set("Content-Type", "application/javascript")
			_, _ = w.Write([]byte("alert(1)"))
		case "/redirect-https":
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Location", "https://accounts.example/next?x=1")
			w.WriteHeader(http.StatusFound)
			_, _ = w.Write([]byte("moved"))
		case "/redirect-http":
			w.Header().Set("Location", "http://127.0.0.1:"+strconv.Itoa(port)+"/followed")
			w.WriteHeader(http.StatusFound)
		case "/redirect-js":
			w.Header().Set("Location", "javascript:alert(1)")
			w.WriteHeader(http.StatusFound)
		case "/big":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			for i := 0; i < 10; i++ {
				if _, err := w.Write(big[:32<<10]); err != nil {
					return
				}
			}
		case "/empty":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	port = startAuthLoopback(t, handler)
	h := newAuthTestServer(9000, newSyncBuffer()).authCallbackHandler()
	post := func(path string) authCallbackResponse {
		t.Helper()
		return decodeAuthResponse(t, callAuth(h, authRequest("POST", authCallbackPath, authRequestBody("127.0.0.1", port, path))))
	}
	out := post("/html")
	if out.Status != 200 || out.ContentType != "text/html; charset=iso-8859-1" || decodeAuthBody(t, out) != "<b>hi</b>" {
		t.Errorf("/html: %+v", out)
	}
	out = post("/plain")
	if out.Status != 200 || out.ContentType != "text/plain; charset=utf-8" || decodeAuthBody(t, out) != "plain" {
		t.Errorf("/plain: %+v", out)
	}
	out = post("/js")
	if out.Status != 200 || out.ContentType != "text/plain; charset=utf-8" || decodeAuthBody(t, out) != "alert(1)" {
		t.Errorf("/js: %+v", out)
	}
	out = post("/redirect-https")
	if out.Status != 302 || out.Location != "https://accounts.example/next?x=1" || out.ContentType != "text/plain; charset=utf-8" || decodeAuthBody(t, out) != "moved" {
		t.Errorf("/redirect-https: %+v", out)
	}
	out = post("/redirect-http")
	if out.Status != 302 || out.Location != "" {
		t.Errorf("/redirect-http: %+v", out)
	}
	out = post("/redirect-js")
	if out.Status != 302 || out.Location != "" {
		t.Errorf("/redirect-js: %+v", out)
	}
	out = post("/big")
	if b := decodeAuthBody(t, out); len(b) != 256*1024 || strings.Trim(b, "A") != "" {
		t.Errorf("/big: %d bytes, want 256 KiB of A", len(b))
	}
	out = post("/empty")
	if out.Status != 204 || out.ContentType != "text/plain; charset=utf-8" || out.Location != "" || out.Body != "" {
		t.Errorf("/empty: %+v", out)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, p := range paths {
		if p == "/followed" {
			t.Error("redirect was followed")
		}
	}
}

func TestSanitizeAuthContentType(t *testing.T) {
	for in, want := range map[string]string{
		"":                                    "text/plain; charset=utf-8",
		"text/html":                           "text/html; charset=utf-8",
		"text/html; charset=utf-8":            "text/html; charset=utf-8",
		"TEXT/PLAIN; charset=ISO-8859-1":      "text/plain; charset=ISO-8859-1",
		"text/plain; charset=utf_8-1":         "text/plain; charset=utf_8-1",
		"text/plain; charset=\"bad charset\"": "text/plain; charset=utf-8",
		"text/plain; charset=" + strings.Repeat("a", 33): "text/plain; charset=utf-8",
		"text/html; foo=bar":                             "text/html; charset=utf-8",
		"application/javascript":                         "text/plain; charset=utf-8",
		"image/svg+xml":                                  "text/plain; charset=utf-8",
		"text/html; charset":                             "text/plain; charset=utf-8",
	} {
		if got := sanitizeAuthContentType(in); got != want {
			t.Errorf("sanitizeAuthContentType(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSanitizeAuthLocation(t *testing.T) {
	for _, tc := range []struct {
		status int
		in     string
		want   string
	}{
		{200, "https://example.com/x", ""},
		{302, "https://example.com/x", "https://example.com/x"},
		{301, "HTTPS://example.com/x?a=1", "HTTPS://example.com/x?a=1"},
		{303, "http://example.com/x", ""},
		{307, "javascript:alert(1)", ""},
		{302, "//example.com/x", ""},
		{302, "/relative", ""},
		{302, "https:///no-host", ""},
		{302, "https://example.com/a\x00b", ""},
		{302, "https://example.com/a\nb", ""},
		{302, "https://example.com/a\x7fb", ""},
		{302, "not a url", ""},
		{400, "https://example.com/x", ""},
		{302, "", ""},
	} {
		if got := sanitizeAuthLocation(tc.status, tc.in); got != tc.want {
			t.Errorf("sanitizeAuthLocation(%d, %q) = %q, want %q", tc.status, tc.in, got, tc.want)
		}
	}
}

func TestAuthCallbackRefusals(t *testing.T) {
	var upstreamCalls atomic.Int32
	port := startAuthLoopback(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
	}))
	logs := newSyncBuffer()
	h := newAuthTestServer(9000, logs).authCallbackHandler()
	valid := authRequestBody("127.0.0.1", port, "/cb?secret=1")
	// Origin and Sec-Fetch-Site: any value, even empty, is refused.
	for _, hdr := range []string{"Origin", "Sec-Fetch-Site"} {
		for _, value := range []string{"https://evil.example", "same-origin", "cross-site", "none", ""} {
			rr := callAuth(h, authRequest("POST", authCallbackPath, valid, hdr, value))
			expectAuthError(t, rr, http.StatusForbidden, "forbidden")
		}
	}
	// Only POST.
	for _, method := range []string{"GET", "HEAD", "PUT", "DELETE", "PATCH", "OPTIONS"} {
		rr := callAuth(h, authRequest(method, authCallbackPath, ""))
		expectAuthError(t, rr, http.StatusMethodNotAllowed, "bad_request")
		if rr.Header().Get("Allow") != "POST" {
			t.Errorf("%s: Allow %q", method, rr.Header().Get("Allow"))
		}
	}
	// Content-Type must be application/json.
	for _, ct := range []string{"", "text/plain", "application/x-www-form-urlencoded", "application/jsonx", "application/json; charset"} {
		req := authRequest("POST", authCallbackPath, valid)
		if ct == "" {
			req.Header.Del("Content-Type")
		} else {
			req.Header.Set("Content-Type", ct)
		}
		expectAuthError(t, callAuth(h, req), http.StatusBadRequest, "bad_request")
	}
	// Strict JSON body.
	for _, body := range []string{
		"", "not json", "[]", "null",
		`{"host":"127.0.0.1","port":` + strconv.Itoa(port) + `,"requestURI":"/cb","extra":1}`,
		valid + " {}",
		valid + ` trailing`,
	} {
		rr := callAuth(h, authRequest("POST", authCallbackPath, body))
		if rr.Code == http.StatusMethodNotAllowed {
			t.Fatalf("unexpected method status for %q", body)
		}
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("body %q: status %d %s", body, rr.Code, rr.Body.String())
		}
		checkAuthHeaders(t, rr)
	}
	// Oversized body: 400 or 413, never accepted.
	big := authRequest("POST", authCallbackPath, valid+strings.Repeat(" ", 20<<10))
	rr := callAuth(h, big)
	if rr.Code != http.StatusBadRequest && rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized: status %d %s", rr.Code, rr.Body.String())
	}
	checkAuthHeaders(t, rr)
	// Only the three literal loopback hosts.
	for _, host := range []string{
		"", "example.com", "127.0.0.2", "169.254.169.254", "0.0.0.0", "::", "[::1]",
		"localhost.", "localhost:8790", "127.0.0.1.evil.com", "127.0.0.1 x", "10.0.0.1",
	} {
		expectAuthError(t, callAuth(h, authRequest("POST", authCallbackPath, authRequestBody(host, port, "/cb"))), http.StatusBadRequest, "bad_request")
	}
	// Port range, default serve port and configured serve port.
	for _, p := range []int{-1, 0, 1, 80, 1023, 65536, 70000, 8790, 9000} {
		expectAuthError(t, callAuth(h, authRequest("POST", authCallbackPath, authRequestBody("127.0.0.1", p, "/cb"))), http.StatusBadRequest, "bad_request")
	}
	// Request URI: origin-form path only, printable ASCII without spaces
	// or fragments, bounded.
	for _, uri := range []string{
		"", "callback", "http://example.com/callback", "//evil.example/cb",
		"/cb\r\nX: 1", "/cb\n", "/cb\x00", "/cb\x1f", "/cb\x7f",
		"/cb foo", "/cb\xc3\xa9", "/cb\x80", "/cb#frag",
		"/" + strings.Repeat("a", 8192), "/%zz", "*",
	} {
		expectAuthError(t, callAuth(h, authRequest("POST", authCallbackPath, authRequestBody("127.0.0.1", port, uri))), http.StatusBadRequest, "bad_request")
	}
	if n := upstreamCalls.Load(); n != 0 {
		t.Errorf("upstream was called %d times by refused requests", n)
	}
	if logs.String() == "" {
		t.Error("refusals were not logged")
	}
	for _, secret := range []string{"evil.example", ":" + strconv.Itoa(port), "/cb?secret=1", "169.254"} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("log leaked %q: %q", secret, logs.String())
		}
	}
}

func TestAuthCallbackPathsAndHeaders(t *testing.T) {
	h := newAuthTestServer(9000, newSyncBuffer()).authCallbackHandler()
	for _, path := range []string{
		gate.AuthPrefix, gate.AuthPrefix + "/other", authCallbackPath + "/more", "/__ide/v1/callback", "/__ide/auth/v2/callback",
	} {
		rr := callAuth(h, authRequest("POST", path, authRequestBody("127.0.0.1", 9001, "/cb")))
		expectAuthError(t, rr, http.StatusNotFound, "not_found")
	}
}

func TestAuthCallbackBadGateway(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	logs := newSyncBuffer()
	h := newAuthTestServer(9000, logs).authCallbackHandler()
	rr := callAuth(h, authRequest("POST", authCallbackPath, authRequestBody("localhost", port, "/cb?code=SECRETCODE&state=SECRETSTATE")))
	expectAuthError(t, rr, http.StatusBadGateway, "bad_gateway")
	var e struct{ Error, Message string }
	_ = json.Unmarshal(rr.Body.Bytes(), &e)
	if e.Message != "Could not reach localhost callback on this computer." {
		t.Errorf("message %q", e.Message)
	}
	for _, leak := range []string{strconv.Itoa(port), "dial", "refused", "SECRETCODE", "SECRETSTATE", "/cb?"} {
		if strings.Contains(rr.Body.String(), leak) {
			t.Errorf("response leaked %q: %s", leak, rr.Body.String())
		}
	}
	for _, leak := range []string{":" + strconv.Itoa(port), "dial", "refused", "SECRETCODE", "SECRETSTATE", "/cb?"} {
		if strings.Contains(logs.String(), leak) {
			t.Errorf("log leaked %q: %q", leak, logs.String())
		}
	}
	if !strings.Contains(logs.String(), "auth-callback: POST /__ide/auth/v1/callback 502 ") {
		t.Errorf("log %q", logs.String())
	}
}

func TestAuthCallbackLogPrivacy(t *testing.T) {
	port := startAuthLoopback(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Location", "https://accounts.example/secret-location?token=SECRETLOC")
		w.WriteHeader(http.StatusFound)
		_, _ = w.Write([]byte("SECRETBODY"))
	}))
	logs := newSyncBuffer()
	h := newAuthTestServer(9000, logs).authCallbackHandler()
	const uri = "/oauth/callback?code=SECRETCODE&state=SECRETSTATE"
	out := decodeAuthResponse(t, callAuth(h, authRequest("POST", authCallbackPath, authRequestBody("127.0.0.1", port, uri))))
	if out.Location != "https://accounts.example/secret-location?token=SECRETLOC" || decodeAuthBody(t, out) != "SECRETBODY" {
		t.Fatalf("answer %+v", out)
	}
	// The app still gets Location and Body; the log gets none of it.
	got := logs.String()
	for _, secret := range []string{
		":" + strconv.Itoa(port), uri, "SECRETCODE", "SECRETSTATE", "secret-location", "SECRETLOC", "SECRETBODY",
		"accounts.example", "oauth/callback", "token=",
	} {
		if strings.Contains(got, secret) {
			t.Errorf("log leaked %q: %q", secret, got)
		}
	}
	if !strings.HasPrefix(got, "auth-callback: POST /__ide/auth/v1/callback 200 ") {
		t.Errorf("log %q", got)
	}
}

type gateTestApprovals struct {
	mu       sync.Mutex
	approved map[string]bool
}

func (a *gateTestApprovals) Approved(nodeID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.approved[nodeID]
}

func (a *gateTestApprovals) Waiting(nodeID, name string) string { return "phone" }

func TestAuthCallbackThroughGate(t *testing.T) {
	var upstreamCalls atomic.Int32
	port := startAuthLoopback(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("gate-ok"))
	}))
	logs := newSyncBuffer()
	srv := newAuthTestServer(9000, logs)
	callback := srv.authCallbackHandler()
	var authCalls atomic.Int32
	tn := newFakeTailnet()
	ap := &gateTestApprovals{approved: map[string]bool{}}
	badRoute := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("gate sent %s to the wrong handler", r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	})
	g := &gate.Gate{
		Tailnet:       tn,
		Approvals:     ap,
		Auth:          http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { authCalls.Add(1); callback.ServeHTTP(w, r) }),
		Files:         badRoute,
		Term:          badRoute,
		IDE:           badRoute,
		NeedsApproval: "Allow this device on the computer.",
		Logger:        log.New(io.Discard, "", 0),
	}
	body := authRequestBody("127.0.0.1", port, "/cb")
	req := func(src netip.Addr, edit func(*http.Request)) *http.Request {
		r := httptest.NewRequest("POST", gate.AuthPrefix+"/callback", strings.NewReader(body))
		r.Host = label
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-IDE-Client", "1")
		r.RemoteAddr = netip.AddrPortFrom(src, 50000).String()
		if edit != nil {
			edit(r)
		}
		return r
	}
	// Missing client header: bare 403 before the auth handler.
	rr := callAuth(g, req(phoneIP, func(r *http.Request) { r.Header.Del("X-IDE-Client") }))
	if rr.Code != 403 || rr.Body.String() != "forbidden\n" {
		t.Errorf("bad header: %d %q", rr.Code, rr.Body.String())
	}
	// Cross-origin and wrong host are refused by the gate.
	rr = callAuth(g, req(phoneIP, func(r *http.Request) { r.Header.Set("Origin", "http://attacker.example") }))
	if rr.Code != 403 || rr.Body.String() != "forbidden\n" {
		t.Errorf("cross origin: %d %q", rr.Code, rr.Body.String())
	}
	rr = callAuth(g, req(phoneIP, func(r *http.Request) { r.Host = "attacker.example" }))
	if rr.Code != 403 {
		t.Errorf("wrong host: %d %q", rr.Code, rr.Body.String())
	}
	// A same-user node that is not approved gets needs_approval.
	rr = callAuth(g, req(phoneIP, nil))
	if rr.Code != 403 || !strings.Contains(rr.Body.String(), `"needs_approval"`) {
		t.Errorf("unapproved: %d %q", rr.Code, rr.Body.String())
	}
	if authCalls.Load() != 0 || upstreamCalls.Load() != 0 {
		t.Fatalf("refusals reached auth=%d upstream=%d", authCalls.Load(), upstreamCalls.Load())
	}
	// Approve it and retry: the gate forwards the valid request.
	ap.mu.Lock()
	ap.approved["nPHONE"] = true
	ap.mu.Unlock()
	rr = callAuth(g, req(phoneIP, nil))
	out := decodeAuthResponse(t, rr)
	if out.Status != 200 || decodeAuthBody(t, out) != "gate-ok" {
		t.Fatalf("valid: %+v", out)
	}
	if authCalls.Load() != 1 || upstreamCalls.Load() != 1 {
		t.Errorf("auth=%d upstream=%d", authCalls.Load(), upstreamCalls.Load())
	}
	// A request the gate lets through with same-origin browser headers is
	// still refused by the callback handler itself.
	rr = callAuth(g, req(phoneIP, func(r *http.Request) {
		r.Header.Set("Origin", "http://"+label)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
	}))
	expectAuthError(t, rr, http.StatusForbidden, "forbidden")
	if authCalls.Load() != 2 || upstreamCalls.Load() != 1 {
		t.Errorf("browser headers: auth=%d upstream=%d", authCalls.Load(), upstreamCalls.Load())
	}
	if strings.Contains(logs.String(), "gate-ok") || strings.Contains(logs.String(), ":"+strconv.Itoa(port)) {
		t.Errorf("log leaked: %q", logs.String())
	}
}
