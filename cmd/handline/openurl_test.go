package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/handline-sh/handline/internal/state"
	"github.com/handline-sh/handline/term"
)

func TestWriteBrowserHelper(t *testing.T) {
	base := shortTemp(t)
	exe := filepath.Join(base, "hand'line")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	oldArgs0 := os.Args[0]
	os.Args[0] = exe
	defer func() { os.Args[0] = oldArgs0 }()

	escapedExe := "'" + strings.ReplaceAll(exe, "'", `'\''`) + "'"
	t.Run("without HANDLINE_HOME", func(t *testing.T) {
		t.Setenv("HANDLINE_HOME", "")
		h, err := state.Open(filepath.Join(base, "h-plain"))
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		p, err := writeBrowserHelper(h)
		if err != nil {
			t.Fatal(err)
		}
		if want := h.Path(state.OpenURLHelper); p != want {
			t.Fatalf("path %q, want %q", p, want)
		}
		fi, err := os.Lstat(p)
		if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o700 {
			t.Fatalf("mode %v regular %v err %v", fi.Mode(), fi.Mode().IsRegular(), err)
		}
		want := "#!/bin/sh\nexec " + escapedExe + " open-url \"$@\"\n"
		if b, err := os.ReadFile(p); err != nil || string(b) != want {
			t.Fatalf("script %q %v, want %q", b, err, want)
		}
	})

	t.Run("with HANDLINE_HOME and quotes", func(t *testing.T) {
		dir := filepath.Join(base, "home'quoted")
		h, err := state.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		t.Setenv("HANDLINE_HOME", dir)
		p, err := writeBrowserHelper(h)
		if err != nil {
			t.Fatal(err)
		}
		escapedDir := "'" + strings.ReplaceAll(dir, "'", `'\''`) + "'"
		want := "#!/bin/sh\nexport HANDLINE_HOME=" + escapedDir + "\nexec " + escapedExe + " open-url \"$@\"\n"
		if b, err := os.ReadFile(p); err != nil || string(b) != want {
			t.Fatalf("script %q %v, want %q", b, err, want)
		}
	})

	t.Run("path with whitespace or colon is not returned", func(t *testing.T) {
		for _, name := range []string{"with space", "with:colon"} {
			h, err := state.Open(filepath.Join(base, name))
			if err != nil {
				t.Fatal(err)
			}
			p, err := writeBrowserHelper(h)
			h.Close()
			if err != nil || p != "" {
				t.Errorf("%q: path %q err %v, want empty", name, p, err)
			}
			if fi, err := os.Lstat(filepath.Join(base, name, state.OpenURLHelper)); err != nil || fi.Mode().Perm() != 0o700 {
				t.Errorf("%q: helper %v %v", name, fi, err)
			}
		}
	})

	t.Run("replaces a symlink without following it", func(t *testing.T) {
		t.Setenv("HANDLINE_HOME", "")
		h, err := state.Open(filepath.Join(base, "h-link"))
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		outside := filepath.Join(base, "outside")
		if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, h.Path(state.OpenURLHelper)); err != nil {
			t.Fatal(err)
		}
		if _, err := writeBrowserHelper(h); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(outside); err != nil || string(b) != "keep" {
			t.Fatalf("followed symlink: %q %v", b, err)
		}
		if fi, err := os.Lstat(h.Path(state.OpenURLHelper)); err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o700 {
			t.Fatalf("helper %v %v", fi, err)
		}
	})
}

func startOpenURLTerm(t *testing.T) (*state.Home, string) {
	t.Helper()
	base := shortTemp(t)
	dir := filepath.Join(base, "h")
	t.Setenv("HANDLINE_HOME", dir)
	h, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	shellHome := filepath.Join(base, "user")
	if err := os.Mkdir(shellHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("HOME", shellHome)
	svc := term.New(term.Options{Auth: term.Trusted{}, Logger: log.New(io.Discard, "", 0)})
	ln, err := h.Listen(state.TermSocket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: svc}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		svc.Shutdown()
	})
	return h, h.Path(state.TermSocket)
}

func createTermSession(t *testing.T, sock, cwd string) string {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"cwd": cwd})
	req, _ := http.NewRequest(http.MethodPost, "http://term/__ide/term/v1/sessions", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	res, err := unixClient(sock, 5*time.Second).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("create session: %d %s", res.StatusCode, b)
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(b, &out); err != nil || out.ID == "" {
		t.Fatalf("create session: %q %v", b, err)
	}
	return out.ID
}

func dialTermUnixSocket(t *testing.T, sock, sessionID, clientID string) *websocket.Conn {
	t.Helper()
	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sock)
			},
		},
	}
	u := "ws://term/__ide/term/v1/sessions/" + sessionID + "/socket?client=" + clientID
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPClient: client, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow() })
	ws.SetReadLimit(1 << 20)
	_, data, err := ws.Read(ctx)
	if err != nil || !bytes.Contains(data, []byte(`"hello"`)) {
		t.Fatalf("hello: %q %v", data, err)
	}
	return ws
}

func readOpenURLRaw(t *testing.T, ws *websocket.Conn, timeout time.Duration) (string, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for {
		typ, data, err := ws.Read(ctx)
		if err != nil {
			t.Fatalf("read open-url: %v", err)
		}
		if typ != websocket.MessageText {
			continue
		}
		var msg struct {
			Type string `json:"type"`
			URL  string `json:"url"`
		}
		if json.Unmarshal(data, &msg) == nil && msg.Type == "open-url" {
			return msg.URL, data
		}
	}
}

func readOpenURLMessage(t *testing.T, ws *websocket.Conn, timeout time.Duration) string {
	t.Helper()
	got, _ := readOpenURLRaw(t, ws, timeout)
	return got
}

func TestOpenURLCLI(t *testing.T) {
	h, sock := startOpenURLTerm(t)
	session := createTermSession(t, sock, h.Dir)
	ws := dialTermUnixSocket(t, sock, session, "client-open-url-test")
	t.Setenv("HANDLINE_TERM_SESSION", session)

	const raw = "https://accounts.example/oauth?code=a%2Fb&state=1"
	code, out, errs := runCLI("open-url", raw)
	if code != 0 {
		t.Fatalf("open-url: %d out %q err %q", code, out, errs)
	}
	if got := readOpenURLMessage(t, ws, 5*time.Second); got != raw {
		t.Fatalf("open-url URL %q, want %q", got, raw)
	}
	// The -- separator is accepted.
	code, _, errs = runCLI("open-url", "--", "https://example.com/second")
	if code != 0 {
		t.Fatalf("open-url --: %d err %q", code, errs)
	}
	if got := readOpenURLMessage(t, ws, 5*time.Second); got != "https://example.com/second" {
		t.Fatalf("second URL %q", got)
	}

	// A session with no attached client gets delivered=false: exit 1.
	other := createTermSession(t, sock, h.Dir)
	t.Setenv("HANDLINE_TERM_SESSION", other)
	if code, out, errs := runCLI("open-url", "https://example.com/nobody"); code != 1 {
		t.Fatalf("no client: %d out %q err %q", code, out, errs)
	}

	// Bad arguments and URLs are refused locally.
	t.Setenv("HANDLINE_TERM_SESSION", session)
	for _, args := range [][]string{
		{"open-url"},
		{"open-url", "https://example.com/a", "https://example.com/b"},
		{"open-url", "ftp://example.com/x"},
		{"open-url", "javascript:alert(1)"},
		{"open-url", "https://example.com/a b"},
		{"open-url", "--", "not-a-url"},
	} {
		if code, _, _ := runCLI(args...); code == 0 {
			t.Errorf("%v succeeded", args)
		}
	}
	// A missing or invalid session id exits 1 quietly.
	for _, sess := range []string{"", "short", strings.Repeat("A", 32), strings.Repeat("g", 32)} {
		t.Setenv("HANDLINE_TERM_SESSION", sess)
		code, out, errs := runCLI("open-url", "https://example.com/no-session")
		if code != 1 || out != "" || errs != "" {
			t.Errorf("session %q: %d out %q err %q", sess, code, out, errs)
		}
	}
}

func TestOpenURLLongQuery(t *testing.T) {
	h, sock := startOpenURLTerm(t)
	session := createTermSession(t, sock, h.Dir)
	ws := dialTermUnixSocket(t, sock, session, "client-open-url-long-test")
	t.Setenv("HANDLINE_TERM_SESSION", session)

	raw := "https://accounts.example/oauth?code=" + strings.TrimSuffix(strings.Repeat("a=1&", 960), "&")
	if len(raw) > 4096 || len(raw) < 3800 {
		t.Fatalf("test URL length %d out of range", len(raw))
	}
	code, out, errs := runCLI("open-url", raw)
	if code != 0 {
		t.Fatalf("open-url long: %d out %q err %q", code, out, errs)
	}
	got, frame := readOpenURLRaw(t, ws, 5*time.Second)
	if got != raw {
		t.Fatalf("open-url URL length %d, want %d", len(got), len(raw))
	}
	if len(frame) >= 8192 || bytes.Contains(frame, []byte(`\u0026`)) {
		t.Fatalf("open-url frame expanded: %d bytes", len(frame))
	}
}

func TestOpenURLDoesNotCreateHome(t *testing.T) {
	dir := filepath.Join(shortTemp(t), "missing-home")
	t.Setenv("HANDLINE_HOME", dir)
	t.Setenv("HANDLINE_TERM_SESSION", strings.Repeat("a", 32))
	code, _, _ := runCLI("open-url", "https://example.com/x")
	if code != 1 {
		t.Fatalf("code %d, want 1", code)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("state folder was made: %v", err)
	}
}

func TestOpenURLNoTermService(t *testing.T) {
	h := cliHome(t)
	t.Setenv("HANDLINE_TERM_SESSION", strings.Repeat("a", 32))
	code, out, errs := runCLI("open-url", "https://example.com/x")
	if code != 1 {
		t.Fatalf("code %d, want 1", code)
	}
	if out != "" || errs == "" {
		t.Errorf("out %q err %q", out, errs)
	}
	_ = h
}
