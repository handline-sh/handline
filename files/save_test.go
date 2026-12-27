package files

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func ifMatch(content string) http.Header {
	return http.Header{"If-Match": {`"` + sum(content) + `"`}}
}

func ifNone() http.Header { return http.Header{"If-None-Match": {"*"}} }

// put sends PUT /file. A "Content-Length" with no values in hdr leaves
// the header out.
func (h *harness) put(p, body string, hdr http.Header) *httptest.ResponseRecorder {
	return h.putCtx(context.Background(), p, body, hdr)
}

func (h *harness) putCtx(ctx context.Context, p, body string, hdr http.Header) *httptest.ResponseRecorder {
	h.t.Helper()
	q := url.Values{"root": {"proj"}, "path": {p}}
	r := httptest.NewRequestWithContext(ctx, http.MethodPut, prefix+"/file?"+q.Encode(), strings.NewReader(body))
	r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	r.Header.Set("Cookie", goodCookie)
	r.Header.Set("X-IDE-Client", "1")
	for k, v := range hdr {
		if len(v) == 0 {
			r.Header.Del(k)
			continue
		}
		r.Header[k] = v
	}
	// What a server takes from the header.
	if n, err := strconv.ParseInt(r.Header.Get("Content-Length"), 10, 64); err == nil {
		r.ContentLength = n
	}
	w := httptest.NewRecorder()
	h.s.ServeHTTP(w, r)
	return w
}

func (h *harness) read(rel string) string {
	h.t.Helper()
	b, err := os.ReadFile(filepath.Join(h.root, rel))
	if err != nil {
		h.t.Fatal(err)
	}
	return string(b)
}

// temps lists the temporary files left anywhere in the test's folder,
// inside the root and beside it.
func (h *harness) temps() []string {
	var left []string
	_ = filepath.WalkDir(filepath.Dir(h.root), func(p string, d fs.DirEntry, err error) error {
		if err == nil && strings.HasPrefix(d.Name(), tempPrefix) {
			left = append(left, p)
		}
		return nil
	})
	return left
}

func (h *harness) noTemps() {
	h.t.Helper()
	if left := h.temps(); len(left) > 0 {
		h.t.Fatalf("temporary files left: %v", left)
	}
}

// eventuallyNoTemps waits for work the request gave up on to clean up.
func (h *harness) eventuallyNoTemps() {
	h.t.Helper()
	waitUntil(h.t, "temporary files to go", func() bool { return len(h.temps()) == 0 })
}

// clocks are the file system clocks a test runs with: this system's, and
// one that stands still for the whole test, as Linux's does for some
// milliseconds at a time. Writes then leave equal times on any system.
var clocks = []struct {
	name string
	set  func(h *harness)
}{
	{"clock runs", func(*harness) {}},
	{"clock stands still", func(h *harness) {
		// Ahead of the real clock, so that the time stays recent however
		// long the test takes.
		at := time.Now().Add(time.Hour).UnixNano()
		h.s.fileTime = func(int64) int64 { return at }
	}},
}

// noSwap makes the volume one that cannot swap two names.
func noSwap(h *harness) {
	h.s.swap = func(int, string, string) error { return unix.ENOTSUP }
}

// overwrite writes into the file as it is, keeping its inode.
func overwrite(t *testing.T, p, content string) {
	t.Helper()
	f, err := os.OpenFile(p, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt([]byte(content), 0); err != nil {
		t.Fatal(err)
	}
}

func inode(t *testing.T, p string) uint64 {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Sys().(*syscall.Stat_t).Ino
}

func expectSaved(t *testing.T, w *httptest.ResponseRecorder, status int, content string) statBody {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status %d, want %d: %s", w.Code, status, w.Body.String())
	}
	st := decode[statBody](t, w)
	if st.Type != "file" || st.Version != sum(content) || st.Size == nil || *st.Size != int64(len(content)) || st.Modified == "" || st.Kind == "" {
		t.Fatalf("answer %+v for %q", st, content)
	}
	checkSafety(t, w)
	return st
}

func expectChanged(t *testing.T, w *httptest.ResponseRecorder, version string) {
	t.Helper()
	expectError(t, w, 412, "changed")
	b := decode[struct {
		Version string `json:"version"`
	}](t, w)
	if b.Version != version {
		t.Fatalf("version beside the error %q, want %q", b.Version, version)
	}
}

// --- the contract -------------------------------------------------------------

func TestSaveStatuses(t *testing.T) {
	type tc struct {
		name   string
		setup  func(h *harness)
		path   string
		body   string
		hdr    http.Header
		status int
		code   string
		check  func(t *testing.T, h *harness, w *httptest.ResponseRecorder)
	}
	hdr := func(kv ...string) http.Header {
		out := http.Header{}
		for i := 0; i+1 < len(kv); i += 2 {
			out[kv[i]] = append(out[kv[i]], kv[i+1])
		}
		return out
	}
	old := func(h *harness) { h.file("a.txt", "old") }
	unchangedA := func(t *testing.T, h *harness, w *httptest.ResponseRecorder) {
		if got := h.read("a.txt"); got != "old" {
			t.Fatalf("a.txt changed to %q", got)
		}
	}
	v := sum("old")
	cases := []tc{
		{name: "replace", setup: old, path: "a.txt", body: "new", hdr: ifMatch("old"), status: 200,
			check: func(t *testing.T, h *harness, w *httptest.ResponseRecorder) {
				expectSaved(t, w, 200, "new")
				if h.read("a.txt") != "new" {
					t.Fatal("not written")
				}
			}},
		{name: "upper-case version", setup: old, path: "a.txt", body: "new", hdr: hdr("If-Match", `"`+strings.ToUpper(v)+`"`), status: 200},
		{name: "create", path: "n.txt", body: "made", hdr: ifNone(), status: 201,
			check: func(t *testing.T, h *harness, w *httptest.ResponseRecorder) {
				st := expectSaved(t, w, 201, "made")
				if st.Path != "n.txt" || h.read("n.txt") != "made" {
					t.Fatalf("%+v", st)
				}
			}},
		{name: "create in a folder", setup: func(h *harness) { os.Mkdir(filepath.Join(h.root, "sub"), 0o755) },
			path: "sub/n.txt", body: "x", hdr: ifNone(), status: 201},
		{name: "same content, wrong version", setup: old, path: "a.txt", body: "old", hdr: ifMatch("other"), status: 200},
		{name: "same content, If-None-Match", setup: old, path: "a.txt", body: "old", hdr: ifNone(), status: 200},
		{name: "wrong version", setup: old, path: "a.txt", body: "new", hdr: ifMatch("other"), status: 412, code: "changed",
			check: func(t *testing.T, h *harness, w *httptest.ResponseRecorder) {
				expectChanged(t, w, v)
				unchangedA(t, h, w)
			}},
		{name: "exists", setup: old, path: "a.txt", body: "new", hdr: ifNone(), status: 412, code: "changed",
			check: func(t *testing.T, h *harness, w *httptest.ResponseRecorder) {
				expectChanged(t, w, v)
				unchangedA(t, h, w)
			}},
		{name: "existing file over 20 MB", setup: func(h *harness) {
			f, _ := os.Create(filepath.Join(h.root, "big"))
			f.Truncate(maxRaw + 1)
			f.Close()
		}, path: "big", body: "x", hdr: ifMatch("y"), status: 412, code: "changed",
			check: func(t *testing.T, h *harness, w *httptest.ResponseRecorder) { expectChanged(t, w, "") }},
		{name: "gone", path: "a.txt", body: "new", hdr: ifMatch("old"), status: 404, code: "not_found"},
		{name: "no folder", path: "no/n.txt", body: "x", hdr: ifNone(), status: 404, code: "not_found"},
		{name: "a file as folder", setup: old, path: "a.txt/n.txt", body: "x", hdr: ifNone(), status: 404, code: "not_found"},
		{name: "folder", setup: func(h *harness) { os.Mkdir(filepath.Join(h.root, "d"), 0o755) },
			path: "d", body: "x", hdr: ifMatch("y"), status: 409, code: "wrong_type"},
		{name: "folder, If-None-Match", setup: func(h *harness) { os.Mkdir(filepath.Join(h.root, "d"), 0o755) },
			path: "d", body: "x", hdr: ifNone(), status: 409, code: "wrong_type"},
		{name: "the root", path: "", body: "x", hdr: ifNone(), status: 409, code: "wrong_type"},
		{name: "fifo", setup: func(h *harness) { syscall.Mkfifo(filepath.Join(h.root, "fifo"), 0o644) },
			path: "fifo", body: "x", hdr: ifMatch("y"), status: 409, code: "wrong_type"},
		{name: "weak", setup: old, path: "a.txt", body: "x", hdr: hdr("If-Match", `W/"`+v+`"`), status: 400, code: "bad_request", check: unchangedA},
		{name: "list", setup: old, path: "a.txt", body: "x", hdr: hdr("If-Match", `"`+v+`", "`+v+`"`), status: 400, code: "bad_request"},
		{name: "two lines", setup: old, path: "a.txt", body: "x", hdr: hdr("If-Match", `"`+v+`"`, "If-Match", `"`+v+`"`), status: 400, code: "bad_request"},
		{name: "unquoted", setup: old, path: "a.txt", body: "x", hdr: hdr("If-Match", v), status: 400, code: "bad_request"},
		{name: "short", setup: old, path: "a.txt", body: "x", hdr: hdr("If-Match", `"`+v[:63]+`"`), status: 400, code: "bad_request"},
		{name: "not hex", setup: old, path: "a.txt", body: "x", hdr: hdr("If-Match", `"`+v[:63]+`g"`), status: 400, code: "bad_request"},
		{name: "If-Match star", setup: old, path: "a.txt", body: "x", hdr: hdr("If-Match", "*"), status: 400, code: "bad_request"},
		{name: "empty If-Match", setup: old, path: "a.txt", body: "x", hdr: hdr("If-Match", ""), status: 400, code: "bad_request"},
		{name: "If-None-Match version", path: "n.txt", body: "x", hdr: hdr("If-None-Match", `"`+v+`"`), status: 400, code: "bad_request"},
		{name: "neither", setup: old, path: "a.txt", body: "x", status: 428, code: "bad_request", check: unchangedA},
		{name: "both", setup: old, path: "a.txt", body: "x", hdr: hdr("If-Match", `"`+v+`"`, "If-None-Match", "*"), status: 428, code: "bad_request"},
		{name: "no length", setup: old, path: "a.txt", body: "x", hdr: http.Header{"If-Match": {`"` + v + `"`}, "Content-Length": nil}, status: 411, code: "bad_request", check: unchangedA},
		{name: "too large", setup: old, path: "a.txt", body: "", hdr: http.Header{"If-Match": {`"` + v + `"`}, "Content-Length": {strconv.Itoa(maxRaw + 1)}}, status: 413, code: "too_large"},
		{name: "bad path", path: "../a.txt", body: "x", hdr: ifNone(), status: 400, code: "bad_request"},
		{name: "origin", setup: old, path: "a.txt", body: "new", hdr: http.Header{"If-Match": {`"` + v + `"`}, "Origin": {"https://example.ts.net"}}, status: 403, code: "forbidden", check: unchangedA},
		{name: "empty origin", setup: old, path: "a.txt", body: "new", hdr: http.Header{"If-Match": {`"` + v + `"`}, "Origin": {""}}, status: 403, code: "forbidden"},
		{name: "read-only", setup: func(h *harness) { old(h); os.Chmod(filepath.Join(h.root, "a.txt"), 0o444) },
			path: "a.txt", body: "new", hdr: ifMatch("old"), status: 403, code: "forbidden", check: unchangedA},
		{name: "unreadable folder", setup: func(h *harness) {
			old(h)
			os.Mkdir(filepath.Join(h.root, "locked"), 0o755)
			h.file("locked/b.txt", "old")
			os.Chmod(filepath.Join(h.root, "locked"), 0)
			h.t.Cleanup(func() { os.Chmod(filepath.Join(h.root, "locked"), 0o755) })
		}, path: "locked/b.txt", body: "new", hdr: ifMatch("old"), status: 403, code: "forbidden"},
		{name: "read-only folder, new file", setup: func(h *harness) {
			os.Mkdir(filepath.Join(h.root, "ro"), 0o555)
			h.t.Cleanup(func() { os.Chmod(filepath.Join(h.root, "ro"), 0o755) })
		}, path: "ro/n.txt", body: "x", hdr: ifNone(), status: 403, code: "forbidden"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			if c.setup != nil {
				c.setup(h)
			}
			w := h.put(c.path, c.body, c.hdr)
			if w.Code != c.status {
				t.Fatalf("status %d, want %d: %s", w.Code, c.status, w.Body.String())
			}
			if c.code != "" {
				expectError(t, w, c.status, c.code)
			} else {
				checkSafety(t, w)
			}
			if c.check != nil {
				c.check(t, h, w)
			}
			h.noTemps()
		})
	}
}

// readSpy notes whether anyone read the body.
type readSpy struct{ read atomic.Bool }

func (r *readSpy) Read(p []byte) (int, error) { r.read.Store(true); return 0, io.EOF }

func TestSaveAuthAndMethods(t *testing.T) {
	h := newHarness(t)
	h.file("a.txt", "old")

	// Origin is refused before the body is read and before code-server is
	// asked.
	spy := &readSpy{}
	r := httptest.NewRequest(http.MethodPut, prefix+"/file?root=proj&path=a.txt", spy)
	r.Header.Set("Content-Length", "3")
	r.Header.Set("Cookie", goodCookie)
	r.Header.Set("X-IDE-Client", "1")
	r.Header.Set("If-Match", `"`+sum("old")+`"`)
	r.Header.Set("Origin", "null")
	w := httptest.NewRecorder()
	before := h.cs.calls.Load()
	h.s.ServeHTTP(w, r)
	expectError(t, w, 403, "forbidden")
	if spy.read.Load() || h.cs.calls.Load() != before {
		t.Fatal("body read or code-server asked for a PUT with Origin")
	}

	q := url.Values{"root": {"proj"}, "path": {"a.txt"}}
	for _, c := range []struct {
		method, path, allow string
	}{
		{http.MethodGet, "/file", "PUT"},
		{http.MethodHead, "/file", "PUT"},
		{http.MethodPost, "/file", "PUT"},
		{http.MethodDelete, "/file", "PUT"},
		{http.MethodPut, "/stat", "GET, HEAD"},
		{http.MethodPut, "/raw", "GET, HEAD"},
		{http.MethodPut, "/roots", "GET, HEAD"},
		{http.MethodPut, "/nope", "GET, HEAD"},
	} {
		w := h.do(req{method: c.method, path: c.path, query: q})
		if w.Code != 405 || w.Header().Get("Allow") != c.allow {
			t.Errorf("%s %s: %d Allow %q, want 405 %q", c.method, c.path, w.Code, w.Header().Get("Allow"), c.allow)
		}
		if c.method != http.MethodHead {
			expectError(t, w, 405, "bad_request")
		}
	}

	expectError(t, h.put("a.txt", "new", http.Header{"If-Match": {`"` + sum("old") + `"`}, "Cookie": {"code-server-session=bad"}}), 401, "signed_out")
	expectError(t, h.put("a.txt", "new", http.Header{"If-Match": {`"` + sum("old") + `"`}, "X-Ide-Client": nil}), 400, "bad_request")
	expectError(t, h.put("a.txt", "new", http.Header{"If-Match": {`"` + sum("old") + `"`}, "Cookie": nil}), 401, "signed_out")
	h.cs.Close()
	expectError(t, h.put("a.txt", "new", ifMatch("old")), 502, "host_error")
	if h.read("a.txt") != "old" {
		t.Fatal("written without a session")
	}
}

func TestSaveUnknownRoot(t *testing.T) {
	h := newHarness(t)
	q := url.Values{"root": {"nope"}, "path": {"a.txt"}}
	r := httptest.NewRequest(http.MethodPut, prefix+"/file?"+q.Encode(), strings.NewReader("x"))
	r.Header.Set("Content-Length", "1")
	r.Header.Set("Cookie", goodCookie)
	r.Header.Set("X-IDE-Client", "1")
	r.Header.Set("If-None-Match", "*")
	w := httptest.NewRecorder()
	h.s.ServeHTTP(w, r)
	expectError(t, w, 404, "not_found")
}

func TestSaveBusy(t *testing.T) {
	h := newHarness(t)
	h.file("a.txt", "old")
	for range maxSaves {
		h.s.saveSlots <- struct{}{}
	}
	expectError(t, h.put("a.txt", "new", ifMatch("old")), 503, "busy")
	for range maxSaves {
		<-h.s.saveSlots
	}
	expectSaved(t, h.put("a.txt", "new", ifMatch("old")), 200, "new")
}

func TestSaveDiskFull(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.ENOSPC, syscall.EDQUOT} {
		h := newHarness(t)
		h.file("a.txt", "old")
		h.s.saveHook = func(step string) error {
			if step == "written" {
				return errno
			}
			return nil
		}
		expectError(t, h.put("a.txt", "new", ifMatch("old")), 507, "disk_full")
		expectError(t, h.put("n.txt", "new", ifNone()), 507, "disk_full")
		if h.read("a.txt") != "old" {
			t.Fatal("changed")
		}
		if _, err := os.Lstat(filepath.Join(h.root, "n.txt")); err == nil {
			t.Fatal("made")
		}
		h.noTemps()
	}
	if saveError(syscall.EROFS) != errWriteForbidden || saveError(syscall.EACCES) != errWriteForbidden {
		t.Fatal("refusals")
	}
}

func TestSavePanicCleansUp(t *testing.T) {
	h := newHarness(t)
	h.file("a.txt", "old")
	for _, step := range []string{"written", "checked", "commit"} {
		h.s.saveHook = func(s string) error {
			if s == step {
				panic("boom")
			}
			return nil
		}
		expectError(t, h.put("a.txt", "new", ifMatch("old")), 500, "internal")
		if h.read("a.txt") != "old" {
			t.Fatal("changed")
		}
		h.noTemps()
	}
	// The file is not left locked.
	h.s.saveHook = nil
	expectSaved(t, h.put("a.txt", "new", ifMatch("old")), 200, "new")
}

// --- content and metadata -----------------------------------------------------

func TestSaveBytesExactly(t *testing.T) {
	h := newHarness(t)
	big := strings.Repeat("0123456789abcdef", maxRaw/16)
	for i, c := range []string{"a\r\nb\r\n", "\xef\xbb\xbfwith BOM\n", "", "a\x00b\x00", "\xff\xfe\x00", "no newline", big} {
		name := fmt.Sprintf("f%d", i)
		expectSaved(t, h.put(name, c, ifNone()), 201, c)
		if h.read(name) != c {
			t.Fatalf("%d: content differs after create", i)
		}
		// And replacing it with each other one.
		next := "x" + c
		if len(next) > maxRaw {
			next = c[1:]
		}
		expectSaved(t, h.put(name, next, ifMatch(c)), 200, next)
		if h.read(name) != next {
			t.Fatalf("%d: content differs after replace", i)
		}
		w := h.get("/raw", "root", "proj", "path", name)
		if w.Body.String() != next || w.Header().Get("Etag") != `"`+sum(next)+`"` {
			t.Fatalf("%d: /raw disagrees", i)
		}
	}
	// Over the limit by one byte.
	expectError(t, h.put("over", big+"x", ifNone()), 413, "too_large")
	// Kinds come from the body.
	if st := decode[statBody](t, h.put("k.png", "\x89PNG\r\n\x1a\nxx", ifNone())); st.Kind != "image" {
		t.Fatal(st.Kind)
	}
	if st := decode[statBody](t, h.put("k.bin", "a\x00", ifNone())); st.Kind != "binary" {
		t.Fatal(st.Kind)
	}
	h.noTemps()
}

func TestSaveKeepsModeAndXattrs(t *testing.T) {
	h := newHarness(t)
	p := h.file("a.sh", "old")
	if err := os.Chmod(p, 0o754); err != nil {
		t.Fatal(err)
	}
	if err := unix.Setxattr(p, "com.example.test", []byte("kept"), 0); err != nil {
		t.Skip("no extended attributes here:", err)
	}
	unix.Setxattr(p, "com.example.empty", nil, 0)
	expectSaved(t, h.put("a.sh", "new", ifMatch("old")), 200, "new")
	fi, _ := os.Stat(p)
	if fi.Mode().Perm() != 0o754 {
		t.Fatalf("mode %v", fi.Mode())
	}
	buf := make([]byte, 64)
	n, err := unix.Getxattr(p, "com.example.test", buf)
	if err != nil || string(buf[:n]) != "kept" {
		t.Fatalf("xattr: %v %q", err, buf[:n])
	}
	if _, err := unix.Getxattr(p, "com.example.empty", nil); err != nil {
		t.Fatalf("empty xattr: %v", err)
	}

	// New files: 0644 less the umask.
	old := syscall.Umask(0o027)
	defer syscall.Umask(old)
	expectSaved(t, h.put("n.txt", "x", ifNone()), 201, "x")
	if fi, _ := os.Stat(filepath.Join(h.root, "n.txt")); fi.Mode().Perm() != 0o640 {
		t.Fatalf("new file mode %v", fi.Mode())
	}
	h.noTemps()
}

func TestSaveHardLink(t *testing.T) {
	h := newHarness(t)
	p := h.file("a.txt", "old")
	if err := os.Link(p, filepath.Join(h.root, "b.txt")); err != nil {
		t.Fatal(err)
	}
	expectSaved(t, h.put("a.txt", "new", ifMatch("old")), 200, "new")
	if h.read("a.txt") != "new" || h.read("b.txt") != "old" {
		t.Fatalf("a %q b %q", h.read("a.txt"), h.read("b.txt"))
	}
}

func TestSaveRepeat(t *testing.T) {
	h := newHarness(t)
	h.file("a.txt", "old")
	first := expectSaved(t, h.put("a.txt", "new", ifMatch("old")), 200, "new")
	ino := inode(t, filepath.Join(h.root, "a.txt"))
	// The answer was lost; the app sends the same request again.
	again := expectSaved(t, h.put("a.txt", "new", ifMatch("old")), 200, "new")
	if inode(t, filepath.Join(h.root, "a.txt")) != ino || again.Version != first.Version {
		t.Fatal("written again")
	}
	expectSaved(t, h.put("n.txt", "made", ifNone()), 201, "made")
	expectSaved(t, h.put("n.txt", "made", ifNone()), 200, "made")
}

func TestSaveVersionNotFromCache(t *testing.T) {
	for _, clock := range clocks {
		t.Run(clock.name, func(t *testing.T) {
			h := newHarness(t)
			clock.set(h)
			p := h.file("a.txt", "aaa")
			if st := decode[statBody](t, h.get("/stat", "root", "proj", "path", "a.txt")); st.Version != sum("aaa") {
				t.Fatal(st.Version)
			}
			st := expectSaved(t, h.put("a.txt", "bbb", ifMatch("aaa")), 200, "bbb")
			if got := decode[statBody](t, h.get("/stat", "root", "proj", "path", "a.txt")); got.Version != st.Version {
				t.Fatalf("stat after save: %s", got.Version)
			}
			// Same size, mtime put back: the cache must still not answer.
			fi, _ := os.Stat(p)
			overwrite(t, p, "ccc")
			os.Chtimes(p, fi.ModTime(), fi.ModTime())
			if got := decode[statBody](t, h.get("/stat", "root", "proj", "path", "a.txt")); got.Version != sum("ccc") {
				t.Fatalf("stale version from the cache: %s", got.Version)
			}
			expectChanged(t, h.put("a.txt", "ddd", ifMatch("bbb")), sum("ccc"))
		})
	}
}

// TestVersionCache: a version is kept only once the file's times are old
// enough that any later write changes them.
func TestVersionCache(t *testing.T) {
	h := newHarness(t)
	h.file("a.txt", "aaa")
	kept := func() int {
		if st := decode[statBody](t, h.get("/stat", "root", "proj", "path", "a.txt")); st.Version != sum("aaa") {
			t.Fatal(st.Version)
		}
		return len(h.s.hashes.m)
	}
	now := time.Now()
	h.s.now = func() time.Time { return now }
	if n := kept(); n != 0 {
		t.Fatal("kept the version of a file written just now")
	}
	now = now.Add(time.Minute)
	if n := kept(); n != 1 {
		t.Fatalf("%d versions kept of a file written a minute ago", n)
	}

	at := time.Unix(1_000_000, 0)
	for _, c := range []struct {
		mtime, ctime time.Duration
		want         bool
	}{
		{-time.Hour, -time.Hour, true},
		{-clockStep, -time.Hour, false},
		{-time.Hour, -clockStep, false},
		{-clockStep - 1, -clockStep - 1, true},
		{time.Hour, -time.Hour, false},
	} {
		k := fileKey{mtime: at.Add(c.mtime).UnixNano(), ctime: at.Add(c.ctime).UnixNano()}
		if got := k.settled(at); got != c.want {
			t.Errorf("mtime %v, ctime %v: settled %v", c.mtime, c.ctime, got)
		}
	}
}

// --- links ----------------------------------------------------------------------

func TestSaveSymlinks(t *testing.T) {
	h := newHarness(t)
	outDir := filepath.Join(filepath.Dir(h.root), "outside")
	writeFile(t, filepath.Join(outDir, "secret.txt"), "old")
	h.file("sub/real.txt", "old")
	h.file("top.txt", "old")
	h.symlink("sub/real.txt", "last")
	h.symlink("last", "chain")
	h.symlink("sub", "mid")
	h.symlink("../top.txt", "sub/up")
	h.symlink(filepath.Join(h.root, "top.txt"), "abs-in")
	h.symlink(filepath.Join(outDir, "secret.txt"), "abs-out")
	h.symlink("../outside/secret.txt", "rel-out")
	h.symlink("../outside", "dir-out")
	h.symlink("nowhere", "dangling")
	h.symlink("nodir/x", "dangling-dir")
	h.symlink("loop2", "loop1")
	h.symlink("loop1", "loop2")
	h.symlink(".", "dot")
	h.symlink("..", "sub/dotdot")

	isLink := func(rel string) {
		t.Helper()
		if fi, err := os.Lstat(filepath.Join(h.root, rel)); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
			t.Fatalf("%s is no longer a link", rel)
		}
	}
	content := "old"
	for _, p := range []string{"last", "chain", "mid/real.txt", "sub/dotdot/sub/real.txt"} {
		expectSaved(t, h.put(p, p, ifMatch(content)), 200, p)
		content = p
		if h.read("sub/real.txt") != p {
			t.Fatalf("%s: target not replaced", p)
		}
	}
	isLink("last")
	isLink("chain")
	isLink("mid")
	expectSaved(t, h.put("sub/up", "up", ifMatch("old")), 200, "up")
	if h.read("top.txt") != "up" {
		t.Fatal("sub/up")
	}
	isLink("sub/up")
	// A new file through a link to a folder.
	expectSaved(t, h.put("mid/n.txt", "n", ifNone()), 201, "n")
	if h.read("sub/n.txt") != "n" {
		t.Fatal("mid/n.txt")
	}
	expectSaved(t, h.put("dot/n2.txt", "n", ifNone()), 201, "n")
	if h.read("n2.txt") != "n" {
		t.Fatal("dot/n2.txt")
	}

	for _, p := range []string{"abs-in", "abs-out", "rel-out", "dir-out/secret.txt", "loop1", "dir-out/new.txt"} {
		expectError(t, h.put(p, "x", ifMatch("old")), 404, "not_found")
		expectError(t, h.put(p, "x", ifNone()), 404, "not_found")
	}
	expectError(t, h.put("dot", "x", ifNone()), 409, "wrong_type")
	// A link to nothing is something.
	for _, p := range []string{"dangling", "dangling-dir"} {
		expectChanged(t, h.put(p, "x", ifNone()), "")
		expectError(t, h.put(p, "x", ifMatch("old")), 404, "not_found")
		isLink(p)
	}
	for _, p := range []string{"nowhere", "nodir"} {
		if _, err := os.Lstat(filepath.Join(h.root, p)); err == nil {
			t.Fatalf("%s made through a dangling link", p)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(outDir, "secret.txt")); string(b) != "old" {
		t.Fatal("outside file changed")
	}
	if _, err := os.Lstat(filepath.Join(outDir, "new.txt")); err == nil {
		t.Fatal("file made outside")
	}
	h.noTemps()
}

// TestSaveSwapRace swaps folders and files for links that leave the root,
// relative and absolute, while saves run. Whatever answer comes, nothing
// outside may change, and each link must stay a link. Files are swapped
// with RENAME_SWAP, which never deletes, so the saves' own results stay
// checkable.
func TestSaveSwapRace(t *testing.T) {
	h := newHarness(t)
	outDir := filepath.Join(filepath.Dir(h.root), "outside")
	outFile := filepath.Join(outDir, "f.txt")
	writeFile(t, outFile, "v0")
	outIno := inode(t, outFile)
	paths := []string{"d/f.txt", "g/f.txt", "e/f.txt", "e/h.txt"}
	for _, p := range paths {
		h.file(p, "v0")
	}
	h.symlink("../outside", "d.alt")
	h.symlink(outDir, "g.alt")
	h.symlink("../../outside/f.txt", "e/f.txt.alt")
	h.symlink(outFile, "e/h.txt.alt")
	swap := func(a string) {
		p := filepath.Join(h.root, a)
		if err := swapNames(unix.AT_FDCWD, p, p+".alt"); err != nil {
			t.Error(err)
		}
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			name := []string{"d", "g", "e/f.txt", "e/h.txt"}[i%4]
			swap(name)
			time.Sleep(time.Duration(200+i%5*100) * time.Microsecond)
			swap(name)
			time.Sleep(200 * time.Microsecond)
		}
	}()

	// The outside file always has the content the inside one is expected
	// to have, so a save that escaped would match and replace it.
	cur := map[string]string{}
	for _, p := range paths {
		cur[p] = "v0"
	}
	codes := map[int]int{}
	for i := 1; i <= 60; i++ {
		for _, p := range paths {
			body := fmt.Sprintf("v%d-%s", i, p)
			want := cur[p]
			if err := os.WriteFile(outFile, []byte(want), 0o644); err != nil {
				t.Fatal(err)
			}
			w := h.put(p, body, ifMatch(want))
			codes[w.Code]++
			switch w.Code {
			case 200:
				cur[p] = body
			case 404, 412:
			default:
				close(stop)
				wg.Wait()
				t.Fatalf("%s: %d %s\n%s", p, w.Code, w.Body.String(), h.logs.String())
			}
			if b, _ := os.ReadFile(outFile); string(b) != want {
				t.Fatalf("outside file changed to %q", b)
			}
			if inode(t, outFile) != outIno {
				t.Fatal("outside file replaced")
			}
		}
	}
	close(stop)
	wg.Wait()
	if codes[200] == 0 {
		t.Fatalf("no save went through: %v", codes)
	}
	t.Logf("answers: %v", codes)
	if entries, _ := os.ReadDir(outDir); len(entries) != 1 {
		t.Fatalf("outside: %v", entries)
	}
	for _, p := range paths[:2] {
		if got := h.read(p); got != cur[p] {
			t.Errorf("%s holds %q, want %q", p, got, cur[p])
		}
	}
	for _, l := range []string{"d.alt", "g.alt"} {
		if fi, err := os.Lstat(filepath.Join(h.root, l)); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
			t.Errorf("%s is no longer a link", l)
		}
	}
	// Where the file itself is swapped, undoing a swap can meet the next
	// one of the loop above: no rename can be made to depend on what is at
	// the name. Names may end up exchanged then, and a temporary one left,
	// but nothing may be gone.
	entries, err := os.ReadDir(filepath.Join(h.root, "e"))
	if err != nil {
		t.Fatal(err)
	}
	links, held := 0, map[string]bool{}
	for _, e := range entries {
		if e.Type()&fs.ModeSymlink != 0 {
			links++
			continue
		}
		held[h.read("e/"+e.Name())] = true
	}
	if links != 2 || !held[cur[paths[2]]] || !held[cur[paths[3]]] {
		t.Errorf("e holds %d links and %v, want 2 links, %q and %q", links, held, cur[paths[2]], cur[paths[3]])
	}
}

// exFAT, as on many external disks, can neither swap names, nor rename
// exclusively, nor link, and its inode numbers change with the content.
func TestSaveOnExFAT(t *testing.T) {
	if testing.Short() {
		t.Skip("makes a disk image")
	}
	h := newHarness(t)
	image := filepath.Join(t.TempDir(), "x.dmg")
	if out, err := exec.Command("hdiutil", "create", "-size", "8m", "-fs", "ExFAT", "-volname", "idetest", image).CombinedOutput(); err != nil {
		t.Skipf("no exFAT image: %v %s", err, out)
	}
	if out, err := exec.Command("hdiutil", "attach", "-nobrowse", "-mountpoint", h.root, image).CombinedOutput(); err != nil {
		t.Skipf("cannot mount: %v %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("hdiutil", "detach", "-force", h.root).Run() })

	expectSaved(t, h.put("a.txt", "one", ifNone()), 201, "one")
	expectChanged(t, h.put("a.txt", "two", ifNone()), sum("one"))
	expectSaved(t, h.put("a.txt", "two", ifMatch("one")), 200, "two")
	expectChanged(t, h.put("a.txt", "three", ifMatch("one")), sum("two"))
	if got := h.read("a.txt"); got != "two" {
		t.Fatalf("a.txt holds %q", got)
	}
	h.noTemps()

	// Someone takes the name at the last moment, and a save that fails.
	h.s.saveHook = func(step string) error {
		if step == "commit" {
			h.file("b.txt", "theirs")
		}
		return nil
	}
	expectChanged(t, h.put("b.txt", "mine", ifNone()), sum("theirs"))
	h.s.saveHook = func(step string) error {
		if step == "written" {
			return unix.ENOSPC
		}
		return nil
	}
	expectError(t, h.put("a.txt", "four", ifMatch("two")), 507, "disk_full")
	expectError(t, h.put("c.txt", "four", ifNone()), 507, "disk_full")
	h.noTemps()
	if h.read("a.txt") != "two" || h.read("b.txt") != "theirs" {
		t.Fatal("a failed save changed a file")
	}
}

// --- races, timeouts and breaking off --------------------------------------------

func TestSaveConcurrent(t *testing.T) {
	for round := range 20 {
		h := newHarness(t)
		h.file("a.txt", "old")
		bodies := []string{"one", "two"}
		if round%2 == 1 {
			bodies = []string{"same", "same"}
		}
		codes := make([]int, 2)
		var wg sync.WaitGroup
		for i := range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				codes[i] = h.put("a.txt", bodies[i], ifMatch("old")).Code
			}()
		}
		wg.Wait()
		got := h.read("a.txt")
		if bodies[0] == bodies[1] {
			if codes[0] != 200 || codes[1] != 200 || got != "same" {
				t.Fatalf("same content: %v %q", codes, got)
			}
		} else {
			won := -1
			for i, c := range codes {
				if c == 200 {
					won = i
				}
			}
			if won < 0 || codes[1-won] != 412 || got != bodies[won] {
				t.Fatalf("codes %v, content %q", codes, got)
			}
		}
		h.noTemps()
	}
}

// TestSaveChangedBeforeRename changes the file after the late check:
// before the identity check ("checked"), and after it, right before the
// rename ("commit"). On every kind of clock, and on a volume that cannot
// swap names too.
func TestSaveChangedBeforeRename(t *testing.T) {
	for _, clock := range clocks {
		for _, volume := range []string{"swap", "no swap"} {
			for _, step := range []string{"checked", "commit"} {
				for _, how := range []string{"in place, same size", "replaced", "removed", "link", "folder moved"} {
					t.Run(clock.name+"/"+volume+"/"+step+"/"+how, func(t *testing.T) {
						h := newHarness(t)
						clock.set(h)
						if volume == "no swap" {
							noSwap(h)
						}
						changeBeforeRename(t, h, step, how)
					})
				}
			}
		}
	}
}

func changeBeforeRename(t *testing.T, h *harness, step, how string) {
	p := h.file("d/a.txt", "old")
	outDir := filepath.Join(filepath.Dir(h.root), "outside")
	writeFile(t, filepath.Join(outDir, "a.txt"), "old")
	want, status := sum("xyz"), 412
	h.s.saveHook = func(s string) error {
		if s != step {
			return nil
		}
		switch how {
		case "in place, same size":
			overwrite(t, p, "xyz")
		case "replaced":
			writeFile(t, p+".x", "xyz")
			os.Rename(p+".x", p)
		case "removed":
			os.Remove(p)
			want = ""
		case "link":
			os.Remove(p)
			h.file("d/b.txt", "old")
			os.Symlink("b.txt", p)
			want = ""
		case "folder moved":
			// The save holds the folder: it goes on there, inside the
			// root, not through the new link.
			os.Rename(filepath.Join(h.root, "d"), filepath.Join(h.root, "d2"))
			os.Symlink("../outside", filepath.Join(h.root, "d"))
			status = 200
		}
		return nil
	}
	w := h.put("d/a.txt", "new", ifMatch("old"))
	if status == 200 {
		expectSaved(t, w, 200, "new")
		if h.read("d2/a.txt") != "new" {
			t.Fatal("not saved in the moved folder")
		}
	} else {
		expectChanged(t, w, want)
	}
	if b, _ := os.ReadFile(filepath.Join(outDir, "a.txt")); string(b) != "old" {
		t.Fatal("outside changed")
	}
	if how == "link" {
		if fi, _ := os.Lstat(p); fi.Mode()&fs.ModeSymlink == 0 || h.read("d/b.txt") != "old" {
			t.Fatal("link replaced")
		}
	}
	if (how == "replaced" || how == "in place, same size") && h.read("d/a.txt") != "xyz" {
		t.Fatal("their change replaced")
	}
	h.noTemps()
}

// TestSaveBigFileChangedAtLastStep changes one byte of a file as large as
// a save may be, with times that say nothing.
func TestSaveBigFileChangedAtLastStep(t *testing.T) {
	h := newHarness(t)
	clocks[1].set(h)
	content := strings.Repeat("a", maxRaw)
	p := h.file("a.txt", content)
	changed := content[:maxRaw-1] + "b"
	hookOnce(h, "commit", func() {
		f, _ := os.OpenFile(p, os.O_WRONLY, 0)
		f.WriteAt([]byte("b"), maxRaw-1)
		f.Close()
	})
	expectChanged(t, h.put("a.txt", "new", ifMatch(content)), sum(changed))
	expectSaved(t, h.put("a.txt", "new", ifMatch(changed)), 200, "new")
	h.noTemps()
}

// TestSaveModeChangedAtLastStep changes only the mode after the late
// check: the save starts over and keeps the new mode.
func TestSaveModeChangedAtLastStep(t *testing.T) {
	for _, clock := range clocks {
		for _, volume := range []string{"swap", "no swap"} {
			for _, step := range []string{"checked", "commit"} {
				t.Run(clock.name+"/"+volume+"/"+step, func(t *testing.T) {
					h := newHarness(t)
					clock.set(h)
					if volume == "no swap" {
						noSwap(h)
					}
					p := h.file("a.txt", "old")
					hookOnce(h, step, func() { os.Chmod(p, 0o600) })
					expectSaved(t, h.put("a.txt", "new", ifMatch("old")), 200, "new")
					if fi, _ := os.Stat(p); h.read("a.txt") != "new" || fi.Mode().Perm() != 0o600 {
						t.Fatalf("mode %v, content %q", fi.Mode(), h.read("a.txt"))
					}
					h.noTemps()
				})
			}
		}
	}
}

// TestSaveUndone is what can go wrong once the names are swapped.
func TestSaveUndone(t *testing.T) {
	// The file that came out cannot be read: it goes back.
	h := newHarness(t)
	p := h.file("a.txt", "old")
	h.s.saveHook = func(step string) error {
		if step == "swapped" {
			return unix.EIO
		}
		return nil
	}
	expectError(t, h.put("a.txt", "new", ifMatch("old")), 500, "internal")
	if h.read("a.txt") != "old" {
		t.Fatal("a file that could not be read was replaced")
	}
	h.noTemps()

	// It was changed, and someone writes into the new file before that is
	// undone: the first change is back, the second is kept beside it.
	h.s.saveHook = func(step string) error {
		switch step {
		case "commit":
			overwrite(t, p, "xyz")
		case "swapped":
			overwrite(t, p, "abc")
		}
		return nil
	}
	expectChanged(t, h.put("a.txt", "new", ifMatch("old")), sum("xyz"))
	left := h.temps()
	if h.read("a.txt") != "xyz" || len(left) != 1 {
		t.Fatalf("holds %q, temporary files %v", h.read("a.txt"), left)
	}
	if b, _ := os.ReadFile(left[0]); string(b) != "abc" {
		t.Fatalf("kept %q", b)
	}
	os.Remove(left[0])

	// It was changed, and the swap back fails: both are kept.
	h.file("a.txt", "old")
	swaps := 0
	h.s.swap = func(dfd int, a, b string) error {
		if swaps++; swaps > 1 {
			return unix.EIO
		}
		return swapNames(dfd, a, b)
	}
	h.s.saveHook = func(step string) error {
		if step == "commit" {
			overwrite(t, p, "xyz")
		}
		return nil
	}
	expectError(t, h.put("a.txt", "new", ifMatch("old")), 504, "unknown")
	left = h.temps()
	if h.read("a.txt") != "new" || len(left) != 1 {
		t.Fatalf("holds %q, temporary files %v", h.read("a.txt"), left)
	}
	if b, _ := os.ReadFile(left[0]); string(b) != "xyz" {
		t.Fatalf("their change is gone: %q", b)
	}
}

// TestSaveChangedWhileWriting changes the file while the new content is
// written: the fresh hash catches it.
func TestSaveChangedWhileWriting(t *testing.T) {
	h := newHarness(t)
	p := h.file("a.txt", "old")
	h.s.saveHook = func(step string) error {
		if step == "written" {
			os.WriteFile(p, []byte("other"), 0o644)
		}
		return nil
	}
	expectChanged(t, h.put("a.txt", "new", ifMatch("old")), sum("other"))
	// Someone else wrote exactly this body meanwhile: done, nothing to do.
	h.s.saveHook = func(step string) error {
		if step == "written" {
			os.WriteFile(p, []byte("new"), 0o644)
		}
		return nil
	}
	expectSaved(t, h.put("a.txt", "new", ifMatch("other")), 200, "new")
	h.noTemps()
}

// TestSaveCreateRace makes a file appear before the exclusive step.
func TestSaveCreateRace(t *testing.T) {
	for _, what := range []string{"file", "same", "dangling link"} {
		h := newHarness(t)
		p := filepath.Join(h.root, "n.txt")
		h.s.saveHook = func(step string) error {
			if step == "commit" {
				switch what {
				case "file":
					writeFile(t, p, "theirs")
				case "same":
					writeFile(t, p, "mine")
				case "dangling link":
					os.Symlink("nowhere", p)
				}
			}
			return nil
		}
		w := h.put("n.txt", "mine", ifNone())
		switch what {
		case "file":
			expectChanged(t, w, sum("theirs"))
			if h.read("n.txt") != "theirs" {
				t.Fatal("overwritten")
			}
		case "same":
			expectSaved(t, w, 200, "mine")
		case "dangling link":
			expectChanged(t, w, "")
			if fi, _ := os.Lstat(p); fi.Mode()&fs.ModeSymlink == 0 {
				t.Fatal("link replaced")
			}
		}
		h.noTemps()
	}
}

// hookOnce runs fn the first time a save reaches step, so a save that
// starts over meets what fn left.
func hookOnce(h *harness, step string, fn func()) {
	var once sync.Once
	h.s.saveHook = func(s string) error {
		if s == step {
			once.Do(fn)
		}
		return nil
	}
}

// TestSavePathMoved changes where the path leads while the new content is
// written: its folder leaves the root, or a link in it is pointed at
// another folder. The save starts over and answers for where the path
// leads now; the place it led before is left alone.
func TestSavePathMoved(t *testing.T) {
	for _, c := range []struct {
		name, path string
		hdr        http.Header
		move       string // "out" or "link"
		other      string // b/f.txt
		status     int
	}{
		{"replace, folder out", "a/f.txt", ifMatch("old"), "out", "", 404},
		{"replace, link, other content", "l/f.txt", ifMatch("old"), "link", "other", 412},
		{"replace, link, same content", "l/f.txt", ifMatch("old"), "link", "old", 200},
		{"create, folder out", "a/n.txt", ifNone(), "out", "", 404},
		{"create, link", "l/n.txt", ifNone(), "link", "", 201},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			outDir := filepath.Join(filepath.Dir(h.root), "outside")
			os.MkdirAll(outDir, 0o755)
			h.file("a/f.txt", "old")
			h.file("b/f.txt", c.other)
			h.symlink("a", "l")
			hookOnce(h, "written", func() {
				if c.move == "out" {
					os.Rename(filepath.Join(h.root, "a"), filepath.Join(outDir, "a"))
				} else {
					os.Remove(filepath.Join(h.root, "l"))
					os.Symlink("b", filepath.Join(h.root, "l"))
				}
			})
			w := h.put(c.path, "new", c.hdr)
			switch c.status {
			case 404:
				expectError(t, w, 404, "not_found")
			case 412:
				expectChanged(t, w, sum(c.other))
			default:
				expectSaved(t, w, c.status, "new")
			}
			// Where the path led before is untouched.
			old := filepath.Join(h.root, "a")
			if c.move == "out" {
				old = filepath.Join(outDir, "a")
			}
			if b, _ := os.ReadFile(filepath.Join(old, "f.txt")); string(b) != "old" {
				t.Fatalf("a/f.txt changed to %q", b)
			}
			if _, err := os.Lstat(filepath.Join(old, "n.txt")); err == nil {
				t.Fatal("a/n.txt made")
			}
			if c.move == "link" {
				want := c.other
				if c.status == 200 {
					want = "new"
				}
				if h.read("b/f.txt") != want {
					t.Fatalf("b/f.txt holds %q", h.read("b/f.txt"))
				}
				if c.status == 201 && h.read("b/n.txt") != "new" {
					t.Fatal("b/n.txt not made")
				}
			}
			h.noTemps()
		})
	}
}

// TestSaveSameBodyElsewhere writes the body into the file and moves it
// away from its name while the save runs: the content matches, but the
// path holds something else, so the answer is not 200.
func TestSaveSameBodyElsewhere(t *testing.T) {
	h := newHarness(t)
	p := h.file("a.txt", "old")
	hookOnce(h, "written", func() {
		os.WriteFile(p, []byte("new"), 0o644)
		os.Rename(p, p+".moved")
		writeFile(t, p, "other")
	})
	expectChanged(t, h.put("a.txt", "new", ifMatch("old")), sum("other"))
	if h.read("a.txt") != "other" {
		t.Fatal("replaced")
	}
	h.noTemps()
}

// TestSaveModeChangedWhileWriting changes the file's mode, not its
// content, after the new file took the old mode: the save starts over
// with the new mode instead of undoing it.
func TestSaveModeChangedWhileWriting(t *testing.T) {
	for _, clock := range clocks {
		for _, c := range []struct {
			mode    os.FileMode
			content string // written along with the mode, if any
		}{{0o400, ""}, {0o600, ""}, {0o600, "other"}} {
			t.Run(fmt.Sprintf("%s/%o %q", clock.name, c.mode, c.content), func(t *testing.T) {
				h := newHarness(t)
				clock.set(h)
				p := h.file("a.txt", "old")
				t.Cleanup(func() { os.Chmod(p, 0o644) })
				hookOnce(h, "written", func() {
					if c.content != "" {
						os.WriteFile(p, []byte(c.content), 0)
					}
					os.Chmod(p, c.mode)
				})
				w := h.put("a.txt", "new", ifMatch("old"))
				want := "new"
				switch {
				case c.content != "":
					expectChanged(t, w, sum(c.content))
					want = c.content
				case c.mode&0o200 == 0:
					expectError(t, w, 403, "forbidden")
					want = "old"
				default:
					expectSaved(t, w, 200, "new")
				}
				if h.read("a.txt") != want {
					t.Fatalf("holds %q, want %q", h.read("a.txt"), want)
				}
				if fi, _ := os.Stat(p); fi.Mode().Perm() != c.mode {
					t.Fatalf("mode %v, want %v", fi.Mode().Perm(), c.mode)
				}
				h.noTemps()
			})
		}
	}
}

// block makes the save stop at step until release is closed, and tells
// when it got there.
func block(h *harness, step string) (reached chan struct{}, release chan struct{}) {
	reached, release = make(chan struct{}), make(chan struct{})
	var once sync.Once
	h.s.saveHook = func(s string) error {
		if s == step {
			once.Do(func() { close(reached) })
			<-release
		}
		return nil
	}
	h.t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	return reached, release
}

func TestSaveTimeoutBeforeLastStep(t *testing.T) {
	for _, step := range []string{"written", "checked"} {
		h := newHarness(t)
		h.s.opTimeout = 200 * time.Millisecond
		h.file("a.txt", "old")
		_, release := block(h, step)
		w := h.put("a.txt", "new", ifMatch("old"))
		expectError(t, w, 403, "forbidden")
		if !strings.Contains(decode[errBody](t, w).Message, "nothing was changed") {
			t.Fatal(w.Body.String())
		}
		close(release)
		h.eventuallyNoTemps()
		time.Sleep(50 * time.Millisecond)
		if h.read("a.txt") != "old" {
			t.Fatal("renamed after the request gave up")
		}
	}
	// A new file too.
	h := newHarness(t)
	h.s.opTimeout = 200 * time.Millisecond
	_, release := block(h, "written")
	expectError(t, h.put("n.txt", "new", ifNone()), 403, "forbidden")
	close(release)
	h.eventuallyNoTemps()
	if _, err := os.Lstat(filepath.Join(h.root, "n.txt")); err == nil {
		t.Fatal("made after the request gave up")
	}
}

func TestSaveTimeoutAtLastStep(t *testing.T) {
	for _, create := range []bool{false, true} {
		h := newHarness(t)
		h.s.opTimeout = 200 * time.Millisecond
		h.file("a.txt", "old")
		_, release := block(h, "commit")
		p, hdr := "a.txt", ifMatch("old")
		if create {
			p, hdr = "n.txt", ifNone()
		}
		expectError(t, h.put(p, "new", hdr), 504, "unknown")
		close(release)
		// It may or may not happen; here it does, once the disk answers.
		waitUntil(t, "the late rename", func() bool {
			b, _ := os.ReadFile(filepath.Join(h.root, p))
			return string(b) == "new"
		})
		h.eventuallyNoTemps()
	}
}

func TestSaveCancelled(t *testing.T) {
	for _, step := range []string{"written", "checked"} {
		h := newHarness(t)
		h.file("a.txt", "old")
		reached, release := block(h, step)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan *httptest.ResponseRecorder)
		go func() { done <- h.putCtx(ctx, "a.txt", "new", ifMatch("old")) }()
		<-reached
		cancel()
		select {
		case w := <-done:
			if w.Code != 499 {
				t.Fatalf("cancelled: %d", w.Code)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("cancelled request still waiting")
		}
		close(release)
		h.eventuallyNoTemps()
		time.Sleep(50 * time.Millisecond)
		if h.read("a.txt") != "old" {
			t.Fatal("written after the request broke off")
		}
		// And the file is not left locked. (The hook lets everything
		// through now; the abandoned save may still be reading it.)
		expectSaved(t, h.put("a.txt", "new", ifMatch("old")), 200, "new")
	}
}

// --- the body over a real connection -----------------------------------------------

// rawPut sends a PUT over a real connection, with the body as given, and
// returns the answer. closeWrite ends the sending side after the body.
func rawPut(t *testing.T, srv *httptest.Server, headers, body string, closeWrite bool) *http.Response {
	t.Helper()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintf(conn, "PUT %s/file?root=proj&path=a.txt HTTP/1.1\r\nHost: x\r\nCookie: %s\r\nX-IDE-Client: 1\r\n%s\r\n%s",
		prefix, goodCookie, headers, body)
	if closeWrite {
		conn.(*net.TCPConn).CloseWrite()
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestSaveBody(t *testing.T) {
	h := newHarness(t)
	h.file("a.txt", "old")
	h.s.bodyIdle = 300 * time.Millisecond
	srv := httptest.NewServer(h.s)
	defer srv.Close()
	im := `If-Match: "` + sum("old") + "\"\r\n"

	resp := rawPut(t, srv, im+"Content-Length: 100\r\n", "short", true)
	if resp.StatusCode != 400 {
		t.Fatalf("short body: %d", resp.StatusCode)
	}
	start := time.Now()
	resp = rawPut(t, srv, im+"Content-Length: 100\r\n", "stalls", false)
	if resp.StatusCode != 400 || time.Since(start) > 5*time.Second {
		t.Fatalf("stalled body: %d after %v", resp.StatusCode, time.Since(start))
	}
	resp = rawPut(t, srv, im+"Transfer-Encoding: chunked\r\n", "3\r\nnew\r\n0\r\n\r\n", false)
	if resp.StatusCode != 411 {
		t.Fatalf("chunked: %d", resp.StatusCode)
	}
	resp = rawPut(t, srv, im, "", false)
	if resp.StatusCode != 411 {
		t.Fatalf("no length: %d", resp.StatusCode)
	}
	resp = rawPut(t, srv, im+"Content-Length: 3\r\n", "new", false)
	if resp.StatusCode != 200 {
		t.Fatalf("whole body: %d", resp.StatusCode)
	}
	if h.read("a.txt") != "new" {
		t.Fatal("not saved")
	}
	resp = rawPut(t, srv, `If-Match: "`+sum("new")+"\"\r\nContent-Length: 5\r\nOrigin: https://evil.example\r\n", "never", false)
	if resp.StatusCode != 403 || h.read("a.txt") != "new" {
		t.Fatalf("origin: %d", resp.StatusCode)
	}
	h.noTemps()
}

// --- the rest of the service ---------------------------------------------------------

func TestSaveLogs(t *testing.T) {
	h := newHarness(t)
	h.file("SECRETNAME.txt", "old")
	h.put("SECRETNAME.txt", "SECRETCONTENT", ifMatch("old"))
	h.put("SECRETNAME.txt", "SECRETCONTENT2", ifMatch("old"))
	logs := h.logs.String()
	for _, bad := range []string{"SECRET", sum("old")} {
		if strings.Contains(logs, bad) {
			t.Errorf("log has %q:\n%s", bad, logs)
		}
	}
	for _, want := range []string{"PUT /file 200 ", "PUT /file 412 "} {
		if !strings.Contains(logs, want) {
			t.Errorf("log lacks %q:\n%s", want, logs)
		}
	}
}

func TestSaveNewFileFound(t *testing.T) {
	h := newHarness(t)
	h.needRg()
	h.file("one.txt", "")
	// Time stands still: only the save can make the list old.
	now := time.Unix(1_000_000, 0)
	h.s.search.now = func() time.Time { return now }
	decode[findBody](t, h.get("/find", "root", "proj", "q", "one"))
	expectSaved(t, h.put("brandnew.txt", "x", ifNone()), 201, "x")
	waitUntil(t, "the new file in /find", func() bool {
		return contains(decode[findBody](t, h.get("/find", "root", "proj", "q", "brandnew")).paths(), "brandnew.txt")
	})
	// Replacing a file does not list the root again.
	h.s.search.mu.Lock()
	e := h.s.search.lists[listKey{root: h.root}]
	built := e.cur.built
	stale := e.stale
	h.s.search.mu.Unlock()
	if stale {
		t.Fatal("still stale")
	}
	expectSaved(t, h.put("brandnew.txt", "y", ifMatch("x")), 200, "y")
	decode[findBody](t, h.get("/find", "root", "proj", "q", "brandnew"))
	time.Sleep(100 * time.Millisecond)
	h.s.search.mu.Lock()
	defer h.s.search.mu.Unlock()
	if e := h.s.search.lists[listKey{root: h.root}]; e.stale || e.building != nil || e.cur.built != built {
		t.Fatal("a replaced file made the root list again")
	}
}

func TestFsRunOpCommit(t *testing.T) {
	h := newHarness(t)
	h.s.opTimeout = 100 * time.Millisecond
	// Finished its last step just as the request gave up: the answer is
	// the result, not "unknown".
	release := make(chan struct{})
	v, err := fsRunOp(h.s, context.Background(), "r", func(op *fsOp) (int, error) {
		if !op.commit() {
			return 0, errors.New("abandoned")
		}
		<-release
		return 7, nil
	}, nil)
	if !errors.Is(err, errUnknown) {
		t.Fatalf("%v %v", v, err)
	}
	close(release)
	// Gave up before the work committed: commit refuses.
	refused := make(chan bool, 1)
	_, err = fsRunOp(h.s, context.Background(), "r", func(op *fsOp) (int, error) {
		<-op.gone
		refused <- !op.commit()
		return 0, nil
	}, nil)
	if !errors.Is(err, errStuck) || !<-refused {
		t.Fatalf("%v", err)
	}
}
