package files

import (
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// How handline runs the service: the folders from its config, asked for on
// every look; no session check and no client header (its gate has
// decided); and log lines that name no folder.
func TestFoldersFromCaller(t *testing.T) {
	dir := t.TempDir()
	dir, _ = filepath.EvalSymlinks(dir)
	a, b := filepath.Join(dir, "alpha"), filepath.Join(dir, "beta")
	os.Mkdir(a, 0o755)
	os.Mkdir(b, 0o755)
	var mu sync.Mutex
	folders := []string{a}
	logs := &syncBuffer{}
	s := newServer(Config{
		Auth: Trusted{},
		Folders: func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string{}, folders...)
		},
		Logger: log.New(logs, "", 0),
	})
	get := func(target string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, prefix+target, nil))
		return w
	}
	type roots struct{ Roots []rootEntry }
	if w := get("/roots"); w.Code != 200 {
		t.Fatalf("no client header, no cookie: %d %s", w.Code, w.Body.String())
	}
	r := decode[roots](t, get("/roots"))
	alpha := "alpha-" + pathHash(a, 8)
	if len(r.Roots) != 1 || r.Roots[0].Path != a || r.Roots[0].ID != alpha {
		t.Fatalf("%+v", r)
	}
	mu.Lock()
	folders = []string{a, b, "relative"}
	mu.Unlock()
	r = decode[roots](t, get("/roots"))
	if len(r.Roots) != 2 || r.Roots[1].ID != "beta-"+pathHash(b, 8) {
		t.Fatalf("after a change: %+v", r)
	}
	// Outside the folders is not found.
	os.WriteFile(filepath.Join(dir, "secret.txt"), []byte("x"), 0o600)
	os.Symlink("../secret.txt", filepath.Join(a, "out"))
	expectError(t, get("/stat?root="+alpha+"&path=../secret.txt"), 400, "bad_request")
	expectError(t, get("/raw?root="+alpha+"&path=out"), 404, "not_found")
	// A folder that cannot be read is left out, and the log says so
	// without naming it.
	os.Chmod(b, 0)
	defer os.Chmod(b, 0o755)
	r = decode[roots](t, get("/roots"))
	if len(r.Roots) != 1 {
		t.Skipf("the folder was readable anyway (root?): %+v", r)
	}
	if l := logs.String(); !strings.Contains(l, "a folder is not readable") || strings.Contains(l, "beta") || strings.Contains(l, dir) {
		t.Errorf("log %q", l)
	}
	// An empty list: no folders at all.
	mu.Lock()
	folders = []string{}
	mu.Unlock()
	if r := decode[roots](t, get("/roots")); len(r.Roots) != 0 {
		t.Errorf("%+v", r)
	}
	expectError(t, get("/list?root="+alpha+"&path="), 404, "not_found")
}

// A folder's id depends on its own path only: two folders with the same
// name keep their ids whatever else is shared, so removing one never
// hands its id, and the app's drafts under it, to the other.
func TestFolderIDsFollowThePath(t *testing.T) {
	var mu sync.Mutex
	folders := []string{"/a/src", "/b/src"}
	s := newServer(Config{
		Auth: Trusted{},
		Folders: func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string{}, folders...)
		},
		Logger: log.New(&syncBuffer{}, "", 0),
	})
	ids := func() map[string]string {
		out := map[string]string{}
		for _, e := range s.roots.list() {
			out[e.Path] = e.ID
		}
		return out
	}
	first := ids()
	if first["/a/src"] == first["/b/src"] || first["/a/src"] == "src" || first["/b/src"] == "src" ||
		!strings.HasPrefix(first["/a/src"], "src-") || !strings.HasPrefix(first["/b/src"], "src-") {
		t.Fatalf("ids %v", first)
	}
	for _, change := range [][]string{{"/b/src"}, {"/b/src", "/a/src"}, {"/c/x", "/a/src"}} {
		mu.Lock()
		folders = change
		mu.Unlock()
		for p, id := range ids() {
			if want, ok := first[p]; ok && id != want {
				t.Errorf("folders %v: %s is %q, was %q", change, p, id, want)
			}
		}
	}
	// The roots file of tn-files keeps the ids drafts were saved under:
	// the first of a name has it plain.
	if got := assignIDs([]rootEntry{{Name: "src", Path: "/a/src"}, {Name: "src", Path: "/b/src"}}); got[0].ID != "src" || got[1].ID != "src-"+pathHash("/b/src", 4) {
		t.Errorf("roots file ids: %+v", got)
	}
}

// A root whose look takes long (macOS asking on the Mac) is left out of
// /roots after a short wait, with "pending"; asking again while it is
// stuck starts no other look; and once it answers it is back.
func TestRootsDoNotWaitForASlowRoot(t *testing.T) {
	dir := t.TempDir()
	dir, _ = filepath.EvalSymlinks(dir)
	a, b := filepath.Join(dir, "alpha"), filepath.Join(dir, "beta")
	os.Mkdir(a, 0o755)
	os.Mkdir(b, 0o755)
	s := newServer(Config{
		Auth:    Trusted{},
		Folders: func() []string { return []string{a, b} },
		Logger:  log.New(&syncBuffer{}, "", 0),
	})
	s.rootTimeout = 200 * time.Millisecond
	release := make(chan struct{})
	var looks atomic.Int32
	s.readable = func(d string) error {
		if d == b {
			looks.Add(1)
			<-release
		}
		return checkReadable(d)
	}
	type rootsBody struct {
		Roots        []rootEntry
		Pending      bool
		PendingRoots []string
	}
	get := func() (rootsBody, time.Duration) {
		t.Helper()
		start := time.Now()
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, prefix+"/roots", nil))
		return decode[rootsBody](t, w), time.Since(start)
	}
	for range 10 {
		r, took := get()
		if len(r.Roots) != 1 || r.Roots[0].Path != a || !r.Pending || took > 2*time.Second {
			t.Fatalf("while stuck: %+v after %v", r, took)
		}
	}
	if n := looks.Load(); n != 1 {
		t.Errorf("%d looks at the stuck root at once", n)
	}
	close(release)
	if r, _ := get(); len(r.Roots) != 2 || r.Pending {
		t.Errorf("after the answer: %+v", r)
	}
	// That answer came in time: none is kept for the next request.
	s.checksMu.Lock()
	kept := s.checks[b]
	s.checksMu.Unlock()
	if kept != nil {
		t.Fatal("an answer that came in time was kept")
	}
	// Waiting for the root's gate counts against the same short wait.
	g := s.gate(b)
	for range opsPerRoot {
		g <- struct{}{}
	}
	r, took := get()
	if len(r.Roots) != 1 || !r.Pending || took > 2*time.Second {
		t.Errorf("gate full: %+v after %v", r, took)
	}
	// The app tells a root that is only slow from one no longer shared.
	if want := s.roots.list()[1].ID; len(r.PendingRoots) != 1 || r.PendingRoots[0] != want {
		t.Errorf("pendingRoots %v, want %s", r.PendingRoots, want)
	}
	for range opsPerRoot {
		<-g
	}
	waitUntil(t, "the root back", func() bool { r, _ := get(); return len(r.Roots) == 2 && !r.Pending })
}

// A root that always answers after rootTimeout (a sleeping disk, a
// network volume) is not pending forever: the answer that came after the
// request stopped waiting is used by the next one, once; a folder that
// stops being readable is noticed by the request after; an old answer is
// not used; and nothing is kept for a root no longer configured.
func TestRootsUseALateAnswer(t *testing.T) {
	dir := t.TempDir()
	dir, _ = filepath.EvalSymlinks(dir)
	a, b := filepath.Join(dir, "alpha"), filepath.Join(dir, "beta")
	os.Mkdir(a, 0o755)
	os.Mkdir(b, 0o755)
	var mu sync.Mutex
	folders := []string{a, b}
	s := newServer(Config{
		Auth: Trusted{},
		Folders: func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string{}, folders...)
		},
		Logger: log.New(&syncBuffer{}, "", 0),
	})
	s.rootTimeout = 50 * time.Millisecond
	var revoked atomic.Bool
	var looks atomic.Int32
	s.readable = func(d string) error {
		if d == b {
			looks.Add(1)
			time.Sleep(150 * time.Millisecond)
			if revoked.Load() {
				return os.ErrPermission
			}
		}
		return checkReadable(d)
	}
	type rootsBody struct {
		Roots   []rootEntry
		Pending bool
	}
	get := func() rootsBody {
		t.Helper()
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, prefix+"/roots", nil))
		return decode[rootsBody](t, w)
	}
	kept := func() *rootCheck {
		s.checksMu.Lock()
		defer s.checksMu.Unlock()
		return s.checks[b]
	}
	answered := func() {
		t.Helper()
		waitUntil(t, "the look's answer", func() bool { c := kept(); return c != nil && c.finished() })
	}
	if r := get(); len(r.Roots) != 1 || !r.Pending {
		t.Fatalf("first: %+v", r)
	}
	// The app asks again a few seconds later, each time: the slow root is
	// there every time, from the answer of the look before.
	for i := range 3 {
		answered()
		if r := get(); len(r.Roots) != 2 || r.Pending {
			t.Fatalf("ask %d: %+v", i, r)
		}
	}
	// Taken away: the answer kept from before still says readable, once;
	// the look it started says otherwise, and that counts next.
	answered()
	revoked.Store(true)
	if r := get(); len(r.Roots) != 2 {
		t.Fatalf("the kept answer: %+v", r)
	}
	answered()
	if r := get(); len(r.Roots) != 1 || r.Pending {
		t.Fatalf("revoked: %+v", r)
	}
	revoked.Store(false)
	// An answer older than lateAnswerFor is not used: a new look, and
	// pending until it answers.
	answered()
	s.lateAnswerFor = 0
	if r := get(); len(r.Roots) != 1 || !r.Pending {
		t.Fatalf("old answer used: %+v", r)
	}
	s.lateAnswerFor = lateAnswerFor
	// Removed while a look runs: its answer is not kept.
	mu.Lock()
	folders = []string{a}
	mu.Unlock()
	n := looks.Load()
	time.Sleep(300 * time.Millisecond)
	if c := kept(); c != nil {
		t.Errorf("kept an answer for a removed root")
	}
	// Removed after its answer was kept: dropped at the next /roots.
	mu.Lock()
	folders = []string{a, b}
	mu.Unlock()
	get()
	answered()
	mu.Lock()
	folders = []string{a}
	mu.Unlock()
	get()
	if c := kept(); c != nil {
		t.Errorf("kept an answer for a root removed since")
	}
	if looks.Load() <= n {
		t.Errorf("no new look after the root came back")
	}
}

// What the caller knows is pending (handline: macOS asking about a guarded
// folder inside a root) makes /roots say so, with every readable root
// still listed and without waiting; once it is not, the field goes.
func TestRootsPendingFromCaller(t *testing.T) {
	dir := t.TempDir()
	dir, _ = filepath.EvalSymlinks(dir)
	a, b := filepath.Join(dir, "alpha"), filepath.Join(dir, "beta")
	os.Mkdir(a, 0o755)
	os.Mkdir(b, 0o755)
	var asking atomic.Bool
	asking.Store(true)
	s := newServer(Config{
		Auth:    Trusted{},
		Folders: func() []string { return []string{a, b} },
		Pending: asking.Load,
		Logger:  log.New(&syncBuffer{}, "", 0),
	})
	type rootsBody struct {
		Roots   []rootEntry
		Pending bool
	}
	get := func() rootsBody {
		t.Helper()
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, prefix+"/roots", nil))
		return decode[rootsBody](t, w)
	}
	if r := get(); len(r.Roots) != 2 || !r.Pending {
		t.Errorf("while asking: %+v", r)
	}
	asking.Store(false)
	if r := get(); len(r.Roots) != 2 || r.Pending {
		t.Errorf("answered: %+v", r)
	}
}

// Two paths whose hashes share their first 32 bits still get ids of
// their own, whatever else is shared.
func TestFolderIDsOfCollidingPaths(t *testing.T) {
	a, b := rootEntry{Name: "project", Path: "/tmp/13880/project"}, rootEntry{Name: "project", Path: "/tmp/55778/project"}
	if pathHash(a.Path, 4) != pathHash(b.Path, 4) {
		t.Fatal("the paths no longer collide: find others")
	}
	both, alone := pathIDs([]rootEntry{a, b}), pathIDs([]rootEntry{b})
	if both[0].ID == both[1].ID || both[1].ID != alone[0].ID {
		t.Errorf("together %s and %s, alone %s", both[0].ID, both[1].ID, alone[0].ID)
	}
}
