package files

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/handline-sh/handline/internal/cookieauth"
)

const goodCookie = "code-server-session=good"

// syncBuffer is a log destination tests can read while the server writes.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// fakeCodeServer answers /login like code-server: a redirect for the good
// cookie, the form otherwise.
type fakeCodeServer struct {
	*httptest.Server
	calls atomic.Int64
	// hold, when set, makes /login wait until it is closed.
	hold chan struct{}
}

func newFakeCodeServer(t *testing.T) *fakeCodeServer {
	f := &fakeCodeServer{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/login" {
			http.NotFound(w, r)
			return
		}
		f.calls.Add(1)
		if f.hold != nil {
			<-f.hold
		}
		for _, c := range r.Cookies() {
			if c.Name == "code-server-session" && c.Value == "good" {
				http.Redirect(w, r, "./", http.StatusFound)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "<form>login</form>")
	}))
	t.Cleanup(f.Close)
	return f
}

type harness struct {
	t    *testing.T
	s    *server
	cs   *fakeCodeServer
	root string
	logs *syncBuffer
}

// newHarness serves one root, root, through a roots file.
func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "proj")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	// t.TempDir is under /var, a link to /private/var; use the real path.
	root, _ = filepath.EvalSymlinks(root)
	cs := newFakeCodeServer(t)
	u, _ := url.Parse(cs.URL)
	logs := &syncBuffer{}
	rootsFile := filepath.Join(dir, "roots")
	writeFile(t, rootsFile, "proj = "+root+"\n")
	rg := FindRipgrep()
	s := newServer(Config{
		Auth:         cookieauth.New(u),
		ClientHeader: true,
		RootsFile:    rootsFile,
		RgPath:       rg,
		Logger:       log.New(logs, "", 0),
	})
	s.roots.recheck = 0
	return &harness{t: t, s: s, cs: cs, root: root, logs: logs}
}

func (h *harness) needRg() {
	if h.s.search.rg == "" {
		h.t.Skip("no ripgrep on this machine")
	}
}

func writeFile(t *testing.T, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) file(rel, content string) string {
	p := filepath.Join(h.root, rel)
	writeFile(h.t, p, content)
	return p
}

func (h *harness) symlink(target, rel string) {
	h.t.Helper()
	if err := os.Symlink(target, filepath.Join(h.root, rel)); err != nil {
		h.t.Fatal(err)
	}
}

type req struct {
	method  string
	path    string // after /__ide/v1
	query   url.Values
	header  http.Header
	noAuth  bool
	noIDE   bool
	rawPath string // full raw request target, used as is
}

func (h *harness) do(r req) *httptest.ResponseRecorder {
	h.t.Helper()
	if r.method == "" {
		r.method = http.MethodGet
	}
	target := r.rawPath
	if target == "" {
		target = prefix + r.path
		if r.query != nil {
			target += "?" + r.query.Encode()
		}
	}
	hr := httptest.NewRequest(r.method, target, nil)
	for k, v := range r.header {
		hr.Header[k] = v
	}
	if !r.noAuth {
		hr.Header.Set("Cookie", goodCookie)
	}
	if !r.noIDE {
		hr.Header.Set("X-IDE-Client", "1")
	}
	w := httptest.NewRecorder()
	h.s.ServeHTTP(w, hr)
	return w
}

func (h *harness) get(p string, kv ...string) *httptest.ResponseRecorder {
	h.t.Helper()
	q := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		q.Set(kv[i], kv[i+1])
	}
	return h.do(req{path: p, query: q})
}

func decode[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("bad JSON (%d): %v: %s", w.Code, err, w.Body.String())
	}
	return v
}

type errBody struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

func expectError(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status %d, want %d: %s", w.Code, status, w.Body.String())
	}
	e := decode[errBody](t, w)
	if e.Error != code || e.Message == "" {
		t.Fatalf("error %+v, want code %q", e, code)
	}
	checkSafety(t, w)
}

func checkSafety(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	h := w.Header()
	if h.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q", h.Get("X-Content-Type-Options"))
	}
	if h.Get("Content-Security-Policy") != "sandbox; default-src 'none'" {
		t.Errorf("Content-Security-Policy = %q", h.Get("Content-Security-Policy"))
	}
	if h.Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q", h.Get("Cache-Control"))
	}
}

type listBody struct {
	Path    string `json:"path"`
	Entries []struct {
		Name     string `json:"name"`
		Type     string `json:"type"`
		Size     int64  `json:"size"`
		Modified string `json:"modified"`
		Link     bool   `json:"link"`
	} `json:"entries"`
	Truncated bool `json:"truncated"`
}

func (b listBody) find(name string) (typ string, link bool, ok bool) {
	for _, e := range b.Entries {
		if e.Name == name {
			return e.Type, e.Link, true
		}
	}
	return "", false, false
}

// --- signing in -------------------------------------------------------------

func TestHeaderRequired(t *testing.T) {
	h := newHarness(t)
	w := h.do(req{path: "/roots", noIDE: true})
	expectError(t, w, 400, "bad_request")
	if n := h.cs.calls.Load(); n != 0 {
		t.Fatalf("code-server asked %d times before the header check", n)
	}
	w = h.do(req{path: "/roots", noIDE: true, header: http.Header{"X-Ide-Client": {"0"}}})
	expectError(t, w, 400, "bad_request")
}

func TestSignedOut(t *testing.T) {
	h := newHarness(t)
	expectError(t, h.do(req{path: "/roots", noAuth: true}), 401, "signed_out")
	expectError(t, h.do(req{path: "/roots", noAuth: true, header: http.Header{"Cookie": {"code-server-session=wrong"}}}), 401, "signed_out")
	// Signed out before anything else is looked at.
	expectError(t, h.do(req{path: "/nope", noAuth: true}), 401, "signed_out")
	if w := h.get("/roots"); w.Code != 200 {
		t.Fatalf("signed in: %d %s", w.Code, w.Body.String())
	}
}

func TestCodeServerDown(t *testing.T) {
	h := newHarness(t)
	h.cs.Close()
	expectError(t, h.get("/roots"), 502, "host_error")
}

func TestSessionCache(t *testing.T) {
	h := newHarness(t)
	now := time.Unix(1_000_000, 0)
	var mu sync.Mutex
	h.s.auth.(*cookieauth.Sessions).Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }

	for i := 0; i < 3; i++ {
		if w := h.get("/roots"); w.Code != 200 {
			t.Fatal(w.Code)
		}
	}
	if n := h.cs.calls.Load(); n != 1 {
		t.Fatalf("asked code-server %d times for one cookie within 10 s", n)
	}
	advance(9 * time.Second)
	h.get("/roots")
	if n := h.cs.calls.Load(); n != 1 {
		t.Fatalf("asked again after 9 s: %d", n)
	}
	advance(1 * time.Second)
	h.get("/roots")
	if n := h.cs.calls.Load(); n != 2 {
		t.Fatalf("not asked again after 10 s: %d", n)
	}

	// Signed-out answers are never kept.
	before := h.cs.calls.Load()
	for i := 0; i < 3; i++ {
		expectError(t, h.do(req{path: "/roots", noAuth: true, header: http.Header{"Cookie": {"code-server-session=bad"}}}), 401, "signed_out")
	}
	if n := h.cs.calls.Load() - before; n != 3 {
		t.Fatalf("signed-out answers: asked %d times, want 3", n)
	}
	// A different cookie is a different session.
	before = h.cs.calls.Load()
	h.do(req{path: "/roots", noAuth: true, header: http.Header{"Cookie": {goodCookie + "; other=1"}}})
	if h.cs.calls.Load() != before+1 {
		t.Fatal("a different cookie header used the cached answer")
	}
}

func TestSessionCoalescing(t *testing.T) {
	h := newHarness(t)
	h.cs.hold = make(chan struct{})
	var wg sync.WaitGroup
	codes := make([]int, 10)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = h.get("/roots").Code
		}()
	}
	// Let them all queue up on the one question.
	deadline := time.Now().Add(2 * time.Second)
	for h.cs.calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	close(h.cs.hold)
	wg.Wait()
	if n := h.cs.calls.Load(); n != 1 {
		t.Fatalf("10 concurrent requests asked code-server %d times", n)
	}
	for i, c := range codes {
		if c != 200 {
			t.Fatalf("request %d: %d", i, c)
		}
	}
}

func TestMethodsAndUnknown(t *testing.T) {
	h := newHarness(t)
	h.file("a.txt", "hello")
	w := h.do(req{method: http.MethodPost, path: "/roots"})
	expectError(t, w, 405, "bad_request")
	w = h.do(req{method: http.MethodHead, path: "/raw", query: url.Values{"root": {"proj"}, "path": {"a.txt"}}})
	if w.Code != 200 || w.Header().Get("Etag") == "" {
		t.Fatalf("HEAD /raw: %d %v", w.Code, w.Header())
	}
	expectError(t, h.get("/nope"), 404, "not_found")
	expectError(t, h.do(req{rawPath: "/__ide/v1/%2e%2e/roots"}), 404, "not_found")
	expectError(t, h.do(req{rawPath: "/__ide/v1/roots/../roots"}), 404, "not_found")
	expectError(t, h.get("/list", "root", "nope"), 404, "not_found")
	expectError(t, h.get("/list"), 400, "bad_request")
	expectError(t, h.do(req{rawPath: "/__ide/v1/list?root=proj&root=proj"}), 400, "bad_request")
}

func TestHealthz(t *testing.T) {
	h := newHarness(t)
	w := h.do(req{rawPath: "/healthz", noAuth: true, noIDE: true})
	if w.Code != 204 {
		t.Fatal(w.Code)
	}
	if h.cs.calls.Load() != 0 {
		t.Fatal("health check asked code-server")
	}
}

// --- roots ------------------------------------------------------------------

func TestRootsFile(t *testing.T) {
	h := newHarness(t)
	dir := filepath.Dir(h.s.roots.file)
	other := filepath.Join(dir, "other")
	os.Mkdir(other, 0o755)
	other2 := filepath.Join(dir, "x", "other")
	os.MkdirAll(other2, 0o755)
	locked := filepath.Join(dir, "locked")
	os.Mkdir(locked, 0o000)
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	home, _ := os.UserHomeDir()

	writeFile(t, h.s.roots.file, strings.Join([]string{
		"# comment",
		"",
		"proj = " + h.root,
		other,
		other2,
		"   " + other + "   ",
		"Home dir = ~",
		"missing = " + filepath.Join(dir, "nope"),
		"locked = " + locked,
		"relative = some/path",
		"bad line",
	}, "\n"))
	type rootsBody struct {
		Roots []rootEntry `json:"roots"`
	}
	w := h.get("/roots")
	b := decode[rootsBody](t, w)
	checkSafety(t, w)
	ids := map[string]rootEntry{}
	for _, r := range b.Roots {
		ids[r.ID] = r
	}
	if ids["proj"].Path != h.root || ids["proj"].Name != "proj" {
		t.Errorf("proj: %+v", ids["proj"])
	}
	if ids["other"].Path != other {
		t.Errorf("first 'other' should keep the plain id: %+v", b.Roots)
	}
	sum := sha256.Sum256([]byte(other2))
	if r := ids["other-"+hex.EncodeToString(sum[:4])]; r.Path != other2 {
		t.Errorf("second 'other' should get a suffix from its path: %+v", b.Roots)
	}
	if ids["home-dir"].Path != home {
		t.Errorf("~ not expanded: %+v", b.Roots)
	}
	if _, ok := ids["missing"]; ok {
		t.Error("missing root listed")
	}
	if _, ok := ids["locked"]; ok {
		t.Error("unreadable root listed")
	}
	if len(b.Roots) != 4 {
		t.Errorf("roots: %+v", b.Roots)
	}
	for _, want := range []string{"skipped", "not an absolute path", "want `name = /path`", "repeats an earlier line"} {
		if !strings.Contains(h.logs.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, h.logs.String())
		}
	}

	// Changed file: read again without a restart.
	writeFile(t, h.s.roots.file, "renamed = "+h.root+"\n")
	b = decode[rootsBody](t, h.get("/roots"))
	if len(b.Roots) != 1 || b.Roots[0].ID != "renamed" {
		t.Fatalf("after change: %+v", b.Roots)
	}
	expectError(t, h.get("/list", "root", "proj"), 404, "not_found")

	// No file: the default folder.
	os.Remove(h.s.roots.file)
	h.s.roots.defaultRoot = other
	b = decode[rootsBody](t, h.get("/roots"))
	if len(b.Roots) != 1 || b.Roots[0].ID != "other" || b.Roots[0].Path != other {
		t.Fatalf("default root: %+v", b.Roots)
	}
}

func TestIDs(t *testing.T) {
	got := assignIDs([]rootEntry{
		{Name: "My Project", Path: "/a"},
		{Name: "my-project", Path: "/b"},
		{Name: "中文 項目", Path: "/c"},
		{Name: "!!!", Path: "/d"},
		{Name: "My Project", Path: "/a2"},
	})
	if got[0].ID != "my-project" || !strings.HasPrefix(got[1].ID, "my-project-") || got[2].ID != "中文-項目" || got[3].ID != "root" {
		t.Fatalf("%+v", got)
	}
	seen := map[string]bool{}
	for _, e := range got {
		if seen[e.ID] {
			t.Fatalf("duplicate id %q", e.ID)
		}
		seen[e.ID] = true
	}
	// Stable: the same entries give the same ids.
	again := assignIDs([]rootEntry{
		{Name: "My Project", Path: "/a"},
		{Name: "my-project", Path: "/b"},
		{Name: "中文 項目", Path: "/c"},
		{Name: "!!!", Path: "/d"},
		{Name: "My Project", Path: "/a2"},
	})
	for i := range got {
		if got[i].ID != again[i].ID {
			t.Fatal("ids changed")
		}
	}
}

// --- paths ------------------------------------------------------------------

func TestPathTraversal(t *testing.T) {
	h := newHarness(t)
	h.file("a.txt", "inside")
	outside := filepath.Join(filepath.Dir(h.root), "secret.txt")
	writeFile(t, outside, "secret")
	for _, p := range []string{
		"../secret.txt", "a/../../secret.txt", "..", "./a.txt", "a.txt/", "/a.txt", outside,
		"a//b", ".", "a\x00b", "\xff",
	} {
		for _, ep := range []string{"/raw", "/stat", "/list"} {
			w := h.get(ep, "root", "proj", "path", p)
			expectError(t, w, 400, "bad_request")
		}
	}
	// Encoded dots arrive decoded and are refused the same way.
	for _, raw := range []string{"%2e%2e/secret.txt", "%2E%2E%2Fsecret.txt", "..%2fsecret.txt", "%2fetc%2fpasswd"} {
		w := h.do(req{rawPath: "/__ide/v1/raw?root=proj&path=" + raw})
		expectError(t, w, 400, "bad_request")
	}
	if w := h.get("/raw", "root", "proj", "path", "a.txt"); w.Code != 200 || w.Body.String() != "inside" {
		t.Fatalf("plain read: %d %q", w.Code, w.Body.String())
	}
}

func TestSymlinks(t *testing.T) {
	h := newHarness(t)
	outDir := filepath.Join(filepath.Dir(h.root), "outside")
	writeFile(t, filepath.Join(outDir, "secret.txt"), "secret")
	h.file("sub/inner.txt", "inner")
	h.symlink(filepath.Join(outDir, "secret.txt"), "out-file")
	h.symlink(outDir, "out-dir")
	h.symlink("../outside", "rel-out")
	h.symlink("sub/inner.txt", "in-file")
	h.symlink("sub", "in-dir")
	h.symlink("../sub/inner.txt", "sub/up-in")
	h.symlink(filepath.Join(h.root, "sub/inner.txt"), "abs-in")
	h.symlink("nowhere", "broken")
	os.Mkdir(filepath.Join(h.root, "mid"), 0o755)
	h.symlink(outDir, "mid/link")

	for _, p := range []string{"out-file", "out-dir/secret.txt", "rel-out/secret.txt", "mid/link/secret.txt", "broken"} {
		expectError(t, h.get("/raw", "root", "proj", "path", p), 404, "not_found")
		expectError(t, h.get("/stat", "root", "proj", "path", p), 404, "not_found")
	}
	for _, p := range []string{"out-dir", "rel-out", "mid/link"} {
		expectError(t, h.get("/list", "root", "proj", "path", p), 404, "not_found")
	}
	for _, p := range []string{"in-file", "in-dir/inner.txt", "sub/up-in"} {
		w := h.get("/raw", "root", "proj", "path", p)
		if w.Code != 200 || w.Body.String() != "inner" {
			t.Errorf("%s: %d %q", p, w.Code, w.Body.String())
		}
	}
	if w := h.get("/list", "root", "proj", "path", "in-dir"); w.Code != 200 {
		t.Errorf("list through an inside link: %d", w.Code)
	}

	b := decode[listBody](t, h.get("/list", "root", "proj"))
	want := map[string]string{
		"out-file": "other", "out-dir": "other", "rel-out": "other", "broken": "other",
		"in-file": "file", "in-dir": "dir", "abs-in": "other",
	}
	for name, typ := range want {
		got, link, ok := b.find(name)
		if !ok || got != typ || !link {
			t.Errorf("%s: type %q link %v listed %v, want %q link", name, got, link, ok, typ)
		}
	}
	if got, link, _ := b.find("sub"); got != "dir" || link {
		t.Errorf("sub: %q %v", got, link)
	}
}

func TestRootItselfIsALink(t *testing.T) {
	h := newHarness(t)
	h.file("a.txt", "x")
	link := filepath.Join(filepath.Dir(h.root), "proj-link")
	os.Symlink(h.root, link)
	writeFile(t, h.s.roots.file, "l = "+link+"\n")
	if w := h.get("/raw", "root", "l", "path", "a.txt"); w.Code != 200 {
		t.Fatalf("root behind a link: %d", w.Code)
	}
}

func TestOddNames(t *testing.T) {
	h := newHarness(t)
	names := []string{"with space.txt", "中文 檔案.txt", "emoji 😀.txt", "new\nline.txt", "-rf", "--files", "tab\tname", "quote\"'.txt", "back\\slash"}
	for _, n := range names {
		h.file(n, "content of "+n)
	}
	b := decode[listBody](t, h.get("/list", "root", "proj"))
	for _, n := range names {
		if typ, _, ok := b.find(n); !ok || typ != "file" {
			t.Errorf("%q not listed as a file", n)
		}
		w := h.get("/raw", "root", "proj", "path", n)
		if w.Code != 200 || w.Body.String() != "content of "+n {
			t.Errorf("raw %q: %d %q", n, w.Code, w.Body.String())
		}
	}
	// A name that is not UTF-8, where the file system allows it.
	if err := os.WriteFile(filepath.Join(h.root, "bad\xffname"), nil, 0o644); err == nil {
		b = decode[listBody](t, h.get("/list", "root", "proj"))
		for _, e := range b.Entries {
			if strings.Contains(e.Name, "bad") {
				t.Errorf("non-UTF-8 name listed: %q", e.Name)
			}
		}
	}
}

func TestListOrderAndLimit(t *testing.T) {
	h := newHarness(t)
	for _, n := range []string{"b.txt", "A.txt", "c", "Zdir/x", "adir/x", ".hidden", ".git/config"} {
		h.file(n, "x")
	}
	b := decode[listBody](t, h.get("/list", "root", "proj"))
	var got []string
	for _, e := range b.Entries {
		got = append(got, e.Name)
	}
	want := ".git adir Zdir .hidden A.txt b.txt c"
	if strings.Join(got, " ") != want {
		t.Fatalf("order %q, want %q", strings.Join(got, " "), want)
	}
	if b.Path != "" || b.Truncated {
		t.Fatalf("%+v", b)
	}
	for _, e := range b.Entries {
		if _, err := time.Parse(time.RFC3339, e.Modified); err != nil || !strings.HasSuffix(e.Modified, "Z") {
			t.Fatalf("modified %q", e.Modified)
		}
	}
	expectError(t, h.get("/list", "root", "proj", "path", "b.txt"), 409, "wrong_type")
	expectError(t, h.get("/list", "root", "proj", "path", "nope"), 404, "not_found")

	big := filepath.Join(h.root, "big")
	os.Mkdir(big, 0o755)
	for i := 0; i < maxEntries+3; i++ {
		f, err := os.Create(filepath.Join(big, fmt.Sprintf("f%05d", i)))
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	b = decode[listBody](t, h.get("/list", "root", "proj", "path", "big"))
	if !b.Truncated || len(b.Entries) != maxEntries {
		t.Fatalf("big folder: %d entries, truncated %v", len(b.Entries), b.Truncated)
	}
}

// within runs a request on its own goroutine and fails the test if it
// does not finish in time.
func (h *harness) within(d time.Duration, p string, kv ...string) *httptest.ResponseRecorder {
	h.t.Helper()
	ch := make(chan *httptest.ResponseRecorder, 1)
	go func() { ch <- h.get(p, kv...) }()
	select {
	case w := <-ch:
		return w
	case <-time.After(d):
		h.t.Fatalf("%s %v blocked", p, kv)
		return nil
	}
}

func TestSpecialFilesDoNotBlock(t *testing.T) {
	h := newHarness(t)
	if err := syscall.Mkfifo(filepath.Join(h.root, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Unix socket paths must be short on macOS, so this root is in /tmp.
	sockDir, err := os.MkdirTemp("/tmp", "tnf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	ln, err := net.Listen("unix", filepath.Join(sockDir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	writeFile(t, h.s.roots.file, "proj = "+h.root+"\nsock = "+sockDir+"\n")

	for _, c := range []struct{ root, path string }{{"proj", "fifo"}, {"sock", "s"}} {
		expectError(t, h.within(5*time.Second, "/raw", "root", c.root, "path", c.path), 409, "wrong_type")
		w := h.within(5*time.Second, "/stat", "root", c.root, "path", c.path)
		if st := decode[statBody](t, w); w.Code != 200 || st.Type != "other" || st.Size != nil || st.Version != "" {
			t.Errorf("stat %s: %d %+v", c.path, w.Code, st)
		}
		expectError(t, h.within(5*time.Second, "/list", "root", c.root, "path", c.path), 409, "wrong_type")
	}
	b := decode[listBody](t, h.within(5*time.Second, "/list", "root", "proj"))
	if typ, _, _ := b.find("fifo"); typ != "other" {
		t.Errorf("fifo listed as %q", typ)
	}
	// Opening a FIFO directly, as when one is swapped in after the type
	// check, must not block either.
	rt, err := os.OpenRoot(h.root)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	start := time.Now()
	f, err := rt.OpenFile("fifo", openFlags, 0)
	if err != nil || time.Since(start) > time.Second {
		t.Fatalf("open fifo: %v after %v", err, time.Since(start))
	}
	o := &openedFile{f: f}
	if err := h.s.describe(o); !errors.Is(err, errNotFile) {
		t.Fatalf("describe(fifo): %v", err)
	}
	f.Close()
}

func TestUnreadable(t *testing.T) {
	h := newHarness(t)
	h.file("locked.txt", "x")
	os.Chmod(filepath.Join(h.root, "locked.txt"), 0)
	os.Mkdir(filepath.Join(h.root, "lockeddir"), 0)
	t.Cleanup(func() { os.Chmod(filepath.Join(h.root, "lockeddir"), 0o755) })
	expectError(t, h.get("/raw", "root", "proj", "path", "locked.txt"), 403, "forbidden")
	expectError(t, h.get("/stat", "root", "proj", "path", "locked.txt"), 403, "forbidden")
	expectError(t, h.get("/list", "root", "proj", "path", "lockeddir"), 403, "forbidden")
	expectError(t, h.get("/raw", "root", "proj", "path", "lockeddir/x"), 403, "forbidden")
}

// --- stat and raw -----------------------------------------------------------

type statBody struct {
	Path     string `json:"path"`
	Type     string `json:"type"`
	Size     *int64 `json:"size"`
	Modified string `json:"modified"`
	Kind     string `json:"kind"`
	Version  string `json:"version"`
}

func TestStat(t *testing.T) {
	h := newHarness(t)
	content := "select * from t\n"
	h.file("db/a.sql", content)
	h.file("img.png", "\x89PNG\r\n\x1a\n\x00\x00rest")
	h.file("bin", "ab\x00cd")
	h.file("latin1.txt", "caf\xe9")
	h.file("empty", "")

	w := h.get("/stat", "root", "proj", "path", "db/a.sql")
	st := decode[statBody](t, w)
	sum := sha256.Sum256([]byte(content))
	if st.Path != "db/a.sql" || st.Type != "file" || st.Size == nil || *st.Size != int64(len(content)) ||
		st.Kind != "text" || st.Version != hex.EncodeToString(sum[:]) {
		t.Fatalf("%+v", st)
	}
	checkSafety(t, w)
	for p, kind := range map[string]string{"img.png": "image", "bin": "binary", "latin1.txt": "binary", "empty": "text"} {
		if st := decode[statBody](t, h.get("/stat", "root", "proj", "path", p)); st.Kind != kind {
			t.Errorf("%s: kind %q, want %q", p, st.Kind, kind)
		}
	}
	if st := decode[statBody](t, h.get("/stat", "root", "proj", "path", "empty")); st.Size == nil || *st.Size != 0 {
		t.Error("size of an empty file left out")
	}
	w = h.get("/stat", "root", "proj", "path", "db")
	var raw map[string]any
	json.Unmarshal(w.Body.Bytes(), &raw)
	if len(raw) != 3 || raw["type"] != "dir" || raw["path"] != "db" || raw["modified"] == nil {
		t.Fatalf("folder stat: %v", raw)
	}
	w = h.get("/stat", "root", "proj")
	json.Unmarshal(w.Body.Bytes(), &raw)
	if raw["type"] != "dir" || raw["path"] != "" {
		t.Fatalf("root stat: %v", raw)
	}
}

func TestKinds(t *testing.T) {
	cases := []struct {
		head     string
		complete bool
		want     string
	}{
		{"hello", true, "text"},
		{"", true, "text"},
		{"中文", true, "text"},
		{"ab\xe4\xb8", false, "text"}, // cut inside 中 at the 64 KB mark
		{"ab\xe4\xb8", true, "binary"},
		{"ab\xff", false, "binary"},
		{"\xff\xd8\xff\xe0", true, "image"},
		{"GIF89a", true, "image"},
		{"RIFF\x00\x00\x00\x00WEBPVP8 ", true, "image"},
		{"\x00\x00\x00\x18ftypheic", true, "image"},
		{"\x00\x00\x00\x18ftypisom", true, "binary"},
		{"a\x00b", true, "binary"},
	}
	for _, c := range cases {
		if got := detectKind([]byte(c.head), c.complete); got != c.want {
			t.Errorf("%q complete=%v: %s, want %s", c.head, c.complete, got, c.want)
		}
	}
}

func TestRaw(t *testing.T) {
	h := newHarness(t)
	content := "0123456789<script>alert(1)</script>"
	h.file("page.html", content)
	sum := sha256.Sum256([]byte(content))
	etag := `"` + hex.EncodeToString(sum[:]) + `"`

	w := h.get("/raw", "root", "proj", "path", "page.html")
	if w.Code != 200 || w.Body.String() != content {
		t.Fatalf("%d %q", w.Code, w.Body.String())
	}
	hd := w.Header()
	for k, v := range map[string]string{
		"Content-Type":            "application/octet-stream",
		"Content-Disposition":     "attachment",
		"X-Content-Type-Options":  "nosniff",
		"Content-Security-Policy": "sandbox; default-src 'none'",
		"Etag":                    etag,
		"X-Ide-Kind":              "text",
	} {
		if hd.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, hd.Get(k), v)
		}
	}

	rq := func(hdr http.Header) *httptest.ResponseRecorder {
		return h.do(req{path: "/raw", query: url.Values{"root": {"proj"}, "path": {"page.html"}}, header: hdr})
	}
	w = rq(http.Header{"Range": {"bytes=2-5"}})
	if w.Code != 206 || w.Body.String() != "2345" || w.Header().Get("Content-Range") != fmt.Sprintf("bytes 2-5/%d", len(content)) {
		t.Fatalf("range: %d %q %v", w.Code, w.Body.String(), w.Header())
	}
	if w.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatal("range changed the content type")
	}
	w = rq(http.Header{"Range": {"bytes=-3"}})
	if w.Code != 206 || w.Body.String() != "pt>" {
		t.Fatalf("suffix range: %d %q", w.Code, w.Body.String())
	}
	w = rq(http.Header{"Range": {"bytes=0-1,4-5"}})
	if w.Code != 200 || w.Body.String() != content || w.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("multi range: %d %v", w.Code, w.Header())
	}
	w = rq(http.Header{"If-None-Match": {etag}})
	if w.Code != 304 || w.Body.Len() != 0 {
		t.Fatalf("If-None-Match: %d", w.Code)
	}
	w = rq(http.Header{"If-None-Match": {`"other"`}})
	if w.Code != 200 {
		t.Fatalf("stale If-None-Match: %d", w.Code)
	}
	w = rq(http.Header{"Range": {"bytes=0-1"}, "If-Range": {`"old"`}})
	if w.Code != 200 {
		t.Fatalf("If-Range with an old version should send everything: %d", w.Code)
	}
	w = rq(http.Header{"Range": {"bytes=0-1"}, "If-Range": {etag}})
	if w.Code != 206 {
		t.Fatalf("If-Range with the current version: %d", w.Code)
	}

	// Changing the file changes the version.
	h.file("page.html", content+"!")
	if w := h.get("/raw", "root", "proj", "path", "page.html"); w.Header().Get("Etag") == etag {
		t.Fatal("version did not change")
	}
	expectError(t, h.get("/raw", "root", "proj", "path", "nope"), 404, "not_found")
	expectError(t, h.get("/raw", "root", "proj"), 409, "wrong_type")
	expectError(t, h.get("/raw", "root", "proj", "path", "missing/dir/x"), 404, "not_found")
}

func TestSizeLimits(t *testing.T) {
	h := newHarness(t)
	for name, size := range map[string]int64{"exact": maxRaw, "over": maxRaw + 1} {
		f, err := os.Create(filepath.Join(h.root, name))
		if err != nil {
			t.Fatal(err)
		}
		f.Truncate(size)
		f.Close()
	}
	w := h.get("/raw", "root", "proj", "path", "exact")
	if w.Code != 200 || w.Body.Len() != maxRaw {
		t.Fatalf("20 MB: %d %d", w.Code, w.Body.Len())
	}
	expectError(t, h.get("/raw", "root", "proj", "path", "over"), 413, "too_large")
	expectError(t, h.do(req{path: "/raw", query: url.Values{"root": {"proj"}, "path": {"over"}}, header: http.Header{"Range": {"bytes=0-1"}}}), 413, "too_large")
	st := decode[statBody](t, h.get("/stat", "root", "proj", "path", "over"))
	if st.Version != "" || st.Size == nil || *st.Size != maxRaw+1 || st.Kind != "binary" {
		t.Fatalf("stat over the limit: %+v", st)
	}
	if st := decode[statBody](t, h.get("/stat", "root", "proj", "path", "exact")); st.Version == "" {
		t.Fatal("no version at exactly 20 MB")
	}
}

// --- robustness -------------------------------------------------------------

func TestPanicDoesNotKill(t *testing.T) {
	h := newHarness(t)
	h.s.routes[prefix+"/panic"] = func(http.ResponseWriter, *http.Request) error { panic("boom") }
	expectError(t, h.get("/panic"), 500, "internal")
	if w := h.get("/roots"); w.Code != 200 {
		t.Fatal("server unusable after a panic")
	}
	// A panic inside file system work, on its own goroutine.
	_, err := fsRun(h.s, context.Background(), "x", func() (int, error) { panic("deep") }, nil)
	if !errors.Is(err, errInternal) {
		t.Fatalf("fsRun panic: %v", err)
	}
}

func TestStuckRead(t *testing.T) {
	h := newHarness(t)
	h.s.opTimeout = 100 * time.Millisecond
	release := make(chan struct{})
	discarded := make(chan int, opsPerRoot)
	start := time.Now()
	for i := 0; i < opsPerRoot; i++ {
		_, err := fsRun(h.s, context.Background(), "stuck", func() (int, error) { <-release; return 7, nil },
			func(v int) { discarded <- v })
		if !errors.Is(err, errStuck) {
			t.Fatalf("stuck read: %v", err)
		}
	}
	// Every slot is held by a hung read: the next one fails fast too.
	_, err := fsRun(h.s, context.Background(), "stuck", func() (int, error) { return 1, nil }, nil)
	if !errors.Is(err, errStuck) {
		t.Fatalf("full gate: %v", err)
	}
	// Another root is not affected.
	if v, err := fsRun(h.s, context.Background(), "other", func() (int, error) { return 1, nil }, nil); err != nil || v != 1 {
		t.Fatalf("other root: %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("too slow")
	}
	close(release)
	for i := 0; i < opsPerRoot; i++ {
		select {
		case <-discarded:
		case <-time.After(2 * time.Second):
			t.Fatal("late results not discarded")
		}
	}
	// The slots come back.
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, err := fsRun(h.s, context.Background(), "stuck", func() (int, error) { return 1, nil }, nil)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("gate never freed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	w := httptest.NewRecorder()
	writeError(w, errStuck)
	if w.Code != 403 {
		t.Fatal(w.Code)
	}
}

// Nothing the service says calls the computer a Mac, and only macOS is
// said to ask for permission.
func TestMessagesNameNoMac(t *testing.T) {
	for _, e := range []*apiError{errForbidden, errStuck, errInternal, errNoRg, errWriteForbidden, errSaveStuck, errDiskFull} {
		if strings.Contains(e.message, "Mac") || !strings.Contains(e.message, "computer") {
			t.Errorf("%s: %q", e.code, e.message)
		}
		if strings.Contains(e.message, "macOS") && runtime.GOOS != "darwin" {
			t.Errorf("%s speaks of macOS here: %q", e.code, e.message)
		}
	}
	if s := whyStuck("linux"); strings.Contains(s, "macOS") || !strings.Contains(s, "disk") {
		t.Errorf("on Linux: %q", s)
	}
	if s := whyStuck("darwin"); !strings.Contains(s, "macOS may be asking") || !strings.Contains(s, "disk") {
		t.Errorf("on macOS: %q", s)
	}
}

func TestLogs(t *testing.T) {
	h := newHarness(t)
	h.needRg()
	h.file("a.txt", "SECRETCONTENT here")
	h.get("/grep", "root", "proj", "q", "SECRETCONTENT")
	h.get("/find", "root", "proj", "q", "SECRETNAME")
	h.get("/raw", "root", "proj", "path", "a.txt")
	logs := h.logs.String()
	for _, bad := range []string{"SECRETCONTENT", "SECRETNAME", "a.txt", "good", "code-server-session"} {
		if strings.Contains(logs, bad) {
			t.Errorf("log has %q:\n%s", bad, logs)
		}
	}
	for _, want := range []string{"GET /grep 200 ", "GET /find 200 ", "GET /raw 200 "} {
		if !strings.Contains(logs, want) {
			t.Errorf("log lacks %q:\n%s", want, logs)
		}
	}
}

func TestHTTPServerLimits(t *testing.T) {
	srv := NewHTTPServer(http.NotFoundHandler(), log.New(io.Discard, "", 0))
	if srv.ReadHeaderTimeout == 0 || srv.ReadTimeout == 0 || srv.WriteTimeout == 0 || srv.IdleTimeout == 0 || srv.MaxHeaderBytes == 0 {
		t.Fatalf("%+v", srv)
	}
}
