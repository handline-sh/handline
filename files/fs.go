package files

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	maxEntries = 5000
	// maxRaw is the largest file /raw sends and /stat gives a version for.
	maxRaw = 20 << 20
	// headSize is how much of a file decides its kind.
	headSize = 64 << 10

	// openFlags never wait: opening a FIFO for reading would otherwise
	// block until something writes to it, and a terminal must not become
	// ours. They make no difference to reading a regular file.
	openFlags = os.O_RDONLY | syscall.O_NONBLOCK | syscall.O_NOCTTY
)

// fsError turns a file system error into an answer from API.md. A path
// that leaves the root looks the same as one that does not exist.
func fsError(err error) error {
	var e *apiError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &e):
		return e
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR), errors.Is(err, syscall.ELOOP),
		errors.Is(err, syscall.ENAMETOOLONG), errors.Is(err, syscall.EILSEQ), isEscape(err):
		return errNotFound
	case errors.Is(err, fs.ErrPermission):
		return errForbidden
	case errors.Is(err, syscall.EOPNOTSUPP), errors.Is(err, syscall.ENXIO), errors.Is(err, syscall.ENODEV):
		// A socket or device swapped in after it was looked at.
		return errNotFile
	default:
		return errInternal
	}
}

// isEscape reports os.Root's refusal to leave the root, through ".." or a
// symbolic link. It has no exported error value.
func isEscape(err error) bool {
	return err != nil && strings.Contains(err.Error(), "path escapes from parent")
}

func typeOf(fi fs.FileInfo) string {
	switch {
	case fi.IsDir():
		return "dir"
	case fi.Mode().IsRegular():
		return "file"
	default:
		return "other"
	}
}

func formatTime(t time.Time) string {
	return t.UTC().Truncate(time.Second).Format(time.RFC3339)
}

// openRoot opens a configured root. Everything below goes through it, so
// ".." and symbolic links cannot lead outside, even if the tree changes
// while it is being read.
func openRoot(dir string) (*os.Root, error) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, errNoRoot
		}
		return nil, fsError(err)
	}
	return r, nil
}

// --- /roots ---------------------------------------------------------------

func (s *server) serveRoots(w http.ResponseWriter, r *http.Request) error {
	if _, err := query(r); err != nil {
		return err
	}
	all := s.roots.list()
	s.dropLateAnswers(all)
	ok := make([]bool, len(all))
	slow := make([]bool, len(all))
	var wg sync.WaitGroup
	for i, e := range all {
		wg.Add(1)
		go func() {
			defer wg.Done()
			readable, pending := s.rootReadable(r.Context(), e)
			ok[i], slow[i] = readable, pending
			if readable {
				// The app opens a root next: have its list ready for the
				// first search.
				s.search.prewarm(e.Path)
			}
		}()
	}
	wg.Wait()
	if err := r.Context().Err(); err != nil {
		return err
	}
	out := []rootEntry{}
	// The caller may know that something in the folders cannot be read
	// yet although every root answered: handline, while macOS asks about a
	// guarded folder inside a root, such as ~/Documents in the home
	// folder.
	pending := s.pending != nil && s.pending()
	late := []string{}
	for i, e := range all {
		if ok[i] {
			out = append(out, e)
		}
		if slow[i] {
			late = append(late, e.ID)
		}
	}
	pending = pending || len(late) > 0
	body := map[string]any{"roots": out}
	if len(late) > 0 {
		// Still shared, unlike a root that is merely missing: the app
		// keeps what it has open there.
		body["pendingRoots"] = late
	}
	if pending {
		body["pending"] = true
	}
	writeJSON(w, http.StatusOK, body)
	return nil
}

// rootCheck is one look at whether a root can be read. The /roots
// requests that come while it runs share it.
type rootCheck struct {
	done chan struct{}
	// err and at, when the answer came, are set before done is closed.
	err error
	at  time.Time
}

func (c *rootCheck) finished() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// rootReadable reports whether the root can be read, or, when that takes
// over s.rootTimeout, that the answer is pending. The look goes on: macOS
// may hold it until someone answers its question on the Mac, and the app
// should not wait for that to see the other roots. Only one look per
// root runs at a time, so asking again while one is stuck starts none.
//
// An answer that came after every request had stopped waiting for it is
// kept for the next request, if it is recent: else a root that always
// takes longer than rootTimeout (a sleeping disk, a network volume) would
// be pending forever, each answer thrown away before the next request
// starts another look. That request still starts a new look and prefers
// its answer if it comes in time; the kept one is used once at most, so a
// folder revoked or gone since is noticed by the request after.
func (s *server) rootReadable(ctx context.Context, e rootEntry) (readable, pending bool) {
	s.checksMu.Lock()
	var late *rootCheck
	c := s.checks[e.Path]
	if c != nil && c.finished() {
		delete(s.checks, e.Path)
		if time.Since(c.at) <= s.lateAnswerFor {
			late = c
		}
		c = nil
	}
	if c == nil {
		c = s.startCheckLocked(e)
	}
	s.checksMu.Unlock()
	timer := time.NewTimer(s.rootTimeout)
	defer timer.Stop()
	select {
	case <-c.done:
		// Answered in time: nothing to keep for later.
		s.checksMu.Lock()
		if s.checks[e.Path] == c {
			delete(s.checks, e.Path)
		}
		s.checksMu.Unlock()
		return c.err == nil, false
	case <-timer.C:
		if late != nil {
			return late.err == nil, false
		}
		return false, true
	case <-ctx.Done():
		return false, false
	}
}

// startCheckLocked starts a look at the root; checksMu is held.
func (s *server) startCheckLocked(e rootEntry) *rootCheck {
	c := &rootCheck{done: make(chan struct{})}
	s.checks[e.Path] = c
	go s.checkRootNow(e, c)
	return c
}

// dropLateAnswers forgets kept answers that are too old to use, or for
// roots that are no longer configured, so that nothing piles up for
// folders long removed. Looks still running stay: they are the one look
// at their root, and are dropped once they answer if it has gone.
func (s *server) dropLateAnswers(all []rootEntry) {
	configured := map[string]bool{}
	for _, e := range all {
		configured[e.Path] = true
	}
	s.checksMu.Lock()
	defer s.checksMu.Unlock()
	for p, c := range s.checks {
		if c.finished() && (!configured[p] || time.Since(c.at) > s.lateAnswerFor) {
			delete(s.checks, p)
		}
	}
}

// checkRootNow is the look itself, under the root's gate like other
// reads there, and not tied to a request. It holds its slot until the
// file system answers, however long that takes.
func (s *server) checkRootNow(e rootEntry, c *rootCheck) {
	g := s.gate(e.Path)
	timer := time.NewTimer(s.opTimeout)
	var err error
	select {
	case g <- struct{}{}:
		timer.Stop()
		err = s.readable(e.Path)
		<-g
	case <-timer.C:
		err = errStuck
	}
	why := ""
	if err != nil {
		why = err.Error()
		var ae *apiError
		if errors.As(err, &ae) {
			why = ae.message
		}
	}
	s.roots.noteAvailability(e, why)
	configured := false
	for _, r := range s.roots.list() {
		configured = configured || r.Path == e.Path
	}
	s.checksMu.Lock()
	c.err, c.at = err, time.Now()
	close(c.done)
	// Kept for a request that comes later (rootReadable), unless the
	// root is gone from the configuration meanwhile.
	if !configured && s.checks[e.Path] == c {
		delete(s.checks, e.Path)
	}
	s.checksMu.Unlock()
}

// checkReadable opens the folder and reads one entry, which is what makes
// macOS decide on a protected folder.
func checkReadable(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	f, err := root.OpenFile(".", openFlags|syscall.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.ReadDir(1); err != nil && err != io.EOF {
		return err
	}
	return nil
}

// --- /list ----------------------------------------------------------------

type listEntry struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Size     int64  `json:"size"`
	Modified string `json:"modified"`
	Link     bool   `json:"link"`
}

type listResult struct {
	entries   []listEntry
	truncated bool
}

func (s *server) serveList(w http.ResponseWriter, r *http.Request) error {
	q, err := query(r)
	if err != nil {
		return err
	}
	root, err := s.rootParam(q)
	if err != nil {
		return err
	}
	p, err := pathParam(q)
	if err != nil {
		return err
	}
	res, err := fsRun(s, r.Context(), root.Path, func() (listResult, error) {
		return listDir(root.Path, p)
	}, nil)
	if err != nil {
		return err
	}
	s.search.prewarm(root.Path)
	writeJSON(w, http.StatusOK, map[string]any{
		"path":      q.Get("path"),
		"entries":   res.entries,
		"truncated": res.truncated,
	})
	return nil
}

func listDir(rootPath, p string) (listResult, error) {
	root, err := openRoot(rootPath)
	if err != nil {
		return listResult{}, err
	}
	defer root.Close()
	fi, err := root.Stat(p)
	if err != nil {
		return listResult{}, fsError(err)
	}
	if !fi.IsDir() {
		return listResult{}, errNotDir
	}
	// Entries are looked at relative to the folder itself; links are then
	// resolved from the root, so one may point anywhere inside it.
	dir, err := root.OpenRoot(p)
	if err != nil {
		return listResult{}, fsError(err)
	}
	defer dir.Close()
	f, err := dir.OpenFile(".", openFlags|syscall.O_DIRECTORY, 0)
	if err != nil {
		return listResult{}, fsError(err)
	}
	defer f.Close()

	res := listResult{entries: []listEntry{}}
	for done := false; !done; {
		batch, err := f.ReadDir(256)
		if err == io.EOF || (err == nil && len(batch) == 0) {
			break
		}
		if err != nil {
			return listResult{}, fsError(err)
		}
		for _, de := range batch {
			name := de.Name()
			if !utf8.ValidString(name) {
				continue
			}
			if len(res.entries) == maxEntries {
				res.truncated = true
				done = true
				break
			}
			info, err := dir.Lstat(name)
			if err != nil {
				continue // gone since it was listed
			}
			e := listEntry{Name: name, Type: typeOf(info), Modified: formatTime(info.ModTime())}
			if info.Mode()&fs.ModeSymlink != 0 {
				e.Link = true
				e.Type = "other"
				if target, err := root.Stat(path.Join(p, name)); err == nil {
					e.Type = typeOf(target)
					e.Modified = formatTime(target.ModTime())
					info = target
				}
			}
			if e.Type == "file" {
				e.Size = info.Size()
			}
			res.entries = append(res.entries, e)
		}
	}
	sort.Slice(res.entries, func(i, j int) bool {
		a, b := res.entries[i], res.entries[j]
		if (a.Type == "dir") != (b.Type == "dir") {
			return a.Type == "dir"
		}
		la, lb := strings.ToLower(a.Name), strings.ToLower(b.Name)
		if la != lb {
			return la < lb
		}
		return a.Name < b.Name
	})
	return res, nil
}

// --- /stat and /raw -------------------------------------------------------

type statResult struct {
	Path     string `json:"path"`
	Type     string `json:"type"`
	Size     *int64 `json:"size,omitempty"`
	Modified string `json:"modified"`
	Kind     string `json:"kind,omitempty"`
	Version  string `json:"version,omitempty"`
}

func (s *server) serveStat(w http.ResponseWriter, r *http.Request) error {
	q, err := query(r)
	if err != nil {
		return err
	}
	root, err := s.rootParam(q)
	if err != nil {
		return err
	}
	p, err := pathParam(q)
	if err != nil {
		return err
	}
	res, err := fsRun(s, r.Context(), root.Path, func() (statResult, error) {
		return s.statPath(root.Path, p)
	}, nil)
	if err != nil {
		return err
	}
	res.Path = q.Get("path")
	writeJSON(w, http.StatusOK, res)
	return nil
}

func (s *server) statPath(rootPath, p string) (statResult, error) {
	root, err := openRoot(rootPath)
	if err != nil {
		return statResult{}, err
	}
	defer root.Close()
	fi, err := root.Stat(p)
	if err != nil {
		return statResult{}, fsError(err)
	}
	if !fi.Mode().IsRegular() {
		return statResult{Type: typeOf(fi), Modified: formatTime(fi.ModTime())}, nil
	}
	o, err := s.openFile(root, p, false)
	if err != nil {
		return statResult{}, err
	}
	defer o.f.Close()
	size := o.info.Size()
	return statResult{
		Type:     "file",
		Size:     &size,
		Modified: formatTime(o.info.ModTime()),
		Kind:     o.kind,
		Version:  o.version,
	}, nil
}

type openedFile struct {
	f       *os.File
	info    fs.FileInfo
	kind    string
	version string // "" over maxRaw
}

// openFile opens a regular file without blocking on anything else that
// may have been put in its place, and works out its kind and version.
func (s *server) openFile(root *os.Root, p string, needVersion bool) (*openedFile, error) {
	fi, err := root.Stat(p)
	if err != nil {
		return nil, fsError(err)
	}
	if !fi.Mode().IsRegular() {
		return nil, errNotFile
	}
	if needVersion && fi.Size() > maxRaw {
		return nil, errTooLarge
	}
	f, err := root.OpenFile(p, openFlags, 0)
	if err != nil {
		return nil, fsError(err)
	}
	o := &openedFile{f: f}
	if err := s.describe(o); err != nil {
		f.Close()
		return nil, err
	}
	if needVersion && o.version == "" {
		f.Close()
		return nil, errTooLarge
	}
	return o, nil
}

func (s *server) describe(o *openedFile) error {
	// Before the file is looked at: a write from here on has a time that
	// is no earlier than this, less one step of the file system's clock.
	began := s.now()
	info, err := o.f.Stat()
	if err != nil {
		return fsError(err)
	}
	if !info.Mode().IsRegular() {
		return errNotFile
	}
	o.info = info
	key, keyed := s.keyOf(info)
	if keyed {
		if c, ok := s.hashes.get(key); ok {
			o.kind, o.version = c.kind, c.version
			return nil
		}
	}
	head := make([]byte, headSize)
	n, err := o.f.ReadAt(head, 0)
	if err != nil && err != io.EOF {
		return fsError(err)
	}
	o.kind = detectKind(head[:n], int64(n) >= info.Size())
	if info.Size() <= maxRaw {
		h := sha256.New()
		if _, err := io.Copy(h, io.NewSectionReader(o.f, 0, maxRaw+1)); err != nil {
			return fsError(err)
		}
		o.version = hex.EncodeToString(h.Sum(nil))
	}
	// Keep it only if the file did not change while it was read, and only
	// if a write that comes next is sure to change the key.
	if after, err := o.f.Stat(); err == nil && keyed && key.settled(began) {
		if k2, _ := s.keyOf(after); k2 == key {
			s.hashes.put(key, cachedFile{kind: o.kind, version: o.version})
		}
	}
	return nil
}

func (s *server) serveRaw(w http.ResponseWriter, r *http.Request) error {
	q, err := query(r)
	if err != nil {
		return err
	}
	root, err := s.rootParam(q)
	if err != nil {
		return err
	}
	p, err := pathParam(q)
	if err != nil {
		return err
	}
	o, err := fsRun(s, r.Context(), root.Path, func() (*openedFile, error) {
		rt, err := openRoot(root.Path)
		if err != nil {
			return nil, err
		}
		defer rt.Close()
		return s.openFile(rt, p, true)
	}, func(o *openedFile) { o.f.Close() })
	if err != nil {
		return err
	}
	defer o.f.Close()
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", "attachment")
	h.Set("Etag", `"`+o.version+`"`)
	h.Set("X-IDE-Kind", o.kind)
	// Several ranges would come back as multipart/byteranges, with a
	// different Content-Type. Send the whole file instead, as RFC 9110
	// allows.
	if strings.Contains(r.Header.Get("Range"), ",") {
		r.Header.Del("Range")
	}
	http.ServeContent(w, r, "", o.info.ModTime(), io.NewSectionReader(o.f, 0, o.info.Size()))
	return nil
}

// --- kinds and versions ---------------------------------------------------

// detectKind looks at the start of a file. complete says head is the whole
// file, so a multi-byte character cut off at the end is not expected.
func detectKind(head []byte, complete bool) string {
	if isImage(head) {
		return "image"
	}
	if bytes.IndexByte(head, 0) >= 0 {
		return "binary"
	}
	if utf8.Valid(head) {
		return "text"
	}
	if !complete {
		for i := 1; i <= 3 && i <= len(head); i++ {
			tail := head[len(head)-i:]
			if utf8.Valid(head[:len(head)-i]) && utf8.RuneStart(tail[0]) && !utf8.FullRune(tail) {
				return "text"
			}
		}
	}
	return "binary"
}

var heicBrands = map[string]bool{
	"heic": true, "heix": true, "heim": true, "heis": true,
	"hevc": true, "hevx": true, "hevm": true, "hevs": true,
	"mif1": true, "msf1": true,
}

func isImage(b []byte) bool {
	switch {
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		return true
	case bytes.HasPrefix(b, []byte{0xFF, 0xD8, 0xFF}):
		return true
	case bytes.HasPrefix(b, []byte("GIF87a")), bytes.HasPrefix(b, []byte("GIF89a")):
		return true
	case len(b) >= 12 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return true
	case len(b) >= 12 && string(b[4:8]) == "ftyp" && heicBrands[string(b[8:12])]:
		return true
	}
	return false
}

// fileKey is what the system says about a file without reading it. A
// different key means the file has changed. ctime is in it because nobody
// can set it: a write that keeps the size and puts the old mtime back, or
// a new file on a reused inode, still changes the key.
//
// The same key means the file is unchanged only once it is settled: file
// times move in steps, a few milliseconds on Linux, and two writes within
// one step leave the same times. Until then only the content can tell.
type fileKey struct {
	dev, ino uint64
	size     int64
	mtime    int64
	ctime    int64
	// owner, group and mode are what a save gives the new file. A chmod
	// changes ctime too, but not within one step of the clock.
	uid, gid, mode uint32
}

// clockStep is more than one step of any file system's clock: 2 s on FAT,
// 1 s on HFS+, some milliseconds on Linux.
const clockStep = 2500 * time.Millisecond

// settled says that a write to the file after now changes its key.
func (k fileKey) settled(now time.Time) bool {
	return max(k.mtime, k.ctime) < now.Add(-clockStep).UnixNano()
}

// sameContent says that nothing in the key speaks for a different content
// than o's: it is the same file, and only a chmod or the like, or a rename,
// has touched it, if anything.
func (k fileKey) sameContent(o fileKey) bool {
	return k.dev == o.dev && k.ino == o.ino && k.size == o.size && k.mtime == o.mtime
}

// sameAccess says that owner, group and mode are o's.
func (k fileKey) sameAccess(o fileKey) bool {
	return k.uid == o.uid && k.gid == o.gid && k.mode == o.mode
}

func (s *server) keyOf(fi fs.FileInfo) (fileKey, bool) {
	sys, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fileKey{}, false
	}
	return fileKey{
		dev:   uint64(sys.Dev),
		ino:   uint64(sys.Ino),
		size:  fi.Size(),
		mtime: s.fileTime(fi.ModTime().UnixNano()),
		ctime: s.fileTime(ctimeOf(sys)),
		uid:   sys.Uid,
		gid:   sys.Gid,
		mode:  uint32(sys.Mode),
	}, true
}

type cachedFile struct{ kind, version string }

// hashCache remembers the kind and version of recently read files, so
// /stat followed by /raw, or a repeated /raw with If-None-Match, reads the
// file once.
type hashCache struct {
	mu    sync.Mutex
	m     map[fileKey]cachedFile
	order []fileKey
}

const maxHashes = 512

func newHashCache() *hashCache { return &hashCache{m: map[fileKey]cachedFile{}} }

func (c *hashCache) get(k fileKey) (cachedFile, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[k]
	return v, ok
}

func (c *hashCache) put(k fileKey, v cachedFile) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.m[k]; ok {
		c.m[k] = v
		return
	}
	if len(c.order) >= maxHashes {
		delete(c.m, c.order[0])
		c.order = c.order[1:]
	}
	c.m[k] = v
	c.order = append(c.order, k)
}
