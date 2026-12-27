package files

import (
	"bufio"
	"context"
	"runtime/debug"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// A file list holds up to 1.5 million paths, so it is kept compact: each
// folder's path once, each file as its folder's index and its name in one
// byte arena. Around 30 bytes a file for a tree like a large workspace.

type fileList struct {
	dirs     []string // folder paths relative to the root, ending in '/'; "" for the root
	dirJunk  []int32  // where the last generated or dependency folder in dirs[i] starts, or -1
	dirASCII []bool
	fileDir  []uint32 // the folder of each file
	nameOff  []uint32 // names[nameOff[i]:nameOff[i+1]] is file i's name
	names    []byte

	// sorted: files are grouped by folder and folders sorted by path, so a
	// folder's files, with everything below it, are one range.
	sorted    bool
	dirFirst  []uint32 // when sorted: dirs[d]'s files start at dirFirst[d]
	truncated bool     // over the limit, out of time, or still being built
	built     time.Time
	took      time.Duration
}

func (l *fileList) len() int { return len(l.fileDir) }

func (l *fileList) name(i int) []byte { return l.names[l.nameOff[i]:l.nameOff[i+1]] }

func (l *fileList) path(i int) string {
	return l.dirs[l.fileDir[i]] + string(l.name(i))
}

// bytes estimates the memory the list holds.
func (l *fileList) bytes() int {
	n := len(l.names) + 4*len(l.nameOff) + 4*len(l.fileDir) + 4*len(l.dirFirst) + 21*len(l.dirs)
	for _, d := range l.dirs {
		n += len(d)
	}
	return n
}

// junkNames are folders of generated files and dependencies. Matches in
// them rank below all others, so a project's own files come first.
var junkNames = map[string]bool{
	"node_modules": true, "pods": true, "deriveddata": true, ".build": true, "venv": true, ".venv": true,
	"__pycache__": true, "target": true, "dist": true, "build": true,
}

// lastJunk is where the last junk folder in dir starts, or -1.
func lastJunk(dir string) int32 {
	last := int32(-1)
	start := 0
	for i := 0; i < len(dir); i++ {
		if dir[i] == '/' {
			if junkNames[strings.ToLower(dir[start:i])] {
				last = int32(start)
			}
			start = i + 1
		}
	}
	return last
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// listBuilder makes a list from rg's output. While it runs, readers can
// take what is there so far: the builder only appends, and publishes a
// view of the prefix it has written every few thousand files.
type listBuilder struct {
	l        fileList
	dirIndex map[string]uint32
	partial  atomic.Pointer[fileList]
	max      int
}

func newListBuilder(max int) *listBuilder {
	b := &listBuilder{dirIndex: map[string]uint32{}, max: max}
	b.l.nameOff = []uint32{0}
	return b
}

// add takes one root-relative path. It reports false once the list is
// full.
func (b *listBuilder) add(p []byte) bool {
	if b.l.len() >= b.max {
		b.l.truncated = true
		return false
	}
	slash := -1
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			slash = i
			break
		}
	}
	dir, name := p[:slash+1], p[slash+1:]
	if len(name) == 0 {
		return true
	}
	d, ok := b.dirIndex[string(dir)]
	if !ok {
		ds := string(dir)
		d = uint32(len(b.l.dirs))
		b.dirIndex[ds] = d
		b.l.dirs = append(b.l.dirs, ds)
		b.l.dirJunk = append(b.l.dirJunk, lastJunk(ds))
		b.l.dirASCII = append(b.l.dirASCII, isASCII(ds))
	}
	b.l.fileDir = append(b.l.fileDir, d)
	b.l.names = append(b.l.names, name...)
	b.l.nameOff = append(b.l.nameOff, uint32(len(b.l.names)))
	if b.l.len()%4096 == 0 {
		b.publish()
	}
	return true
}

// publish makes the files so far visible to snapshot.
func (b *listBuilder) publish() {
	nd, nf := len(b.l.dirs), b.l.len()
	b.partial.Store(&fileList{
		dirs:      b.l.dirs[:nd:nd],
		dirJunk:   b.l.dirJunk[:nd:nd],
		dirASCII:  b.l.dirASCII[:nd:nd],
		fileDir:   b.l.fileDir[:nf:nf],
		nameOff:   b.l.nameOff[: nf+1 : nf+1],
		names:     b.l.names[:b.l.nameOff[nf]:b.l.nameOff[nf]],
		truncated: true,
	})
}

// snapshot is what has been listed so far, marked truncated.
func (b *listBuilder) snapshot() *fileList {
	if p := b.partial.Load(); p != nil {
		return p
	}
	return &fileList{nameOff: []uint32{0}, truncated: true}
}

// finish sorts the folders and groups the files by folder, so that the
// files below a folder are one range, and drops the builder's index.
func (b *listBuilder) finish(started time.Time, now time.Time) *fileList {
	src := &b.l
	nd := len(src.dirs)
	order := make([]uint32, nd)
	for i := range order {
		order[i] = uint32(i)
	}
	sort.Slice(order, func(i, j int) bool { return src.dirs[order[i]] < src.dirs[order[j]] })
	rank := make([]uint32, nd)
	for r, d := range order {
		rank[d] = uint32(r)
	}
	out := &fileList{
		dirs:      make([]string, nd),
		dirJunk:   make([]int32, nd),
		dirASCII:  make([]bool, nd),
		dirFirst:  make([]uint32, nd+1),
		fileDir:   make([]uint32, src.len()),
		nameOff:   make([]uint32, src.len()+1),
		names:     make([]byte, len(src.names)),
		sorted:    true,
		truncated: src.truncated,
		built:     now,
		took:      now.Sub(started),
	}
	for r, d := range order {
		out.dirs[r] = src.dirs[d]
		out.dirJunk[r] = src.dirJunk[d]
		out.dirASCII[r] = src.dirASCII[d]
	}
	for _, d := range src.fileDir {
		out.dirFirst[rank[d]+1]++
	}
	for r := 0; r < nd; r++ {
		out.dirFirst[r+1] += out.dirFirst[r]
	}
	next := append([]uint32(nil), out.dirFirst[:nd]...)
	// Place each file, then lay the names out in the new order.
	pos := make([]uint32, src.len())
	for i, d := range src.fileDir {
		r := rank[d]
		pos[i] = next[r]
		out.fileDir[next[r]] = r
		next[r]++
	}
	sizes := out.nameOff[1:]
	for i := range src.fileDir {
		sizes[pos[i]] = src.nameOff[i+1] - src.nameOff[i]
	}
	for i := 1; i < len(out.nameOff); i++ {
		out.nameOff[i] += out.nameOff[i-1]
	}
	for i := range src.fileDir {
		copy(out.names[out.nameOff[pos[i]]:], src.names[src.nameOff[i]:src.nameOff[i+1]])
	}
	b.l = fileList{}
	b.dirIndex = nil
	return out
}

// dirRange gives the files in folder sub (root-relative, without a
// trailing '/') and below it. The list must be sorted.
func (l *fileList) dirRange(sub string) (lo, hi int) {
	if sub == "" {
		return 0, l.len()
	}
	prefix := sub + "/"
	a := sort.SearchStrings(l.dirs, prefix)
	b := a
	for b < len(l.dirs) && strings.HasPrefix(l.dirs[b], prefix) {
		b++
	}
	return int(l.dirFirst[a]), int(l.dirFirst[b])
}

// --- lists by root and folder ---------------------------------------------

type listKey struct {
	root string // the root's path
	sub  string // "" for the whole root, else a folder in it
}

type cachedList struct {
	cur      *fileList // the last complete build
	building *listBuild
	lastUsed time.Time
	// stale is set when a file was made in the root since cur was started.
	stale bool
}

type listBuild struct {
	done chan struct{}
	b    *listBuilder
	list *fileList
	err  error
}

const (
	// listFirstWait is how long /find waits for a list being built for
	// the first time before it answers with what is there.
	listFirstWait = 3 * time.Second
	// listIdle is how long a list nobody uses is kept.
	listIdle = 5 * time.Minute
	// listTimeout bounds one listing.
	listTimeout = 60 * time.Second
	// quickList is how fast a root must have listed to be listed again
	// as soon as a file is made in it.
	quickList = time.Second
)

// fresh reports whether l is recent enough to use without building it
// again in the background. A list that took long to make is remade less
// often.
func (s *searcher) fresh(l *fileList, now time.Time) bool {
	return now.Sub(l.built) <= max(s.listTTL, 30*l.took)
}

// oldLocked reports whether e's list should be made again.
func (s *searcher) oldLocked(e *cachedList, now time.Time) bool {
	return e.stale || !s.fresh(e.cur, now)
}

// markStale is called after a file was made in rootPath. Its lists count
// as old, so the next search lists the root again; a root that lists
// quickly is listed again at once, so the file shows without waiting for
// the list to age. Replacing a file changes no name and does not come
// here.
func (s *searcher) markStale(rootPath string) {
	if s.rg == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, e := range s.lists {
		if k.root != rootPath {
			continue
		}
		e.stale = true
		if k.sub == "" && e.cur != nil && e.cur.took < quickList && e.building == nil && s.acquire() {
			s.startBuildLocked(k, e)
		}
	}
}

// list returns the list for key: the last complete one, built again in the
// background when it is old (stale while revalidate), or, the first time,
// the finished list if it comes within wait, else what has been listed so
// far, marked truncated. Builds are not tied to any one request.
func (s *searcher) list(ctx context.Context, key listKey, wait time.Duration) (*fileList, error) {
	if s.rg == "" {
		return nil, errNoRg
	}
	s.mu.Lock()
	now := s.now()
	e := s.entryLocked(key, now)
	if e.cur != nil {
		if s.oldLocked(e, now) && e.building == nil && s.acquire() {
			s.startBuildLocked(key, e)
		}
		l := e.cur
		s.mu.Unlock()
		return l, nil
	}
	if e.building == nil {
		if !s.acquire() {
			s.mu.Unlock()
			return nil, errBusy
		}
		s.startBuildLocked(key, e)
	}
	bd := e.building
	s.mu.Unlock()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-bd.done:
		if bd.err != nil {
			return nil, bd.err
		}
		return bd.list, nil
	case <-timer.C:
		select {
		case <-bd.done:
			if bd.err != nil {
				return nil, bd.err
			}
			return bd.list, nil
		default:
		}
		return bd.b.snapshot(), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// complete returns the root's list if it has a complete one, building it
// again in the background when old.
func (s *searcher) complete(rootPath string) *fileList {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := listKey{root: rootPath}
	e, ok := s.lists[key]
	if !ok || e.cur == nil || e.cur.truncated {
		return nil
	}
	now := s.now()
	e.lastUsed = now
	if s.oldLocked(e, now) && e.building == nil && s.acquire() {
		s.startBuildLocked(key, e)
	}
	return e.cur
}

// prewarm starts building a root's list, or building it again when old,
// if a search slot is free: /roots and /list call it, so that the first
// search finds the list ready.
func (s *searcher) prewarm(rootPath string) {
	if s.rg == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := listKey{root: rootPath}
	now := s.now()
	e := s.entryLocked(key, now)
	if e.building == nil && (e.cur == nil || s.oldLocked(e, now)) && s.acquire() {
		s.startBuildLocked(key, e)
	}
}

func (s *searcher) entryLocked(key listKey, now time.Time) *cachedList {
	e, ok := s.lists[key]
	if !ok {
		e = &cachedList{}
		s.lists[key] = e
		s.scheduleJanitorLocked()
	}
	e.lastUsed = now
	return e
}

// startBuildLocked runs rg for key; the caller holds a search slot, which
// the build gives back when rg has ended.
func (s *searcher) startBuildLocked(key listKey, e *cachedList) {
	bd := &listBuild{done: make(chan struct{}), b: newListBuilder(s.maxList)}
	e.building = bd
	// A file made from now on may be missed by this build; one made
	// before is in it.
	e.stale = false
	go func() {
		list, err := s.buildList(key, bd.b)
		s.mu.Lock()
		bd.list, bd.err = list, err
		if e.building == bd {
			e.building = nil
		}
		if err == nil {
			e.cur = list
		}
		s.mu.Unlock()
		close(bd.done)
		// A big build leaves as much garbage as the list itself (the
		// builder's arrays, the list it replaces); give that memory
		// back now rather than over the next minutes.
		if list != nil && list.len() >= 100_000 {
			debug.FreeOSMemory()
		}
	}()
}

func (s *searcher) buildList(key listKey, b *listBuilder) (list *fileList, err error) {
	defer func() {
		if p := recover(); p != nil {
			s.logger.Printf("panic while listing files: %T\n%s", p, debug.Stack())
			list, err = nil, errInternal
		}
	}()
	started := s.now()
	ctx, cancel := context.WithTimeout(context.Background(), s.listTimeout)
	defer cancel()
	target := "."
	if key.sub != "" {
		target = key.sub
	}
	args := append(append([]string{"--files", "--null"}, commonArgs...), skipGlobs(s.home, key.root, target)...)
	cmd := s.command(ctx, key.root, append(args, "--", target)...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		s.release()
		return nil, errInternal
	}
	if err := cmd.Start(); err != nil {
		s.release()
		s.logger.Printf("could not run rg: %v", err)
		return nil, errNoRg
	}
	r := bufio.NewReaderSize(stdout, 64<<10)
	for {
		chunk, err := r.ReadSlice(0)
		if err == bufio.ErrBufferFull {
			// A path over 64 KB: skip it.
			for err == bufio.ErrBufferFull {
				_, err = r.ReadSlice(0)
			}
			continue
		}
		if err != nil {
			break
		}
		p := chunk[:len(chunk)-1]
		for len(p) >= 2 && p[0] == '.' && p[1] == '/' {
			p = p[2:]
		}
		if len(p) == 0 || !utf8.Valid(p) {
			continue
		}
		if !b.add(p) {
			break
		}
	}
	if ctx.Err() != nil {
		b.l.truncated = true
	}
	cancel()
	// Waiting can outlast the answer if rg is stuck in the kernel; the
	// slot stays taken until it really ends.
	go func() {
		_ = cmd.Wait()
		s.release()
	}()
	list = b.finish(started, s.now())
	// Big lists are what cost time and memory; their numbers (never their
	// folder) show in the log.
	if list.len() >= 100_000 {
		note := ""
		if list.truncated {
			note = ", cut short"
		}
		s.logger.Printf("listed %d files in %v, %d MB%s", list.len(), list.took.Round(time.Millisecond), list.bytes()>>20, note)
	}
	return list, nil
}

// scheduleJanitorLocked makes sure lists nobody uses are dropped.
func (s *searcher) scheduleJanitorLocked() {
	if s.janitor != nil {
		return
	}
	s.janitor = time.AfterFunc(time.Minute, func() {
		s.mu.Lock()
		s.janitor = nil
		s.mu.Unlock()
		s.evict(s.now())
	})
}

// evict drops the lists not used since listIdle before now. Memory goes
// back to the system at once when a big one went.
func (s *searcher) evict(now time.Time) {
	s.mu.Lock()
	freed := 0
	for k, e := range s.lists {
		if e.building == nil && now.Sub(e.lastUsed) > s.listIdle {
			if e.cur != nil {
				freed += e.cur.len()
			}
			delete(s.lists, k)
		}
	}
	if len(s.lists) > 0 {
		s.scheduleJanitorLocked()
	}
	s.mu.Unlock()
	if freed > 100_000 {
		debug.FreeOSMemory()
	}
}
