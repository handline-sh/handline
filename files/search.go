package files

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	maxSearches   = 4
	searchTimeout = 10 * time.Second
	// fileListTTL is how long a file list is used before /find builds it
	// again in the background, at least; a list that takes long to build
	// is used for 30 times as long as it took, so that steady searching
	// in a big tree spends a few percent of the time listing it (a 2 s
	// list of 780 000 files is built again after a minute).
	fileListTTL = 10 * time.Second
	// maxListedFiles bounds a file list; a bigger tree is searched only in
	// part and the answer says truncated.
	maxListedFiles = 1_500_000
	// maxRgLine bounds one line of rg's output. A longer match (a minified
	// file, say) is left out.
	maxRgLine = 8 << 20
	// textUnits is how much of a matching line /grep sends, in UTF-16.
	textUnits = 300
	// textBefore is how much of the line is kept before the first match
	// when the line must be cut.
	textBefore = 100
)

// FindRipgrep prefers rg on PATH, else the copy that comes with
// code-server.
func FindRipgrep() string {
	if p, err := exec.LookPath("rg"); err == nil {
		return p
	}
	cs, err := exec.LookPath("code-server")
	if err != nil {
		return ""
	}
	cs, err = filepath.EvalSymlinks(cs)
	if err != nil {
		return ""
	}
	// Homebrew: libexec/out/node/entry.js; the release tarball:
	// bin/code-server. Both have lib/vscode next to them a few levels up.
	dir := filepath.Dir(cs)
	for i := 0; i < 5; i++ {
		cand := filepath.Join(dir, "lib", "vscode", "node_modules", "@vscode", "ripgrep", "bin", "rg")
		if fi, err := os.Stat(cand); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return cand
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return ""
}

type searcher struct {
	rg          string
	logger      *log.Logger
	slots       chan struct{}
	timeout     time.Duration // one /grep
	listTimeout time.Duration // one file list
	listTTL     time.Duration
	listWait    time.Duration
	listIdle    time.Duration
	maxList     int
	now         func() time.Time
	// home is this user's home folder on macOS, "" elsewhere: see
	// skipGlobs.
	home string

	mu      sync.Mutex
	lists   map[listKey]*cachedList
	janitor *time.Timer
}

func newSearcher(rg string, logger *log.Logger) *searcher {
	home := ""
	if runtime.GOOS == "darwin" {
		home, _ = os.UserHomeDir()
	}
	return &searcher{
		home:        home,
		rg:          rg,
		logger:      logger,
		slots:       make(chan struct{}, maxSearches),
		timeout:     searchTimeout,
		listTimeout: listTimeout,
		listTTL:     fileListTTL,
		listWait:    listFirstWait,
		listIdle:    listIdle,
		maxList:     maxListedFiles,
		now:         time.Now,
		lists:       map[listKey]*cachedList{},
	}
}

// commonArgs make rg ignore any config file, skip what .gitignore skips
// (even outside a git repository) and .git, include other hidden files and
// never follow symbolic links, which is its default.
var commonArgs = []string{
	"--no-config", "--no-messages", "--hidden", "--no-require-git",
	"--glob", "!.git",
}

// command builds an rg run in dir. Arguments go straight to rg, without a
// shell, and RIPGREP_CONFIG_PATH is dropped from its environment.
func (s *searcher) command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, s.rg, args...)
	cmd.Dir = dir
	env := []string{}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "RIPGREP_CONFIG_PATH=") {
			env = append(env, kv)
		}
	}
	cmd.Env = env
	cmd.Stdin = nil
	cmd.WaitDelay = time.Second
	return cmd
}

// skippedInHome are the folders of a home folder that hold other apps'
// data, and skippedPackages the library packages, anywhere in it, of
// Photos and Music. A search that takes in the home folder leaves them
// out: with the home folder as a root, listing it all took a minute for a
// million files, most of them there, and macOS asked the user about one
// app's data after another.
var (
	skippedInHome   = []string{"Library", ".Trash"}
	skippedPackages = []string{"*.photoslibrary", "*.musiclibrary"}
)

// skipGlobs are rg globs, relative to root (rg's working folder), that
// leave those out of a search in dir ("." for the root, else relative to
// it). A search whose folder is inside one of them looks there anyway:
// the user asked for it.
//
// Home, root and folder are compared as they are on disk, links resolved:
// a root that is a link to the home folder, or reached through one, or a
// home folder that is itself a link, would otherwise match nothing. rg
// matches the globs against paths relative to its working folder, however
// that was reached, so they stay relative to root.
func skipGlobs(home, root, dir string) []string {
	if home == "" {
		return nil
	}
	home, root = realPath(home), realPath(root)
	f := root
	if dir != "." {
		f = realPath(filepath.Join(root, dir))
	}
	if inSkippedReal(home, f) {
		return nil
	}
	var out []string
	switch {
	case under(home, root):
		base := "" // the home folder as an anchored glob, without its last '/'
		if rel, _ := filepath.Rel(root, home); rel != "." {
			base = "/" + globEscape(rel)
		}
		for _, d := range skippedInHome {
			out = append(out, "--glob", "!"+base+"/"+globEscape(d))
		}
		for _, pkg := range skippedPackages {
			out = append(out, "--glob", "!"+base+"/**/"+pkg)
		}
	case under(root, home):
		// Only packages can be below the root.
		for _, pkg := range skippedPackages {
			out = append(out, "--glob", "!/**/"+pkg)
		}
	}
	return out
}

// inSkipped reports whether folder f is in one of the parts of home that
// searches leave out, links resolved as in skipGlobs.
func inSkipped(home, f string) bool {
	if home == "" {
		return false
	}
	return inSkippedReal(realPath(home), realPath(f))
}

// realPath is p with its links resolved, or p itself when that fails (a
// folder gone, or one this user may not look into): the plain comparison
// is then the best there is, and a search goes on without the exclusions
// rather than failing.
func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// inSkippedReal is inSkipped for paths already resolved.
func inSkippedReal(home, f string) bool {
	if !under(f, home) {
		return false
	}
	for _, d := range skippedInHome {
		if under(f, filepath.Join(home, d)) {
			return true
		}
	}
	rel, _ := filepath.Rel(home, f)
	for _, part := range strings.Split(rel, "/") {
		for _, pkg := range skippedPackages {
			if ok, _ := filepath.Match(pkg, part); ok {
				return true
			}
		}
	}
	return false
}

// under reports whether p is dir or inside it; both absolute and clean.
func under(p, dir string) bool {
	return p == dir || dir == "/" || strings.HasPrefix(p, dir+"/")
}

// globEscape makes each character of a path literal in an rg glob: '/'
// stays a separator, everything else that globs or .gitignore lines give
// a meaning to gets a backslash (a trailing space would be dropped).
func globEscape(p string) string {
	var b strings.Builder
	for _, c := range p {
		if strings.ContainsRune(`\*?[]{}!# `, c) {
			b.WriteByte('\\')
		}
		b.WriteRune(c)
	}
	return b.String()
}

func (s *searcher) acquire() bool {
	select {
	case s.slots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (s *searcher) release() { <-s.slots }

// cleanRgPath turns rg's "./a/b" into "a/b".
func cleanRgPath(p string) string {
	for strings.HasPrefix(p, "./") {
		p = p[2:]
	}
	return p
}

// --- /find ----------------------------------------------------------------

func (s *server) serveFind(w http.ResponseWriter, r *http.Request) error {
	q, err := query(r)
	if err != nil {
		return err
	}
	root, err := s.rootParam(q)
	if err != nil {
		return err
	}
	text := q.Get("q")
	if text == "" {
		return errBadRequest("q is missing.")
	}
	if len(text) > maxQueryLen || !utf8.ValidString(text) {
		return errBadRequest("q is too long or not UTF-8.")
	}
	p, err := pathParam(q)
	if err != nil {
		return err
	}
	limit, err := intParam(q, "limit", 50, 1, 200)
	if err != nil {
		return err
	}
	if p == "." {
		if err := s.checkRoot(r.Context(), root); err != nil {
			return err
		}
	} else if err := s.checkFolder(r.Context(), root, p); err != nil {
		return err
	}
	if s.search.rg == "" {
		return errNoRg
	}
	var list *fileList
	lo, hi, strip := 0, 0, 0
	if p == "." {
		list, err = s.search.list(r.Context(), listKey{root: root.Path}, s.search.listWait)
		if err != nil {
			return err
		}
		hi = list.len()
	} else {
		// The part of the root's list when it is complete; else only this
		// folder, listed on its own.
		strip = len(p) + 1
		// The root's list leaves out what skipGlobs skips; a folder in
		// there is listed on its own.
		if list = s.search.complete(root.Path); list != nil && !inSkipped(s.search.home, filepath.Join(root.Path, p)) {
			lo, hi = list.dirRange(p)
		} else {
			s.search.prewarm(root.Path)
			list, err = s.search.list(r.Context(), listKey{root: root.Path, sub: p}, s.search.listWait)
			if err != nil {
				return err
			}
			hi = list.len()
		}
	}
	hits, more, err := rankList(r.Context(), list, lo, hi, strip, text, limit)
	if err != nil {
		return err
	}
	paths, err := s.confirm(r.Context(), root, hits)
	if err != nil {
		return err
	}
	results := make([]map[string]string, 0, len(paths))
	for _, p := range paths {
		results = append(results, map[string]string{"path": p})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"results":   results,
		"truncated": more || list.truncated,
	})
	return nil
}

// --- /find-dirs ------------------------------------------------------------

func (s *server) serveFindDirs(w http.ResponseWriter, r *http.Request) error {
	q, err := query(r)
	if err != nil {
		return err
	}
	root, err := s.rootParam(q)
	if err != nil {
		return err
	}
	text := q.Get("q")
	if text == "" {
		return errBadRequest("q is missing.")
	}
	if len(text) > maxQueryLen || !utf8.ValidString(text) {
		return errBadRequest("q is too long or not UTF-8.")
	}
	p, err := pathParam(q)
	if err != nil {
		return err
	}
	limit, err := intParam(q, "limit", 50, 1, 200)
	if err != nil {
		return err
	}
	if p == "." {
		if err := s.checkRoot(r.Context(), root); err != nil {
			return err
		}
	} else if err := s.checkFolder(r.Context(), root, p); err != nil {
		return err
	}
	if s.search.rg == "" {
		return errNoRg
	}
	var list *fileList
	lo, hi, strip := 0, 0, 0
	if p == "." {
		list, err = s.search.list(r.Context(), listKey{root: root.Path}, s.search.listWait)
		if err != nil {
			return err
		}
		hi = list.len()
	} else {
		// The part of the root's list when it is complete; else only this
		// folder, listed on its own.
		strip = len(p) + 1
		// The root's list leaves out what skipGlobs skips; a folder in
		// there is listed on its own.
		if list = s.search.complete(root.Path); list != nil && !inSkipped(s.search.home, filepath.Join(root.Path, p)) {
			lo, hi = list.dirRange(p)
		} else {
			s.search.prewarm(root.Path)
			list, err = s.search.list(r.Context(), listKey{root: root.Path, sub: p}, s.search.listWait)
			if err != nil {
				return err
			}
			hi = list.len()
		}
	}
	hits, more, err := rankDirs(r.Context(), list, lo, hi, strip, text, limit)
	if err != nil {
		return err
	}
	paths, err := s.confirmDirs(r.Context(), root, hits)
	if err != nil {
		return err
	}
	results := make([]map[string]string, 0, len(paths))
	for _, p := range paths {
		results = append(results, map[string]string{"path": p})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"results":   results,
		"truncated": more || list.truncated,
	})
	return nil
}

// checkFolder makes sure p is a folder inside the root, through links that
// stay there.
func (s *server) checkFolder(ctx context.Context, root rootEntry, p string) error {
	_, err := fsRun(s, ctx, root.Path, func() (struct{}, error) {
		if err := checkReadable(root.Path); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return struct{}{}, errNoRoot
			}
			return struct{}{}, fsError(err)
		}
		rt, err := openRoot(root.Path)
		if err != nil {
			return struct{}{}, err
		}
		defer rt.Close()
		fi, err := rt.Stat(p)
		if err != nil {
			return struct{}{}, fsError(err)
		}
		if !fi.IsDir() {
			return struct{}{}, errNotDir
		}
		return struct{}{}, nil
	}, nil)
	return err
}

// checkRoot makes sure the root can be read before rg is pointed at it, so
// a folder macOS protects answers 403 instead of an empty search.
func (s *server) checkRoot(ctx context.Context, root rootEntry) error {
	_, err := fsRun(s, ctx, root.Path, func() (struct{}, error) {
		if err := checkReadable(root.Path); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return struct{}{}, errNoRoot
			}
			return struct{}{}, fsError(err)
		}
		return struct{}{}, nil
	}, nil)
	return err
}

// confirm keeps the paths that still lie inside the root. rg walks by
// name and does not follow links, so this only drops files deleted since
// the list was made, or a folder swapped for a link while rg ran.
func (s *server) confirm(ctx context.Context, root rootEntry, paths []string) ([]string, error) {
	if len(paths) == 0 {
		return paths, nil
	}
	return fsRun(s, ctx, root.Path, func() ([]string, error) {
		rt, err := openRoot(root.Path)
		if err != nil {
			return nil, err
		}
		defer rt.Close()
		out := paths[:0:0]
		for _, p := range paths {
			if _, err := rt.Lstat(p); err == nil {
				out = append(out, p)
			}
		}
		return out, nil
	}, nil)
}

// confirmDirs keeps the folders that still exist inside the root. A
// folder deleted since the list was made, or swapped for a link that
// leaves the root, is dropped.
func (s *server) confirmDirs(ctx context.Context, root rootEntry, paths []string) ([]string, error) {
	if len(paths) == 0 {
		return paths, nil
	}
	return fsRun(s, ctx, root.Path, func() ([]string, error) {
		rt, err := openRoot(root.Path)
		if err != nil {
			return nil, err
		}
		defer rt.Close()
		out := paths[:0:0]
		for _, p := range paths {
			fi, err := rt.Stat(p)
			if err == nil && fi.IsDir() {
				out = append(out, p)
			}
		}
		return out, nil
	}, nil)
}

// --- /grep ----------------------------------------------------------------

type grepMatch struct {
	Path   string   `json:"path"`
	Line   int      `json:"line"`
	Text   string   `json:"text"`
	Ranges [][2]int `json:"ranges"`
}

func (s *server) serveGrep(w http.ResponseWriter, r *http.Request) error {
	q, err := query(r)
	if err != nil {
		return err
	}
	root, err := s.rootParam(q)
	if err != nil {
		return err
	}
	pattern := q.Get("q")
	if pattern == "" {
		return errBadRequest("q is missing.")
	}
	if len(pattern) > maxQueryLen || !utf8.ValidString(pattern) {
		return errBadRequest("q is too long or not UTF-8.")
	}
	regex := false
	switch q.Get("regex") {
	case "", "0":
	case "1":
		regex = true
	default:
		return errBadRequest("regex must be 0 or 1.")
	}
	p, err := pathParam(q)
	if err != nil {
		return err
	}
	limit, err := intParam(q, "limit", 200, 1, 500)
	if err != nil {
		return err
	}
	if s.search.rg == "" {
		return errNoRg
	}
	// The folder must be inside the root, through links that stay there.
	if err := s.checkFolder(r.Context(), root, p); err != nil {
		return err
	}
	matches, truncated, err := s.search.grep(r.Context(), root.Path, p, pattern, regex, limit)
	if err != nil {
		return err
	}
	paths := make([]string, 0, len(matches))
	seen := map[string]bool{}
	for _, m := range matches {
		if !seen[m.Path] {
			seen[m.Path] = true
			paths = append(paths, m.Path)
		}
	}
	ok, err := s.confirm(r.Context(), root, paths)
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	for _, p := range ok {
		keep[p] = true
	}
	out := make([]grepMatch, 0, len(matches))
	for _, m := range matches {
		if keep[m.Path] {
			out = append(out, m)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"matches": out, "truncated": truncated})
	return nil
}

// rgEvent is the part of rg's --json output that matters here.
type rgEvent struct {
	Type string `json:"type"`
	Data struct {
		Path       rgData `json:"path"`
		Lines      rgData `json:"lines"`
		LineNumber int    `json:"line_number"`
		Submatches []struct {
			Start int `json:"start"`
			End   int `json:"end"`
		} `json:"submatches"`
	} `json:"data"`
}

// rgData is text, or bytes in base64 when it is not UTF-8.
type rgData struct {
	Text  *string `json:"text"`
	Bytes *string `json:"bytes"`
}

func (d rgData) raw() ([]byte, bool) {
	if d.Text != nil {
		return []byte(*d.Text), true
	}
	if d.Bytes != nil {
		b, err := base64.StdEncoding.DecodeString(*d.Bytes)
		return b, err == nil
	}
	return nil, false
}

// grep runs rg and returns at most limit matching lines. It stops rg when
// the request ends, at the limit, or after s.timeout, and then says
// truncated.
func (s *searcher) grep(ctx context.Context, rootPath, dir, pattern string, regex bool, limit int) ([]grepMatch, bool, error) {
	if !s.acquire() {
		return nil, false, errBusy
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	args := append([]string{"--json", "--smart-case"}, commonArgs...)
	args = append(args, skipGlobs(s.home, rootPath, dir)...)
	if !regex {
		args = append(args, "--fixed-strings")
	}
	args = append(args, "-e", pattern, "--", dir)
	cmd := s.command(ctx, rootPath, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &limitedWriter{w: &stderr, n: 4096}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		s.release()
		return nil, false, errInternal
	}
	if err := cmd.Start(); err != nil {
		s.release()
		s.logger.Printf("could not run rg: %v", err)
		return nil, false, errNoRg
	}
	waited := make(chan error, 1)
	finish := func() error {
		cancel()
		go func() {
			err := cmd.Wait()
			s.release()
			waited <- err
		}()
		select {
		case err := <-waited:
			return err
		case <-time.After(2 * time.Second):
			return nil // stuck; it is reaped in the background
		}
	}

	var matches []grepMatch
	truncated := false
	events := 0
	r := bufio.NewReaderSize(stdout, 64<<10)
	for {
		line, err := readLine(r, maxRgLine)
		if err != nil {
			break
		}
		if line == nil {
			continue // too long
		}
		events++
		var ev rgEvent
		if json.Unmarshal(line, &ev) != nil || ev.Type != "match" {
			continue
		}
		if len(matches) == limit {
			truncated = true
			break
		}
		if m, ok := toMatch(ev); ok {
			matches = append(matches, m)
		}
	}
	if ctx.Err() != nil {
		truncated = true
	}
	waitErr := finish()
	if err := parent.Err(); err != nil {
		// The client went away.
		return nil, false, err
	}
	var exitErr *exec.ExitError
	if !truncated && events == 0 && errors.As(waitErr, &exitErr) && exitErr.ExitCode() == 2 {
		// rg checks the pattern before it searches anything.
		msg := strings.TrimSpace(strings.TrimPrefix(stderr.String(), "rg: "))
		if msg == "" {
			msg = "rg could not search."
		}
		return nil, false, &apiError{http.StatusBadRequest, "bad_request", "Bad regular expression: " + msg}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].Path != matches[j].Path {
			return matches[i].Path < matches[j].Path
		}
		return matches[i].Line < matches[j].Line
	})
	if matches == nil {
		matches = []grepMatch{}
	}
	return matches, truncated, nil
}

// readLine returns the next line without its newline, or nil for a line
// longer than max, which it skips.
func readLine(r *bufio.Reader, max int) ([]byte, error) {
	var buf []byte
	tooLong := false
	for {
		chunk, err := r.ReadSlice('\n')
		if !tooLong {
			if len(buf)+len(chunk) > max+1 {
				tooLong, buf = true, nil
			} else {
				buf = append(buf, chunk...)
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			return nil, err
		}
		if tooLong {
			return nil, nil
		}
		return buf[:len(buf)-1], nil
	}
}

func toMatch(ev rgEvent) (grepMatch, bool) {
	pb, ok := ev.Data.Path.raw()
	if !ok || !utf8.Valid(pb) {
		return grepMatch{}, false
	}
	line, ok := ev.Data.Lines.raw()
	if !ok {
		return grepMatch{}, false
	}
	line = bytes.TrimSuffix(line, []byte("\n"))
	line = bytes.TrimSuffix(line, []byte("\r"))
	ranges := make([][2]int, 0, len(ev.Data.Submatches))
	for _, sm := range ev.Data.Submatches {
		start, end := sm.Start, sm.End
		if start < 0 || end < start || start > len(line) {
			continue
		}
		if end > len(line) {
			end = len(line)
		}
		ranges = append(ranges, [2]int{start, end})
	}
	text, r16 := cutLine(line, ranges)
	return grepMatch{
		Path:   cleanRgPath(string(pb)),
		Line:   ev.Data.LineNumber,
		Text:   text,
		Ranges: r16,
	}, true
}

// cutLine turns a line and its matches, in bytes, into text of at most
// textUnits UTF-16 units and the matches in UTF-16 units of that text. A
// line that does not fit is cut around its first match. Bytes that are not
// UTF-8 become U+FFFD. It makes two passes over the line and keeps nothing
// per character, since a matching line can be megabytes long.
func cutLine(line []byte, ranges [][2]int) (string, [][2]int) {
	// UTF-16 offset of each byte offset a match starts or ends at. One in
	// the middle of a character rounds to the character's end.
	bounds := make([]int, 0, 2*len(ranges))
	for _, rg := range ranges {
		bounds = append(bounds, rg[0], rg[1])
	}
	sort.Ints(bounds)
	at16 := make(map[int]int, len(bounds))
	n16, k := 0, 0
	for i := 0; ; {
		for k < len(bounds) && bounds[k] <= i {
			at16[bounds[k]] = n16
			k++
		}
		if i >= len(line) {
			break
		}
		r, size := utf8.DecodeRune(line[i:])
		n16 += units(r)
		i += size
	}

	r16 := make([][2]int, 0, len(ranges))
	for _, rg := range ranges {
		r16 = append(r16, [2]int{at16[rg[0]], at16[rg[1]]})
	}
	start, end := 0, n16
	if n16 > textUnits {
		first := 0
		if len(r16) > 0 {
			first = r16[0][0]
		}
		start = min(first-textBefore, n16-textUnits)
		start = max(start, 0)
		end = start + textUnits
	}

	var b strings.Builder
	cutStart, cutEnd := -1, start
	off := 0
	for i := 0; i < len(line) && off < end; {
		r, size := utf8.DecodeRune(line[i:])
		w := units(r)
		if off >= start && off+w <= end {
			if cutStart < 0 {
				cutStart = off
			}
			b.WriteRune(r)
			cutEnd = off + w
		}
		off += w
		i += size
	}
	if cutStart < 0 {
		cutStart = start
	}
	out := make([][2]int, 0, len(r16))
	for _, rg := range r16 {
		s, e := max(rg[0], cutStart), min(rg[1], cutEnd)
		if s > e || (s == e && rg[0] != rg[1]) {
			continue
		}
		out = append(out, [2]int{s - cutStart, e - cutStart})
	}
	return b.String(), out
}

// units is how many UTF-16 code units r takes; anything invalid becomes
// one U+FFFD.
func units(r rune) int {
	if n := utf16.RuneLen(r); n > 0 {
		return n
	}
	return 1
}

type limitedWriter struct {
	w io.Writer
	n int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.n > 0 {
		k := len(p)
		if k > l.n {
			k = l.n
		}
		_, _ = l.w.Write(p[:k])
		l.n -= k
	}
	return len(p), nil
}
