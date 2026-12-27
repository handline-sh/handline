package files

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"
)

type findBody struct {
	Results []struct {
		Path string `json:"path"`
	} `json:"results"`
	Truncated bool `json:"truncated"`
}

func (b findBody) paths() []string {
	var out []string
	for _, r := range b.Results {
		out = append(out, r.Path)
	}
	return out
}

type grepBody struct {
	Matches []struct {
		Path   string   `json:"path"`
		Line   int      `json:"line"`
		Text   string   `json:"text"`
		Ranges [][2]int `json:"ranges"`
	} `json:"matches"`
	Truncated bool `json:"truncated"`
}

func (b grepBody) paths() []string {
	var out []string
	for _, m := range b.Matches {
		out = append(out, m.Path)
	}
	return out
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// gitTree is a small project with ignored files, a .git folder, hidden
// files, odd names and links out of the root.
func gitTree(h *harness) {
	h.file(".gitignore", "ignored/\n*.log\n")
	h.file(".git/config", "needle in git\n")
	h.file(".git/HEAD", "ref\n")
	h.file("ignored/x.txt", "needle ignored\n")
	h.file("debug.log", "needle log\n")
	h.file(".hidden/conf.txt", "needle hidden\n")
	h.file("src/main.go", "package main // needle\n")
	h.file("host/start.sh", "#!/bin/bash\necho needle\n")
	h.file("-rf", "needle dash\n")
	h.file("--pre=sh/x.txt", "needle odd dir\n")
	h.file("new\nline.txt", "needle newline\n")
	h.file("中文/檔案.txt", "needle 中文\n")
	outside := filepath.Join(filepath.Dir(h.root), "outside")
	writeFile(h.t, filepath.Join(outside, "secret.txt"), "needle secret\n")
	h.symlink(outside, "out-link")
	h.symlink(filepath.Join(outside, "secret.txt"), "out-file")
}

func TestFind(t *testing.T) {
	h := newHarness(t)
	h.needRg()
	gitTree(h)
	h.file("hoststart/other.txt", "")
	h.file("a/b/c/start.sh.bak", "")

	b := decode[findBody](t, h.get("/find", "root", "proj", "q", "start"))
	got := b.paths()
	if len(got) == 0 || got[0] != "host/start.sh" {
		t.Fatalf("start: %v", got)
	}
	b = decode[findBody](t, h.get("/find", "root", "proj", "q", "hstsh"))
	if !contains(b.paths(), "host/start.sh") {
		t.Fatalf("fuzzy: %v", b.paths())
	}
	b = decode[findBody](t, h.get("/find", "root", "proj", "q", "START.SH"))
	if len(b.Results) == 0 || b.Results[0].Path != "host/start.sh" {
		t.Fatalf("case-insensitive: %v", b.paths())
	}
	// .gitignore and .git are skipped, other hidden files are not, links
	// are not followed.
	for q, want := range map[string]bool{
		"x.txt": false, "debug.log": false, "config": false, "HEAD": false,
		"conf.txt": true, "-rf": true, "檔案": true, "line.txt": true, ".gitignore": true,
		"secret": false,
	} {
		b := decode[findBody](t, h.get("/find", "root", "proj", "q", q))
		found := false
		for _, p := range b.paths() {
			if strings.Contains(p, strings.TrimPrefix(q, ".")) && !strings.HasPrefix(p, "--pre=sh") {
				found = true
			}
		}
		if found != want {
			t.Errorf("find %q: %v, want found=%v", q, b.paths(), want)
		}
	}
	b = decode[findBody](t, h.get("/find", "root", "proj", "q", "x.txt"))
	if contains(b.paths(), "ignored/x.txt") || !contains(b.paths(), "--pre=sh/x.txt") {
		t.Errorf("x.txt: %v", b.paths())
	}

	b = decode[findBody](t, h.get("/find", "root", "proj", "q", "t", "limit", "2"))
	if len(b.Results) != 2 || !b.Truncated {
		t.Fatalf("limit: %+v", b)
	}
	for _, bad := range []string{"0", "201", "x", ""} {
		expectError(t, h.get("/find", "root", "proj", "q", "t", "limit", bad), 400, "bad_request")
	}
	expectError(t, h.get("/find", "root", "proj"), 400, "bad_request")
	expectError(t, h.get("/find", "root", "nope", "q", "x"), 404, "not_found")
}

func TestFindDirs(t *testing.T) {
	h := newHarness(t)
	h.needRg()
	h.file(".gitignore", "ignored/\n")
	h.file(".git/config", "")
	h.file("ignored/secret/file.txt", "")
	h.file("app/Sources/App.swift", "")
	h.file("app/Sources/Views/Home.swift", "")
	h.file("app/Tests/AppTests.swift", "")
	h.file("docs/guide/intro.md", "")
	h.file("node_modules/pkg/index.js", "")
	h.file("src/own/pkg/index.js", "")
	h.file("swap/inner.txt", "")
	outside := filepath.Join(filepath.Dir(h.root), "outside")
	writeFile(t, filepath.Join(outside, "secret.txt"), "")
	h.symlink(outside, "out-link")

	// Root search finds folders and their ancestors, not files.
	b := decode[findBody](t, h.get("/find-dirs", "root", "proj", "q", "views"))
	if got := strings.Join(b.paths(), ","); got != "app/Sources/Views" {
		t.Fatalf("views: %q", got)
	}
	b = decode[findBody](t, h.get("/find-dirs", "root", "proj", "q", "sources"))
	if got := b.paths(); len(got) != 2 || got[0] != "app/Sources" || got[1] != "app/Sources/Views" {
		t.Fatalf("sources: %v", got)
	}
	b = decode[findBody](t, h.get("/find-dirs", "root", "proj", "q", "app"))
	got := b.paths()
	if len(got) != 4 || got[0] != "app" {
		t.Fatalf("app: %v", got)
	}
	for _, want := range []string{"app", "app/Sources", "app/Sources/Views", "app/Tests"} {
		if !contains(got, want) {
			t.Errorf("missing folder %q in %v", want, got)
		}
	}
	for _, q := range []string{"Home", "Home.swift", "intro.md"} {
		if b := decode[findBody](t, h.get("/find-dirs", "root", "proj", "q", q)); len(b.Results) != 0 {
			t.Errorf("%s returned files: %v", q, b.paths())
		}
	}
	for _, q := range []string{"ignored", "git", "out"} {
		if b := decode[findBody](t, h.get("/find-dirs", "root", "proj", "q", q)); len(b.Results) != 0 {
			t.Errorf("%s should be skipped: %v", q, b.paths())
		}
	}
	// Junk folders come after the project's own.
	b = decode[findBody](t, h.get("/find-dirs", "root", "proj", "q", "pkg"))
	if got := b.paths(); len(got) != 2 || got[0] != "src/own/pkg" || got[1] != "node_modules/pkg" {
		t.Fatalf("junk: %v", got)
	}

	// path limits it to folders below it, which are still root-relative;
	// path itself is not a result.
	b = decode[findBody](t, h.get("/find-dirs", "root", "proj", "q", "views", "path", "app"))
	if got := strings.Join(b.paths(), ","); got != "app/Sources/Views" {
		t.Fatalf("path: %q", got)
	}
	b = decode[findBody](t, h.get("/find-dirs", "root", "proj", "q", "app", "path", "app"))
	if len(b.Results) != 0 {
		t.Fatalf("path itself: %v", b.paths())
	}
	b = decode[findBody](t, h.get("/find-dirs", "root", "proj", "q", "guide", "path", "docs"))
	if got := strings.Join(b.paths(), ","); got != "docs/guide" {
		t.Fatalf("path docs: %q", got)
	}

	// limit and truncated.
	b = decode[findBody](t, h.get("/find-dirs", "root", "proj", "q", "a", "limit", "2"))
	if len(b.Results) != 2 || !b.Truncated {
		t.Fatalf("limit: %+v", b)
	}
	b = decode[findBody](t, h.get("/find-dirs", "root", "proj", "q", "sources"))
	if b.Truncated {
		t.Fatalf("not truncated: %+v", b)
	}

	// A folder in the cached list that was deleted, or swapped for a link
	// out of the root, is dropped.
	if err := os.RemoveAll(filepath.Join(h.root, "docs", "guide")); err != nil {
		t.Fatal(err)
	}
	if b := decode[findBody](t, h.get("/find-dirs", "root", "proj", "q", "guide")); len(b.Results) != 0 {
		t.Fatalf("deleted folder: %v", b.paths())
	}
	if err := os.RemoveAll(filepath.Join(h.root, "swap")); err != nil {
		t.Fatal(err)
	}
	h.symlink(outside, "swap")
	if b := decode[findBody](t, h.get("/find-dirs", "root", "proj", "q", "swap")); len(b.Results) != 0 {
		t.Fatalf("swapped folder: %v", b.paths())
	}

	// Invalid parameters.
	expectError(t, h.get("/find-dirs", "root", "proj"), 400, "bad_request")
	expectError(t, h.get("/find-dirs", "root", "nope", "q", "x"), 404, "not_found")
	expectError(t, h.get("/find-dirs", "q", "x"), 400, "bad_request")
	expectError(t, h.get("/find-dirs", "root", "proj", "q", "x", "path", "app/Sources/App.swift"), 409, "wrong_type")
	expectError(t, h.get("/find-dirs", "root", "proj", "q", "x", "path", "nope"), 404, "not_found")
	expectError(t, h.get("/find-dirs", "root", "proj", "q", "x", "path", "../x"), 400, "bad_request")
	expectError(t, h.get("/find-dirs", "root", "proj", "q", "x", "path", "/etc"), 400, "bad_request")
	for _, bad := range []string{"0", "201", "x", ""} {
		expectError(t, h.get("/find-dirs", "root", "proj", "q", "x", "limit", bad), 400, "bad_request")
	}
}

func TestFindCache(t *testing.T) {
	h := newHarness(t)
	h.needRg()
	h.file("one.txt", "")
	var mu sync.Mutex
	now := time.Unix(1_000_000, 0)
	h.s.search.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	decode[findBody](t, h.get("/find", "root", "proj", "q", "one"))
	h.file("two.txt", "")
	if b := decode[findBody](t, h.get("/find", "root", "proj", "q", "two")); len(b.Results) != 0 {
		t.Fatalf("list not reused: %v", b.paths())
	}
	// A deleted file drops out at once.
	os.Remove(filepath.Join(h.root, "one.txt"))
	if b := decode[findBody](t, h.get("/find", "root", "proj", "q", "one")); len(b.Results) != 0 {
		t.Fatalf("deleted file still found: %v", b.paths())
	}
	// Old: the old list answers at once, and a new one is built.
	advance(fileListTTL + time.Second)
	if b := decode[findBody](t, h.get("/find", "root", "proj", "q", "two")); len(b.Results) != 0 {
		t.Fatalf("stale list not used while the new one is built: %v", b.paths())
	}
	waitUntil(t, "the new list", func() bool {
		return contains(decode[findBody](t, h.get("/find", "root", "proj", "q", "two")).paths(), "two.txt")
	})
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestFindListBound(t *testing.T) {
	h := newHarness(t)
	h.needRg()
	for i := 0; i < 20; i++ {
		h.file("f"+strconv.Itoa(i)+".txt", "")
	}
	h.s.search.maxList = 5
	b := decode[findBody](t, h.get("/find", "root", "proj", "q", "txt"))
	if len(b.Results) != 5 || !b.Truncated {
		t.Fatalf("%+v", b)
	}
}

func TestRankFiles(t *testing.T) {
	files := []string{
		"docs/start.md", "host/start.sh", "src/restart.go", "a/s/t/a/r/t.txt", "host/starter/x.go", "start.sh",
	}
	got, more := rankFiles(files, "start.sh", 3)
	if strings.Join(got, ",") != "start.sh,host/start.sh,host/starter/x.go" && strings.Join(got[:2], ",") != "start.sh,host/start.sh" {
		t.Fatalf("%v", got)
	}
	if more {
		t.Fatal("more")
	}
	got, _ = rankFiles(files, "start", 10)
	if got[len(got)-1] != "a/s/t/a/r/t.txt" {
		t.Fatalf("scattered match should come last: %v", got)
	}
	got, _ = rankFiles(files, "St Ar T", 10)
	if len(got) != len(files) {
		t.Fatalf("spaces: %v", got)
	}
	if got, _ := rankFiles(files, "zzz", 10); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestGrep(t *testing.T) {
	h := newHarness(t)
	h.needRg()
	gitTree(h)
	b := decode[grepBody](t, h.get("/grep", "root", "proj", "q", "needle"))
	got := b.paths()
	for _, want := range []string{".hidden/conf.txt", "src/main.go", "host/start.sh", "-rf", "--pre=sh/x.txt", "new\nline.txt", "中文/檔案.txt"} {
		if !contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	for _, bad := range []string{".git/config", "ignored/x.txt", "debug.log", "out-link/secret.txt", "out-file"} {
		if contains(got, bad) {
			t.Errorf("%q should be skipped: %q", bad, got)
		}
	}
	for _, m := range b.Matches {
		if m.Path == "host/start.sh" && (m.Line != 2 || m.Text != "echo needle" || len(m.Ranges) != 1 || m.Ranges[0] != [2]int{5, 11}) {
			t.Errorf("start.sh match: %+v", m)
		}
	}

	// path limits the folder; one starting with a dash is a path, not a
	// flag.
	b = decode[grepBody](t, h.get("/grep", "root", "proj", "q", "needle", "path", "--pre=sh"))
	if len(b.Matches) != 1 || b.Matches[0].Path != "--pre=sh/x.txt" {
		t.Fatalf("path=--pre=sh: %+v", b)
	}
	expectError(t, h.get("/grep", "root", "proj", "q", "needle", "path", "-rf"), 409, "wrong_type")
	expectError(t, h.get("/grep", "root", "proj", "q", "needle", "path", "out-link"), 404, "not_found")
	expectError(t, h.get("/grep", "root", "proj", "q", "needle", "path", "../outside"), 400, "bad_request")

	// A pattern that looks like a flag is searched for.
	h.file("flags.txt", "--files and -e here\n")
	b = decode[grepBody](t, h.get("/grep", "root", "proj", "q", "--files"))
	if len(b.Matches) != 1 || b.Matches[0].Path != "flags.txt" {
		t.Fatalf("q=--files: %+v", b)
	}

	// Smart case and regex.
	h.file("case.txt", "Hello\nhello\n")
	if b := decode[grepBody](t, h.get("/grep", "root", "proj", "q", "hello", "path", "")); countIn(b, "case.txt") != 2 {
		t.Errorf("lowercase should ignore case: %+v", b)
	}
	if b := decode[grepBody](t, h.get("/grep", "root", "proj", "q", "Hello")); countIn(b, "case.txt") != 1 {
		t.Errorf("uppercase should match case: %+v", b)
	}
	if b := decode[grepBody](t, h.get("/grep", "root", "proj", "q", "h.llo")); countIn(b, "case.txt") != 0 {
		t.Errorf("regex=0 is literal: %+v", b)
	}
	if b := decode[grepBody](t, h.get("/grep", "root", "proj", "q", "h.llo", "regex", "1")); countIn(b, "case.txt") != 2 {
		t.Errorf("regex=1: %+v", b)
	}
	for _, bad := range []string{"(", "[a-", `\p{Nope}`, "a\nb"} {
		expectError(t, h.get("/grep", "root", "proj", "q", bad, "regex", "1"), 400, "bad_request")
	}
	expectError(t, h.get("/grep", "root", "proj", "q", "x", "regex", "yes"), 400, "bad_request")
	expectError(t, h.get("/grep", "root", "proj", "q", "x", "limit", "501"), 400, "bad_request")

	// Limit.
	b = decode[grepBody](t, h.get("/grep", "root", "proj", "q", "needle", "limit", "2"))
	if len(b.Matches) != 2 || !b.Truncated {
		t.Fatalf("limit: %+v", b)
	}
	b = decode[grepBody](t, h.get("/grep", "root", "proj", "q", "nothing-matches-this"))
	if len(b.Matches) != 0 || b.Truncated || b.Matches == nil {
		t.Fatalf("no matches: %+v", b)
	}
}

func countIn(b grepBody, path string) int {
	n := 0
	for _, m := range b.Matches {
		if m.Path == path {
			n++
		}
	}
	return n
}

func TestGrepBinaryAndEncoding(t *testing.T) {
	h := newHarness(t)
	h.needRg()
	h.file("bin.dat", "needle\x00binary")
	h.file("latin.txt", "caf\xe9 needle\n")
	b := decode[grepBody](t, h.get("/grep", "root", "proj", "q", "needle"))
	if contains(b.paths(), "bin.dat") {
		t.Error("binary file searched")
	}
	if len(b.Matches) != 1 || b.Matches[0].Text != "caf� needle" || b.Matches[0].Ranges[0] != [2]int{5, 11} {
		t.Errorf("latin-1 line: %+v", b.Matches)
	}
}

func TestGrepUTF16(t *testing.T) {
	h := newHarness(t)
	h.needRg()
	h.file("u.txt", "emoji 😀 NEEDLE 中文 😀😀 NEEDLE\n")
	b := decode[grepBody](t, h.get("/grep", "root", "proj", "q", "NEEDLE"))
	if len(b.Matches) != 1 {
		t.Fatalf("%+v", b)
	}
	m := b.Matches[0]
	u := utf16.Encode([]rune(m.Text))
	if len(m.Ranges) != 2 {
		t.Fatalf("%+v", m)
	}
	for _, r := range m.Ranges {
		if got := string(utf16.Decode(u[r[0]:r[1]])); got != "NEEDLE" {
			t.Errorf("range %v is %q", r, got)
		}
	}
	if m.Ranges[0] != [2]int{9, 15} {
		t.Errorf("first range %v, want [9 15]", m.Ranges[0])
	}
	b = decode[grepBody](t, h.get("/grep", "root", "proj", "q", "中文"))
	if r := b.Matches[0].Ranges[0]; r != [2]int{16, 18} {
		t.Errorf("中文 at %v, want [16 18]", r)
	}
}

func TestCutLine(t *testing.T) {
	check := func(name string, line string, ranges [][2]int, wantText string, want [][2]int) {
		t.Helper()
		text, got := cutLine([]byte(line), ranges)
		if len(utf16.Encode([]rune(text))) > textUnits {
			t.Errorf("%s: text is %d units", name, len(utf16.Encode([]rune(text))))
		}
		if wantText != "" && text != wantText {
			t.Errorf("%s: text %q, want %q", name, text, wantText)
		}
		if len(got) != len(want) {
			t.Fatalf("%s: ranges %v, want %v", name, got, want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Errorf("%s: ranges %v, want %v", name, got, want)
			}
		}
		u := utf16.Encode([]rune(text))
		for _, r := range got {
			if r[0] < 0 || r[1] > len(u) || r[0] > r[1] {
				t.Errorf("%s: range %v outside %d units", name, r, len(u))
			}
		}
	}
	check("short", "a 😀 b", [][2]int{{7, 8}}, "a 😀 b", [][2]int{{5, 6}})

	long := strings.Repeat("x", 5000) + "NEEDLE" + strings.Repeat("y", 1000)
	text, r := cutLine([]byte(long), [][2]int{{5000, 5006}})
	if len(text) != textUnits || r[0] != [2]int{textBefore, textBefore + 6} || text[textBefore:textBefore+6] != "NEEDLE" {
		t.Fatalf("long line: %d %v", len(text), r)
	}
	text, r = cutLine([]byte(long), [][2]int{{5000, 5006}, {5900, 5906}})
	if len(text) != textUnits || len(r) != 1 {
		t.Fatalf("second match beyond the window should be dropped: %v", r)
	}
	// Near the end: the window is pulled back so it stays full.
	end := strings.Repeat("x", 5000) + "NEEDLE" + strings.Repeat("y", 10)
	text, r = cutLine([]byte(end), [][2]int{{5000, 5006}})
	if len(text) != textUnits || r[0] != [2]int{textUnits - 16, textUnits - 10} {
		t.Fatalf("match near the end: %v", r)
	}
	// Emoji everywhere: the cut never splits a surrogate pair.
	emo := strings.Repeat("😀", 400) + "NEEDLE" + strings.Repeat("😀", 400)
	b := len(strings.Repeat("😀", 400))
	text, r = cutLine([]byte(emo), [][2]int{{b, b + 6}})
	u := utf16.Encode([]rune(text))
	if len(u) > textUnits || string(utf16.Decode(u[r[0][0]:r[0][1]])) != "NEEDLE" || strings.ContainsRune(text, '�') {
		t.Fatalf("emoji line: %d units, %v", len(u), r)
	}
	// A match longer than the window is cut to it.
	huge := strings.Repeat("a", 1000)
	text, r = cutLine([]byte(huge), [][2]int{{0, 1000}})
	if len(text) != textUnits || r[0] != [2]int{0, textUnits} {
		t.Fatalf("huge match: %v", r)
	}
	// Empty matches, like ^, stay.
	check("empty match", "abc", [][2]int{{0, 0}}, "abc", [][2]int{{0, 0}})
	// Invalid bytes are one unit each.
	check("invalid", "a\xff\xfeb", [][2]int{{3, 4}}, "a��b", [][2]int{{3, 4}})
}

func TestGrepLongLine(t *testing.T) {
	h := newHarness(t)
	h.needRg()
	h.file("min.js", strings.Repeat("var a=1;", 200_000)+"NEEDLE"+strings.Repeat("b", 1000)+"\n")
	b := decode[grepBody](t, h.get("/grep", "root", "proj", "q", "NEEDLE"))
	if len(b.Matches) != 1 {
		t.Fatalf("%d matches", len(b.Matches))
	}
	m := b.Matches[0]
	if len(m.Text) != textUnits || m.Text[m.Ranges[0][0]:m.Ranges[0][1]] != "NEEDLE" {
		t.Fatalf("%q %v", m.Text, m.Ranges)
	}
}

func TestRipgrepConfigIgnored(t *testing.T) {
	h := newHarness(t)
	h.needRg()
	h.file("a.txt", "needle\n")
	cfg := filepath.Join(t.TempDir(), "rgrc")
	writeFile(t, cfg, "--this-flag-does-not-exist\n")
	t.Setenv("RIPGREP_CONFIG_PATH", cfg)
	if b := decode[grepBody](t, h.get("/grep", "root", "proj", "q", "needle")); len(b.Matches) != 1 {
		t.Fatalf("%+v", b)
	}
}

func TestBusy(t *testing.T) {
	h := newHarness(t)
	h.needRg()
	h.file("a.txt", "needle\n")
	for i := 0; i < maxSearches; i++ {
		h.s.search.slots <- struct{}{}
	}
	expectError(t, h.get("/grep", "root", "proj", "q", "needle"), 503, "busy")
	expectError(t, h.get("/find", "root", "proj", "q", "a"), 503, "busy")
	expectError(t, h.get("/find-dirs", "root", "proj", "q", "a"), 503, "busy")
	<-h.s.search.slots
	if w := h.get("/grep", "root", "proj", "q", "needle"); w.Code != 200 {
		t.Fatal(w.Code)
	}
}

// fakeRg prints one match for a.txt, notes its pid and hangs.
func fakeRg(t *testing.T) (rg, pidFile string) {
	dir := t.TempDir()
	pidFile = filepath.Join(dir, "pid")
	rg = filepath.Join(dir, "rg")
	writeFile(t, rg, `#!/bin/sh
echo $$ > "`+pidFile+`"
printf '%s\n' '{"type":"match","data":{"path":{"text":"./a.txt"},"lines":{"text":"hello\n"},"line_number":1,"submatches":[{"match":{"text":"hello"},"start":0,"end":5}]}}'
exec sleep 30
`)
	os.Chmod(rg, 0o755)
	return rg, pidFile
}

func waitGone(t *testing.T, pidFile string) {
	t.Helper()
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	deadline := time.Now().Add(5 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("rg (pid %d) still running", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestGrepCancelKillsRg(t *testing.T) {
	h := newHarness(t)
	h.file("a.txt", "hello\n")
	rg, pidFile := fakeRg(t)
	h.s.search.rg = rg
	srv := httptest.NewServer(h.s)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	r, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+prefix+"/grep?root=proj&q=hello", nil)
	r.Header.Set("X-IDE-Client", "1")
	r.Header.Set("Cookie", goodCookie)
	errc := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(r)
		if err == nil {
			resp.Body.Close()
		}
		errc <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(pidFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("rg never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-errc
	waitGone(t, pidFile)
	// The slot comes back.
	deadline = time.Now().Add(3 * time.Second)
	for len(h.s.search.slots) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("search slot not released")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestGrepTimeout(t *testing.T) {
	h := newHarness(t)
	h.file("a.txt", "hello\n")
	rg, pidFile := fakeRg(t)
	h.s.search.rg = rg
	// Long enough for the script to print even on a busy machine.
	h.s.search.timeout = 1500 * time.Millisecond
	start := time.Now()
	b := decode[grepBody](t, h.get("/grep", "root", "proj", "q", "hello"))
	if time.Since(start) > 5*time.Second {
		t.Fatal("timeout not applied")
	}
	if len(b.Matches) != 1 || b.Matches[0].Path != "a.txt" || !b.Truncated {
		t.Fatalf("should return what was found, truncated: %+v", b)
	}
	waitGone(t, pidFile)
}

func TestGrepLimitKillsRg(t *testing.T) {
	h := newHarness(t)
	h.file("a.txt", "hello\n")
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	rg := filepath.Join(dir, "rg")
	line := `{"type":"match","data":{"path":{"text":"./a.txt"},"lines":{"text":"hello\n"},"line_number":1,"submatches":[{"match":{"text":"hello"},"start":0,"end":5}]}}`
	writeFile(t, rg, "#!/bin/sh\necho $$ > \""+pidFile+"\"\nexec yes '"+line+"'\n")
	os.Chmod(rg, 0o755)
	h.s.search.rg = rg
	b := decode[grepBody](t, h.do(req{path: "/grep", query: url.Values{"root": {"proj"}, "q": {"hello"}, "limit": {"3"}}}))
	if len(b.Matches) != 3 || !b.Truncated {
		t.Fatalf("%+v", b)
	}
	waitGone(t, pidFile)
}

func TestFindListTimeout(t *testing.T) {
	h := newHarness(t)
	h.file("a.txt", "")
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	rg := filepath.Join(dir, "rg")
	writeFile(t, rg, "#!/bin/sh\necho $$ > \""+pidFile+"\"\nprintf './a.txt\\000'\nexec sleep 30\n")
	os.Chmod(rg, 0o755)
	h.s.search.rg = rg
	// Long enough for the script to print even on a busy machine.
	h.s.search.listTimeout = 1500 * time.Millisecond
	b := decode[findBody](t, h.get("/find", "root", "proj", "q", "a"))
	if len(b.Results) != 1 || b.Results[0].Path != "a.txt" || !b.Truncated {
		t.Fatalf("%+v", b)
	}
	waitGone(t, pidFile)
}

func TestNoRipgrep(t *testing.T) {
	h := newHarness(t)
	h.s.search.rg = ""
	expectError(t, h.get("/grep", "root", "proj", "q", "x"), 502, "host_error")
	expectError(t, h.get("/find", "root", "proj", "q", "x"), 502, "host_error")
	expectError(t, h.get("/find-dirs", "root", "proj", "q", "x"), 502, "host_error")
	h.s.search.rg = filepath.Join(t.TempDir(), "missing-rg")
	expectError(t, h.get("/grep", "root", "proj", "q", "x"), 502, "host_error")
	expectError(t, h.get("/find-dirs", "root", "proj", "q", "x"), 502, "host_error")
}

func TestUnreadableRootSearch(t *testing.T) {
	h := newHarness(t)
	h.needRg()
	os.Chmod(h.root, 0)
	t.Cleanup(func() { os.Chmod(h.root, 0o755) })
	expectError(t, h.get("/grep", "root", "proj", "q", "x"), 403, "forbidden")
	expectError(t, h.get("/find", "root", "proj", "q", "x"), 403, "forbidden")
	expectError(t, h.get("/find-dirs", "root", "proj", "q", "x"), 403, "forbidden")
	expectError(t, h.get("/list", "root", "proj"), 403, "forbidden")
}

func TestRankDepth(t *testing.T) {
	files := []string{"tools/x/node_modules/cmake-js/lib/import/README", "README.md", "docs/readme.txt"}
	got, _ := rankFiles(files, "readme", 3)
	if got[0] != "README.md" {
		t.Fatalf("top-level README.md should come first: %v", got)
	}
}

func TestFindPath(t *testing.T) {
	h := newHarness(t)
	h.needRg()
	h.file("host/start.sh", "")
	h.file("host/stop.sh", "")
	h.file("host/files/main.go", "")
	h.file("app/start.swift", "")
	h.file("hostile/start.txt", "")
	check := func(what string) {
		t.Helper()
		b := decode[findBody](t, h.get("/find", "root", "proj", "q", "start", "path", "host"))
		if got := strings.Join(b.paths(), ","); got != "host/start.sh" {
			t.Fatalf("%s: %v", what, b.paths())
		}
		// Only the part below path is matched: "host" is not in it.
		b = decode[findBody](t, h.get("/find", "root", "proj", "q", "hostmain", "path", "host"))
		if len(b.Results) != 0 {
			t.Fatalf("%s: matched the folder's own name: %v", what, b.paths())
		}
		b = decode[findBody](t, h.get("/find", "root", "proj", "q", "main", "path", "host/files"))
		if got := strings.Join(b.paths(), ","); got != "host/files/main.go" {
			t.Fatalf("%s: %v", what, b.paths())
		}
	}
	// The root's list is complete: its part is used.
	decode[findBody](t, h.get("/find", "root", "proj", "q", "x"))
	check("from the root's list")
	// The root's list is cut short: the folder is listed on its own.
	h.s.search.mu.Lock()
	h.s.search.lists = map[listKey]*cachedList{}
	h.s.search.mu.Unlock()
	h.s.search.maxList = 3
	b := decode[findBody](t, h.get("/find", "root", "proj", "q", "s"))
	if !b.Truncated {
		t.Fatal("not truncated")
	}
	h.s.search.maxList = 100
	check("from the folder's own list")
	h.s.search.mu.Lock()
	_, folderList := h.s.search.lists[listKey{root: h.root, sub: "host/files"}]
	h.s.search.mu.Unlock()
	if !folderList {
		t.Fatal("no list of the folder")
	}

	expectError(t, h.get("/find", "root", "proj", "q", "x", "path", "host/start.sh"), 409, "wrong_type")
	expectError(t, h.get("/find", "root", "proj", "q", "x", "path", "nope"), 404, "not_found")
	expectError(t, h.get("/find", "root", "proj", "q", "x", "path", "../x"), 400, "bad_request")
	expectError(t, h.get("/find", "root", "proj", "q", "x", "path", "/etc"), 400, "bad_request")
}

func TestFindJunkLast(t *testing.T) {
	h := newHarness(t)
	h.needRg()
	h.file("node_modules/pkg/index.js", "")
	h.file("build/index.js", "")
	h.file("src/deep/er/still/index.js.map", "")
	b := decode[findBody](t, h.get("/find", "root", "proj", "q", "index.js"))
	if got := b.paths(); len(got) != 3 || got[0] != "src/deep/er/still/index.js.map" {
		t.Fatalf("%v", got)
	}
}

// The first list of a big root: /find answers with what is listed so far
// instead of waiting for all of it.
func TestFindFirstListPartial(t *testing.T) {
	h := newHarness(t)
	h.file("a.txt", "")
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	rg := filepath.Join(dir, "rg")
	// 5000 files at once, then nothing for a long time.
	var out strings.Builder
	for i := 0; i < 5000; i++ {
		fmt.Fprintf(&out, "./d/f%d.txt\x00", i)
	}
	listed := filepath.Join(dir, "listed")
	writeFile(t, listed, out.String())
	writeFile(t, rg, "#!/bin/sh\necho $$ > \""+pidFile+"\"\ncat \""+listed+"\"\nexec sleep 30\n")
	os.Chmod(rg, 0o755)
	h.s.search.rg = rg
	h.s.search.listWait = 500 * time.Millisecond
	h.s.search.listTimeout = 3 * time.Second
	start := time.Now()
	b := decode[findBody](t, h.get("/find", "root", "proj", "q", "f4095"))
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v", d)
	}
	if !b.Truncated {
		t.Fatalf("partial answer not truncated: %+v", b)
	}
	// What was published is searched; confirm drops files that do not
	// exist, so make one real.
	h.file("d/f100.txt", "")
	b = decode[findBody](t, h.get("/find", "root", "proj", "q", "f100.txt"))
	if !contains(b.paths(), "d/f100.txt") || !b.Truncated {
		t.Fatalf("%+v", b)
	}
	waitGone(t, pidFile)
	// Once rg is stopped by the timeout, the list is complete in what it
	// has, still truncated.
	waitUntil(t, "the list", func() bool {
		h.s.search.mu.Lock()
		defer h.s.search.mu.Unlock()
		e := h.s.search.lists[listKey{root: h.root}]
		return e != nil && e.cur != nil
	})
	b = decode[findBody](t, h.get("/find", "root", "proj", "q", "f100.txt"))
	if !contains(b.paths(), "d/f100.txt") || !b.Truncated {
		t.Fatalf("%+v", b)
	}
}

func TestPrewarmAndEvict(t *testing.T) {
	h := newHarness(t)
	h.needRg()
	h.file("x/y.txt", "")
	ready := func() bool {
		h.s.search.mu.Lock()
		defer h.s.search.mu.Unlock()
		e := h.s.search.lists[listKey{root: h.root}]
		return e != nil && e.cur != nil
	}
	if ready() {
		t.Fatal("list before any request")
	}
	if w := h.get("/list", "root", "proj"); w.Code != 200 {
		t.Fatal(w.Code)
	}
	waitUntil(t, "the list after /list", ready)
	// Not used for listIdle: dropped.
	h.s.search.evict(time.Now().Add(listIdle + time.Minute))
	if ready() {
		t.Fatal("idle list kept")
	}
	if w := h.get("/roots"); w.Code != 200 {
		t.Fatal(w.Code)
	}
	waitUntil(t, "the list after /roots", ready)
	h.s.search.evict(time.Now())
	if !ready() {
		t.Fatal("a list in use was dropped")
	}
}

// With the home folder in the searched tree, /find and /grep leave out
// what other apps keep there, unless the search is in there; /list shows
// it all.
func TestSearchSkipsAppDataInHome(t *testing.T) {
	for _, tc := range []struct {
		name string
		home string // relative to the root; "" for the root itself
	}{
		{"root is home", ""},
		{"root holds home", "c t*[x]{a}!#"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.needRg()
			home := filepath.Join(h.root, tc.home)
			h.s.search.home = home
			in := func(p string) string { return filepath.ToSlash(filepath.Join(tc.home, p)) }
			for _, p := range []string{
				"Library/Mail/needle.txt",
				".Trash/needle.txt",
				"Pictures/Photos Library.photoslibrary/database/needle.txt",
				"Music/Music Library.musiclibrary/needle.txt",
			} {
				h.file(in(p), "needle\n")
			}
			kept := []string{in("Docs/needle.txt"), in("LibraryOld/needle.txt"), in("Docs/Library/needle.txt")}
			if tc.home != "" {
				kept = append(kept, "other/Library/needle.txt")
			}
			for _, p := range kept {
				h.file(p, "needle\n")
			}
			check := func(what string, got []string, want []string) {
				t.Helper()
				if len(got) != len(want) {
					t.Errorf("%s: %q, want %q", what, got, want)
					return
				}
				for _, w := range want {
					if !contains(got, w) {
						t.Errorf("%s: %q, want %q", what, got, want)
					}
				}
			}
			find := decode[findBody](t, h.get("/find", "root", "proj", "q", "needle", "limit", "200"))
			check("find", find.paths(), kept)
			grep := decode[grepBody](t, h.get("/grep", "root", "proj", "q", "needle"))
			check("grep", grep.paths(), kept)
			// Again, now from the finished list of the root.
			waitUntil(t, "the root's list", func() bool { return h.s.search.complete(h.root) != nil })
			find = decode[findBody](t, h.get("/find", "root", "proj", "q", "needle", "limit", "200"))
			check("find again", find.paths(), kept)
			if tc.home != "" {
				// A folder that holds the home folder, below the root.
				find = decode[findBody](t, h.get("/find", "root", "proj", "q", "needle", "path", tc.home))
				check("find in home", find.paths(), kept[:3])
			}
			// A search in there looks there.
			for _, p := range []string{"Library", "Library/Mail", "Pictures/Photos Library.photoslibrary"} {
				find = decode[findBody](t, h.get("/find", "root", "proj", "q", "needle", "path", in(p)))
				if len(find.Results) != 1 || !strings.HasPrefix(find.Results[0].Path, in(p)+"/") {
					t.Errorf("find in %s: %q", p, find.paths())
				}
				grep = decode[grepBody](t, h.get("/grep", "root", "proj", "q", "needle", "path", in(p)))
				if len(grep.Matches) != 1 {
					t.Errorf("grep in %s: %q", p, grep.paths())
				}
			}
			// Browsing is unchanged.
			type listBody struct{ Entries []struct{ Name string } }
			l := decode[listBody](t, h.get("/list", "root", "proj", "path", tc.home))
			var names []string
			for _, e := range l.Entries {
				names = append(names, e.Name)
			}
			if !contains(names, "Library") || !contains(names, ".Trash") {
				t.Errorf("list: %q", names)
			}
		})
	}
}

// The parts of the home folder that searches leave out are left out also
// when links are involved: a root that is a link to the home folder, a
// home folder that is a link, a root reached through a link, and a root
// that holds the home folder reached through one. Checked with real rg,
// whose working folder is the root as configured, link and all.
func TestSearchSkipsAppDataThroughLinks(t *testing.T) {
	base, _ := filepath.EvalSymlinks(t.TempDir())
	real := filepath.Join(base, "disk", "c t")
	for _, p := range []string{
		"Library/Mail/needle.txt",
		".Trash/needle.txt",
		"Pictures/P.photoslibrary/needle.txt",
		"Docs/needle.txt",
	} {
		writeFile(t, filepath.Join(real, p), "needle\n")
	}
	link := filepath.Join(base, "home-link") // -> the home folder
	disk := filepath.Join(base, "disk-link") // -> the folder that holds it
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "disk"), disk); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, home, root string
		want             string // the one file found
	}{
		{"root is a link to home", real, link, "Docs/needle.txt"},
		{"home is a link", link, real, "Docs/needle.txt"},
		{"both links", link, link, "Docs/needle.txt"},
		{"root through a link", real, filepath.Join(disk, "c t"), "Docs/needle.txt"},
		{"root holds home, through a link", real, disk, "c t/Docs/needle.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSearcher(FindRipgrep(), log.New(&syncBuffer{}, "", 0))
			if s.rg == "" {
				t.Skip("no ripgrep on this machine")
			}
			s.home = tc.home
			matches, _, err := s.grep(context.Background(), tc.root, ".", "needle", false, 100)
			if err != nil {
				t.Fatal(err)
			}
			if len(matches) != 1 || matches[0].Path != tc.want {
				t.Errorf("grep: %+v", matches)
			}
			s.prewarm(tc.root)
			waitUntil(t, "the list", func() bool { return s.complete(tc.root) != nil })
			l := s.complete(tc.root)
			var files []string
			for i := range l.len() {
				files = append(files, l.path(i))
			}
			if len(files) != 1 || files[0] != tc.want {
				t.Errorf("list: %q", files)
			}
			// A search inside a skipped part looks there, also by a link.
			mail := filepath.Dir(tc.want) + "/../Library/Mail"
			if m, _, _ := s.grep(context.Background(), tc.root, filepath.Clean(mail), "needle", false, 100); len(m) != 1 {
				t.Errorf("grep in Library/Mail: %+v", m)
			}
		})
	}
	// A root that cannot be resolved compares as it is, and still
	// searches: here a root under a link that leads nowhere.
	broken := filepath.Join(base, "broken")
	os.Symlink(filepath.Join(base, "nowhere"), broken)
	if g := skipGlobs(real, broken, "."); g != nil {
		t.Errorf("unresolvable root: %q", g)
	}
	if inSkipped(real, filepath.Join(broken, "Library")) {
		t.Error("unresolvable folder counted as skipped")
	}
}

// A root inside the home folder leaves out the library packages in it;
// a root inside a skipped part, or away from home, leaves out nothing.
func TestSkipGlobs(t *testing.T) {
	home := "/Users/c t"
	for _, tc := range []struct {
		root, dir string
		want      string
	}{
		{"/Users/c t", ".", `!/Library !/.Trash !/**/*.photoslibrary !/**/*.musiclibrary`},
		{"/Users", ".", `!/c\ t/Library !/c\ t/.Trash !/c\ t/**/*.photoslibrary !/c\ t/**/*.musiclibrary`},
		{"/", "Users", `!/Users/c\ t/Library !/Users/c\ t/.Trash !/Users/c\ t/**/*.photoslibrary !/Users/c\ t/**/*.musiclibrary`},
		{"/Users/c t/Pictures", ".", `!/**/*.photoslibrary !/**/*.musiclibrary`},
		{"/Users/c t", "Library", ``},
		{"/Users/c t/Library/Mobile Documents", ".", ``},
		{"/Users/c t", "Pictures/P.photoslibrary/x", ``},
		{"/Volumes/Work", ".", ``},
		{"/Users/c tx", ".", ``},
	} {
		var globs []string
		for _, a := range skipGlobs(home, tc.root, tc.dir) {
			if a != "--glob" {
				globs = append(globs, a)
			}
		}
		if got := strings.Join(globs, " "); got != tc.want {
			t.Errorf("%s %s: %s, want %s", tc.root, tc.dir, got, tc.want)
		}
	}
	if g := skipGlobs("", "/Users/c t", "."); g != nil {
		t.Errorf("no home: %q", g)
	}
	if got := globEscape(`a*b?[c]{d}\e!#f g`); got != `a\*b\?\[c\]\{d\}\\e\!\#f\ g` {
		t.Errorf("escape: %s", got)
	}
}
