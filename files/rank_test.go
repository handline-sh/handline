package files

import (
	"container/heap"
	"context"
	"fmt"
	"math/rand"
	"os"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode"
)

// listOf makes a complete list from paths, as a build would.
func listOf(paths []string) *fileList {
	b := newListBuilder(len(paths) + 1)
	for _, p := range paths {
		b.add([]byte(p))
	}
	now := time.Now()
	return b.finish(now, now)
}

// rankFiles ranks paths with rankList.
func rankFiles(files []string, q string, limit int) ([]string, bool) {
	l := listOf(files)
	out, more, err := rankList(context.Background(), l, 0, l.len(), 0, q, limit)
	if err != nil {
		panic(err)
	}
	return out, more
}

// --- the ranker before rank.go, as the reference ---------------------------

type scored struct {
	path  string
	score int
}

type scoreHeap []scored

func (h scoreHeap) Len() int           { return len(h) }
func (h scoreHeap) Less(i, j int) bool { return betterScored(h[j], h[i]) }
func (h scoreHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *scoreHeap) Push(x any)        { *h = append(*h, x.(scored)) }
func (h *scoreHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

func betterScored(a, b scored) bool {
	if a.score != b.score {
		return a.score > b.score
	}
	if len(a.path) != len(b.path) {
		return len(a.path) < len(b.path)
	}
	return a.path < b.path
}

func referenceRank(files []string, q string, limit int) ([]string, bool) {
	query := []rune(strings.ToLower(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, q)))
	if len(query) == 0 {
		return []string{}, false
	}
	h := &scoreHeap{}
	matched := 0
	var buf []rune
	var prev, cur []int
	for _, p := range files {
		lower := strings.ToLower(p)
		if !isSubsequence(query, lower) {
			continue
		}
		matched++
		buf = append(buf[:0], []rune(lower)...)
		if cap(prev) < len(buf) {
			prev, cur = make([]int, len(buf)), make([]int, len(buf))
		}
		s := fuzzyScore(query, buf, prev[:len(buf)], cur[:len(buf)])
		item := scored{p, s}
		if h.Len() < limit {
			heap.Push(h, item)
		} else if betterScored(item, (*h)[0]) {
			(*h)[0] = item
			heap.Fix(h, 0)
		}
	}
	out := make([]string, h.Len())
	for i := len(out) - 1; i >= 0; i-- {
		out[i] = heap.Pop(h).(scored).path
	}
	return out, matched > limit
}

// randomTree makes paths with shared folders, mixed case, separators and,
// when unicode is set, some names that are not ASCII.
func randomTree(r *rand.Rand, n int, unicode bool) []string {
	parts := []string{"src", "Host", "app", "lib", "docs", "start", "Main", "test_data", "x-y", "a.b", "readme", "StartUp", "srv"}
	if unicode {
		parts = append(parts, "中文", "檔案", "Ärger", "café", "\u212a") // Kelvin sign lowers to k
	}
	var dirs []string
	for i := 0; i < n/8+1; i++ {
		var d []string
		for k := r.Intn(5); k > 0; k-- {
			d = append(d, parts[r.Intn(len(parts))])
		}
		dirs = append(dirs, strings.Join(d, "/"))
	}
	seen := map[string]bool{}
	var out []string
	for len(out) < n {
		name := parts[r.Intn(len(parts))] + []string{"", ".go", ".sh", ".md", "_test.go", ".Swift"}[r.Intn(6)]
		p := name
		if d := dirs[r.Intn(len(dirs))]; d != "" {
			p = d + "/" + name
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// Without junk folders, rankList ranks exactly as the old one-path-at-a-
// time ranker did.
func TestRankMatchesReference(t *testing.T) {
	r := rand.New(rand.NewSource(11))
	queries := []string{"s", "st", "start", "srcmain", "HOST start", "readme.md", "x-y", "tdata", "zz", "中文", "檔", "k", "ärg", "é", "a.b/s"}
	for round := 0; round < 30; round++ {
		files := randomTree(r, 200+r.Intn(3000), round%2 == 1)
		qs := append([]string{"sss", "aaaa", "startstart", "srcsrcsrcs", "tdtatestdatamd"}, queries...)
		// Long queries with gaps and repeated letters: random
		// subsequences of some of the paths.
		for k := 0; k < 6; k++ {
			p := []rune(files[r.Intn(len(files))])
			var q []rune
			for _, c := range p {
				if r.Intn(3) > 0 {
					q = append(q, c)
				}
			}
			if len(q) > 0 {
				qs = append(qs, string(q))
			}
		}
		for _, q := range qs {
			for _, limit := range []int{1, 7, 50} {
				want, wantMore := referenceRank(files, q, limit)
				got, gotMore := rankFiles(files, q, limit)
				if strings.Join(got, "\n") != strings.Join(want, "\n") || gotMore != wantMore {
					t.Fatalf("q %q limit %d:\n got %v %v\nwant %v %v", q, limit, got, gotMore, want, wantMore)
				}
			}
		}
	}
}

func TestRankJunkLast(t *testing.T) {
	files := []string{
		"node_modules/react/readme.md", "app/build/readme.md", "Pods/X/readme.md", "docs/old/readme-2019.md",
		"a/.venv/lib/readme.md", "x/DerivedData/readme.md", "src/target/readme.md", "src/targets/readme.md",
		"py/__pycache__/readme.md", "web/dist/readme.md", ".build/readme.md", "venv/readme.md",
	}
	got, _ := rankFiles(files, "readme.md", 20)
	if got[0] != "src/targets/readme.md" || got[1] != "docs/old/readme-2019.md" {
		t.Fatalf("own files first: %v", got)
	}
	if len(got) != len(files) {
		t.Fatalf("junk hidden: %v", got)
	}
	// Inside a junk folder, below it nothing is junk.
	l := listOf(files)
	lo, hi := l.dirRange("node_modules")
	out, _, _ := rankList(context.Background(), l, lo, hi, len("node_modules/"), "readme", 5)
	if len(out) != 1 || out[0] != "node_modules/react/readme.md" {
		t.Fatalf("%v", out)
	}
}

func dirsOf(files []string, q string, limit int) ([]string, bool) {
	l := listOf(files)
	out, more, err := rankDirs(context.Background(), l, 0, l.len(), 0, q, limit)
	if err != nil {
		panic(err)
	}
	return out, more
}

func TestRankDirsAncestorsAndDedup(t *testing.T) {
	files := []string{
		"app/Sources/Views/Home.swift",
		"app/Sources/App.swift",
		"docs/readme.md",
	}
	got, more := dirsOf(files, "sources", 10)
	if more || len(got) != 2 || got[0] != "app/Sources" || got[1] != "app/Sources/Views" {
		t.Fatalf("sources: %v %v", got, more)
	}
	// Every ancestor folder of a listed file's folder is a candidate,
	// including folders that hold only subfolders.
	got, _ = dirsOf(files, "app", 10)
	want := []string{"app", "app/Sources", "app/Sources/Views"}
	if len(got) != len(want) {
		t.Fatalf("ancestors: %v", got)
	}
	for i, w := range want {
		if got[i] != w {
			t.Fatalf("ancestors: %v, want %v", got, want)
		}
	}
	// Several files in one folder list that folder once.
	got, _ = dirsOf([]string{"app/Sources/a.swift", "app/Sources/b.swift", "app/Sources/Views/c.swift"}, "sources", 10)
	n := 0
	for _, p := range got {
		if p == "app/Sources" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("dedup: %v", got)
	}
	// File names are not matched.
	if got, _ = dirsOf(files, "Home.swift", 10); len(got) != 0 {
		t.Fatalf("matched a file name: %v", got)
	}
}

func TestRankDirsScoring(t *testing.T) {
	files := []string{
		"app/Sources/Views/a.swift",
		"application/x/a.swift",
		"app/y/a.swift",
		"other/app/z/a.swift",
		"src/application/x/a.swift",
	}
	// Case and spaces are ignored; scattered matches on the folder path.
	got, _ := dirsOf(files, "SRC vw", 10)
	if len(got) != 1 || got[0] != "app/Sources/Views" {
		t.Fatalf("fuzzy: %v", got)
	}
	// An exact folder name beats a prefix; a deeper path loses to a
	// shallower one.
	got, _ = dirsOf(files, "app", 10)
	if len(got) < 4 || got[0] != "app" {
		t.Fatalf("exact/prefix: %v", got)
	}
	idx := func(p string) int {
		for i, q := range got {
			if q == p {
				return i
			}
		}
		return -1
	}
	if i, j := idx("application"), idx("src/application"); i < 0 || j < 0 || i > j {
		t.Fatalf("depth: %v", got)
	}
}

func TestRankDirsJunkLast(t *testing.T) {
	files := []string{
		"src/pkg/a.swift",
		"node_modules/pkg/a.swift",
		"build/pkg/a.swift",
		"web/dist/pkg/a.swift",
	}
	got, _ := dirsOf(files, "pkg", 10)
	if len(got) != 4 || got[0] != "src/pkg" {
		t.Fatalf("junk: %v", got)
	}
}

func TestRankDirsStripAndLimit(t *testing.T) {
	files := []string{
		"app/Sources/a.swift",
		"app/Other/b.swift",
		"other/app/c.swift",
	}
	l := listOf(files)
	lo, hi := l.dirRange("app")
	strip := len("app/")
	// The searched folder itself is not a candidate, and its name is not
	// matched.
	got, _, err := rankDirs(context.Background(), l, lo, hi, strip, "app", 10)
	if err != nil || len(got) != 0 {
		t.Fatalf("strip excluded: %v %v", got, err)
	}
	got, _, err = rankDirs(context.Background(), l, lo, hi, strip, "sources", 10)
	if err != nil || len(got) != 1 || got[0] != "app/Sources" {
		t.Fatalf("strip: %v %v", got, err)
	}
	// limit and more.
	got, more := dirsOf([]string{"a1/x/f.txt", "a2/y/f.txt", "a3/z/f.txt", "a4/w/f.txt"}, "a", 2)
	if len(got) != 2 || !more {
		t.Fatalf("limit: %v %v", got, more)
	}
	got, more = dirsOf([]string{"a1/x/f.txt"}, "a1", 5)
	if len(got) != 2 || more {
		t.Fatalf("under limit: %v %v", got, more)
	}
	if got, more = dirsOf(files, "zzz", 10); len(got) != 0 || more {
		t.Fatalf("no match: %v %v", got, more)
	}
}

func TestRankDirsCancelled(t *testing.T) {
	l := listOf([]string{"a/b/c.txt", "d/e.txt"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := rankDirs(ctx, l, 0, l.len(), 0, "a", 10); err == nil {
		t.Fatal("not cancelled")
	}
}

func TestDirRange(t *testing.T) {
	files := []string{"a/x", "a/b/y", "ab/z", "a.b/w", "top", "a/b/c/d", "b/a/x"}
	l := listOf(files)
	for sub, want := range map[string]string{
		"":    "a.b/w a/b/c/d a/b/y a/x ab/z b/a/x top",
		"a":   "a/b/c/d a/b/y a/x",
		"a/b": "a/b/c/d a/b/y",
		"ab":  "ab/z",
		"b/a": "b/a/x",
		"zz":  "",
	} {
		lo, hi := l.dirRange(sub)
		var got []string
		for i := lo; i < hi; i++ {
			got = append(got, l.path(i))
		}
		sortStrings(got)
		if strings.Join(got, " ") != want {
			t.Errorf("%q: %v", sub, got)
		}
	}
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func TestPartialList(t *testing.T) {
	b := newListBuilder(100_000)
	if s := b.snapshot(); s.len() != 0 || !s.truncated {
		t.Fatal("empty snapshot")
	}
	for i := 0; i < 10_000; i++ {
		b.add([]byte(fmt.Sprintf("d%d/f%d.txt", i%37, i)))
	}
	s := b.snapshot()
	if s.len() != 8192 || !s.truncated || s.sorted {
		t.Fatalf("snapshot of %d", s.len())
	}
	out, more, err := rankList(context.Background(), s, 0, s.len(), 0, "f9.txt", 3)
	if err != nil || len(out) != 3 || out[0] != "d9/f9.txt" || !more {
		t.Fatalf("%v %v %v", out, more, err)
	}
	// The builder goes on while the snapshot is read.
	for i := 10_000; i < 20_000; i++ {
		b.add([]byte(fmt.Sprintf("d%d/f%d.txt", i%37, i)))
	}
	if s.path(8191) != "d14/f8191.txt" {
		t.Fatal(s.path(8191))
	}
	if b.add([]byte("x")) && b.l.len() != 20_001 {
		t.Fatal("add")
	}
	l := b.finish(time.Now(), time.Now())
	if l.len() != 20_001 || !l.sorted {
		t.Fatal(l.len())
	}
	small := newListBuilder(3)
	for _, p := range []string{"a", "b", "c", "d"} {
		small.add([]byte(p))
	}
	if l := small.finish(time.Now(), time.Now()); l.len() != 3 || !l.truncated {
		t.Fatalf("cap: %d %v", l.len(), l.truncated)
	}
}

func TestRankCancelled(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	l := listOf(randomTree(r, 50_000, false))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := rankList(ctx, l, 0, l.len(), 0, "s", 10); err == nil {
		t.Fatal("not cancelled")
	}
}

// syntheticTree is shaped like /Volumes/Work: most files deep in a
// few big trees.
func syntheticTree(n int) []string {
	r := rand.New(rand.NewSource(5))
	words := []string{"improvise", "work", "src", "components", "node_modules", "lib", "dist", "test", "assets", "images",
		"models", "data", "utils", "core", "app", "server", "client", "docs", "build", "packages", "vendor", "internal"}
	out := make([]string, 0, n)
	var dir string
	for len(out) < n {
		if r.Intn(12) == 0 || dir == "" {
			var d []string
			for k := 2 + r.Intn(7); k > 0; k-- {
				d = append(d, words[r.Intn(len(words))]+fmt.Sprint(r.Intn(40)))
			}
			dir = "improvise/work/" + strings.Join(d, "/")
		}
		out = append(out, fmt.Sprintf("%s/file_%d%s", dir, r.Intn(100000), []string{".js", ".ts", ".json", ".md", ".png", ".go"}[r.Intn(6)]))
	}
	return out
}

func BenchmarkRank(b *testing.B) {
	// RANK_PATHS names a file of NUL-separated paths (rg --files --null)
	// to measure a real tree instead of a made-up one.
	files := syntheticTree(782_000)
	if name := os.Getenv("RANK_PATHS"); name != "" {
		data, err := os.ReadFile(name)
		if err != nil {
			b.Fatal(err)
		}
		files = files[:0]
		for _, p := range strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00") {
			files = append(files, strings.TrimPrefix(p, "./"))
		}
	}
	l := listOf(files)
	files = nil
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	b.Logf("list of %d files in %d folders: about %d MB (%d bytes a file); Go heap in use %d MB",
		l.len(), len(l.dirs), l.bytes()>>20, l.bytes()/l.len(), ms.HeapInuse>>20)
	for _, q := range []string{"a", "index", "file_123.js", "improvisework", "readme", "srcutilsfile", "comp/lib/te.ts", "中文"} {
		b.Run(q, func(b *testing.B) {
			// CPU time too: on a busy machine the wall time says more
			// about the other work than about this.
			before := cpuTime()
			for i := 0; i < b.N; i++ {
				rankList(context.Background(), l, 0, l.len(), 0, q, 50)
			}
			b.ReportMetric(float64((cpuTime()-before).Microseconds())/1000/float64(b.N), "cpu-ms/op")
		})
	}
}

func cpuTime() time.Duration {
	var ru syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}
