package files

import (
	"context"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"
)

// rankList scores the files lo..hi of l against q, on several cores, and
// returns the best limit paths, best first, and whether more matched.
// strip bytes of each folder path are left out of the matching (the folder
// /find was limited to and its '/'); the paths returned are whole.
//
// The scoring is fuzzyScore's, computed per path character instead of per
// query character, so that the state after a folder's path is computed
// once and carried into each of its files' names: most of a path is its
// folders. Matches inside generated or dependency folders (junkNames) come
// after all others.
func rankList(ctx context.Context, l *fileList, lo, hi, strip int, q string, limit int) ([]string, bool, error) {
	rq := newRankQuery(q)
	if len(rq.runes) == 0 || hi <= lo {
		return []string{}, false, nil
	}
	const chunk = 8192
	workers := min(runtime.GOMAXPROCS(0), (hi-lo+chunk-1)/chunk)
	var next atomic.Int64
	next.Store(int64(lo))
	var matched atomic.Int64
	heaps := make([][]hit, workers)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := newRanker(l, strip, rq, limit)
			for ctx.Err() == nil {
				a := int(next.Add(chunk)) - chunk
				if a >= hi {
					break
				}
				r.run(a, min(a+chunk, hi))
			}
			matched.Add(int64(r.matched))
			heaps[w] = r.top
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	var all []hit
	for _, h := range heaps {
		all = append(all, h...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].better(all[j]) })
	if len(all) > limit {
		all = all[:limit]
	}
	out := make([]string, len(all))
	for i, h := range all {
		out[i] = h.path
	}
	return out, matched.Load() > int64(limit), nil
}

// rankDirs scores the folders that hold the files lo..hi of l against q,
// best first, and returns at most limit paths without a trailing '/', and
// whether more folders matched. strip bytes of each folder path are left
// out of the matching (the folder searched and its '/'); the paths
// returned are whole.
//
// Every ancestor folder of a listed file's folder is a candidate, so a
// folder that holds only subfolders shows up too. Scoring is fuzzyScore's
// on the path below strip, and folders inside junkNames come after all
// others.
func rankDirs(ctx context.Context, l *fileList, lo, hi, strip int, q string, limit int) ([]string, bool, error) {
	rq := newRankQuery(q)
	if len(rq.runes) == 0 || hi <= lo || limit <= 0 {
		return []string{}, false, nil
	}
	seen := make(map[string]struct{})
	seenDir := make([]bool, len(l.dirs))
	top := make([]hit, 0, min(limit, 64))
	matched := 0
	var prev, cur []int
	for i := lo; i < hi; i++ {
		if (i-lo)&1023 == 0 && ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		d := l.fileDir[i]
		if seenDir[d] {
			continue
		}
		seenDir[d] = true
		full := strings.TrimSuffix(l.dirs[d], "/")
		if len(full) <= strip {
			continue
		}
		for end := 0; end <= len(full); {
			slash := len(full)
			if j := strings.IndexByte(full[end:], '/'); j >= 0 {
				slash = end + j
			}
			cand := full[:slash]
			if len(cand) > strip {
				if _, ok := seen[cand]; !ok {
					seen[cand] = struct{}{}
					lower := strings.ToLower(cand[strip:])
					if isSubsequence(rq.runes, lower) {
						buf := []rune(lower)
						if cap(prev) < len(buf) {
							prev = make([]int, len(buf))
							cur = make([]int, len(buf))
						}
						score := fuzzyScore(rq.runes, buf, prev[:len(buf)], cur[:len(buf)])
						matched++
						h := hit{path: cand, score: score, junk: lastJunk(cand+"/") >= int32(strip)}
						if len(top) < limit {
							top = append(top, h)
							dirHitUp(top, len(top)-1)
						} else if h.better(top[0]) {
							top[0] = h
							dirHitDown(top, 0)
						}
					}
				}
			}
			if slash == len(full) {
				break
			}
			end = slash + 1
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	sort.Slice(top, func(i, j int) bool { return top[i].better(top[j]) })
	out := make([]string, len(top))
	for i, h := range top {
		out[i] = h.path
	}
	return out, matched > limit, nil
}

// dirHitUp and dirHitDown keep a heap of hits with the worst on top.
func dirHitUp(h []hit, i int) {
	for i > 0 {
		p := (i - 1) / 2
		if !h[p].better(h[i]) {
			break
		}
		h[p], h[i] = h[i], h[p]
		i = p
	}
}

func dirHitDown(h []hit, i int) {
	n := len(h)
	for {
		w := i
		for _, c := range []int{2*i + 1, 2*i + 2} {
			if c < n && h[w].better(h[c]) {
				w = c
			}
		}
		if w == i {
			return
		}
		h[w], h[i] = h[i], h[w]
		i = w
	}
}

type rankQuery struct {
	runes []rune // lowercase, without spaces
	text  string // the same, as a string
	ascii bool
	bytes []byte // when ascii
	// at[c] lists the positions of byte c in bytes.
	at [256][]int32
	// For a query that is not ASCII: whether an ASCII path can match at
	// all. Only a few non-ASCII letters lower to ASCII (the Kelvin sign).
	needsNonASCII bool
}

func newRankQuery(q string) rankQuery {
	lower := strings.ToLower(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, q))
	rq := rankQuery{runes: []rune(lower), text: lower, ascii: isASCII(lower)}
	if rq.ascii {
		rq.bytes = []byte(lower)
		for i, c := range rq.bytes {
			rq.at[c] = append(rq.at[c], int32(i))
		}
	}
	for _, r := range rq.runes {
		if r >= utf8.RuneSelf {
			rq.needsNonASCII = true
		}
	}
	return rq
}

type hit struct {
	path  string
	score int
	junk  bool
}

// better orders hits: outside junk folders first, then by score, then
// shorter, then by path.
func (a hit) better(b hit) bool {
	if a.junk != b.junk {
		return !a.junk
	}
	if a.score != b.score {
		return a.score > b.score
	}
	if len(a.path) != len(b.path) {
		return len(a.path) < len(b.path)
	}
	return a.path < b.path
}

// ranker is one worker's state.
type ranker struct {
	l       *fileList
	strip   int
	q       rankQuery
	limit   int
	top     []hit // a heap with the worst on top
	matched int

	// The folder of the last file seen.
	dir      int
	rel      string // its path below strip
	relASCII bool
	junk     bool
	depth    int
	k        int // how much of the query the folder's path matches, greedily
	dirState dpState
	haveDP   bool
	st       dpState // scratch
	// For the rune path.
	prev, cur []int
	buf       []rune
}

func newRanker(l *fileList, strip int, q rankQuery, limit int) *ranker {
	r := &ranker{l: l, strip: strip, q: q, limit: limit, dir: -1}
	if q.ascii {
		r.dirState = newDPState(len(q.bytes))
		r.st = newDPState(len(q.bytes))
	}
	return r
}

func (r *ranker) run(lo, hi int) {
	l := r.l
	for i := lo; i < hi; i++ {
		if d := int(l.fileDir[i]); d != r.dir {
			r.enterDir(d)
		}
		name := l.name(i)
		var score int
		var ok bool
		if r.q.ascii && r.relASCII {
			score, ok = r.scoreASCII(name)
		} else {
			score, ok = r.scoreRunes(name)
		}
		if !ok {
			continue
		}
		r.matched++
		r.offer(i, score)
	}
}

func (r *ranker) enterDir(d int) {
	r.dir = d
	full := r.l.dirs[d]
	r.rel = full[min(r.strip, len(full)):]
	r.relASCII = r.l.dirASCII[d]
	r.junk = int(r.l.dirJunk[d]) >= r.strip
	r.depth = strings.Count(r.rel, "/")
	r.haveDP = false
	r.k = 0
	if r.q.ascii && r.relASCII {
		q := r.q.bytes
		for i := 0; i < len(r.rel) && r.k < len(q); i++ {
			if lowerASCII(r.rel[i]) == q[r.k] {
				r.k++
			}
		}
	}
}

func lowerASCII(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

// scoreASCII scores rel+name when both and the query are ASCII; a name
// that is not falls back to the rune path.
func (r *ranker) scoreASCII(name []byte) (int, bool) {
	q := r.q.bytes
	k := r.k
	for _, c := range name {
		if c >= utf8.RuneSelf {
			return r.scoreRunes(name)
		}
		if k < len(q) && lowerASCII(c) == q[k] {
			k++
		}
	}
	if k < len(q) {
		return 0, false
	}
	if !r.haveDP {
		r.dirState.reset()
		for j := 0; j < len(r.rel); j++ {
			at := r.q.at[lowerASCII(r.rel[j])]
			if len(at) == 0 {
				r.dirState.skip()
				continue
			}
			var prev byte
			if j > 0 {
				prev = r.rel[j-1]
			}
			r.dirState.step(at, bonusAt(j, len(r.rel), prev))
		}
		r.haveDP = true
	}
	st := &r.st
	st.copyFrom(&r.dirState)
	nameStart := len(r.rel)
	for t, c := range name {
		at := r.q.at[lowerASCII(c)]
		if len(at) == 0 {
			st.skip()
			continue
		}
		j := nameStart + t
		var prev byte
		if j > 0 {
			if t > 0 {
				prev = name[t-1]
			} else {
				prev = r.rel[j-1]
			}
		}
		st.step(at, bonusAt(j, nameStart, prev))
	}
	score := int(st.best) - depthCost*r.depth
	switch {
	case len(name) == len(q) && equalFoldASCII(name, q):
		score += scoreExactName
	case len(name) > len(q) && equalFoldASCII(name[:len(q)], q):
		score += scoreNamePrefix
	}
	return score, true
}

func equalFoldASCII(a, lowerB []byte) bool {
	for i := range a {
		if lowerASCII(a[i]) != lowerB[i] {
			return false
		}
	}
	return true
}

// bonusAt is fuzzyScore's bonus for a match at j.
func bonusAt(j, nameStart int, prev byte) int32 {
	b := int32(scoreMatch)
	if j >= nameStart {
		b += scoreInName
	}
	switch {
	case j == 0 || j == nameStart:
		b += scoreStart
	case prev == '/':
		b += scoreAfterSlash
	case prev == '_' || prev == '-' || prev == '.' || prev == ' ':
		b += scoreAfterSep
	}
	return b
}

// scoreRunes is the general path: the whole relative path, lowercased
// with Unicode rules, through fuzzyScore.
func (r *ranker) scoreRunes(name []byte) (int, bool) {
	if r.q.needsNonASCII && r.relASCII && isASCIIBytes(name) {
		return 0, false
	}
	lower := strings.ToLower(r.rel + string(name))
	if !isSubsequence(r.q.runes, lower) {
		return 0, false
	}
	r.buf = append(r.buf[:0], []rune(lower)...)
	if cap(r.prev) < len(r.buf) {
		r.prev, r.cur = make([]int, len(r.buf)), make([]int, len(r.buf))
	}
	return fuzzyScore(r.q.runes, r.buf, r.prev[:len(r.buf)], r.cur[:len(r.buf)]), true
}

func isASCIIBytes(b []byte) bool {
	for _, c := range b {
		if c >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// offer keeps file i if it is among the best limit so far.
func (r *ranker) offer(i, score int) {
	if len(r.top) == r.limit {
		w := r.top[0]
		if w.junk != r.junk {
			if r.junk {
				return
			}
		} else if score < w.score {
			return
		} else if score == w.score {
			// A tie: decided by length, then by path.
			n := len(r.l.dirs[r.dir]) + len(r.l.name(i))
			if n > len(w.path) {
				return
			}
		}
	}
	h := hit{path: r.l.path(i), score: score, junk: r.junk}
	if len(r.top) < r.limit {
		r.top = append(r.top, h)
		r.up(len(r.top) - 1)
		return
	}
	if !h.better(r.top[0]) {
		return
	}
	r.top[0] = h
	r.down(0)
}

// The heap keeps the worst hit at the top.
func (r *ranker) up(i int) {
	for i > 0 {
		p := (i - 1) / 2
		if !r.top[p].better(r.top[i]) {
			break
		}
		r.top[p], r.top[i] = r.top[i], r.top[p]
		i = p
	}
}

func (r *ranker) down(i int) {
	n := len(r.top)
	for {
		w := i
		for _, c := range []int{2*i + 1, 2*i + 2} {
			if c < n && r.top[w].better(r.top[c]) {
				w = c
			}
		}
		if w == i {
			return
		}
		r.top[w], r.top[i] = r.top[i], r.top[w]
		i = w
	}
}

// dpState is fuzzyScore's table, one path character at a time: for each
// query position i, the best score of a placement of q[:i+1] that ends
// at the last character (m), and the best one that a gap after it could
// still extend (g).
//
// A step only changes m where the character is in the query, and lowers
// every g by gapExtend; so m is kept sparse (the positions set in it are
// listed), and g is stored plus off, which a step raises instead of
// lowering each g. A step then costs about how often its character is in
// the query, not the query's length: what makes a long query over a
// big tree fast.
type dpState struct {
	g       []int32 // g[i] + off; negInf32 when no placement
	off     int32
	m, m2   []int32 // negInf32 except at the positions in mi
	mi, mi2 []int32
	best    int32
}

const negInf32 = -1 << 29

func newDPState(n int) dpState {
	s := dpState{
		g:   make([]int32, n),
		m:   make([]int32, n),
		m2:  make([]int32, n),
		mi:  make([]int32, 0, n),
		mi2: make([]int32, 0, n),
	}
	for i := range s.m {
		s.m[i], s.m2[i] = negInf32, negInf32
	}
	s.reset()
	return s
}

func (s *dpState) reset() {
	for i := range s.g {
		s.g[i] = negInf32
	}
	s.off = 0
	for _, i := range s.mi {
		s.m[i] = negInf32
	}
	s.mi = s.mi[:0]
	s.best = negInf32
}

func (s *dpState) copyFrom(o *dpState) {
	copy(s.g, o.g)
	s.off = o.off
	for _, i := range s.mi {
		s.m[i] = negInf32
	}
	s.mi = append(s.mi[:0], o.mi...)
	for _, i := range o.mi {
		s.m[i] = o.m[i]
	}
	s.best = o.best
}

// step takes the next path character, whose match is worth b; at lists
// the query positions holding that character.
func (s *dpState) step(at []int32, b int32) {
	n := int32(len(s.g))
	m2, mi2 := s.m2, s.mi2[:0]
	for _, i := range at {
		v := int32(negInf32)
		if i == 0 {
			v = b
		} else {
			best := int32(negInf32)
			if g := s.g[i]; g != negInf32 {
				best = g - s.off
			}
			if m := s.m[i-1]; m != negInf32 {
				best = max(best, m+scoreConsec)
			}
			if best != negInf32 {
				v = best + b
			}
		}
		if v != negInf32 {
			m2[i] = v
			mi2 = append(mi2, i)
		}
	}
	// Every g loses gapExtend; one that a placement ending here can
	// start is at least that placement less gapOpen.
	s.off += gapExtend
	for _, k := range s.mi {
		if k+1 < n {
			c := s.m[k] - gapOpen + s.off
			if g := s.g[k+1]; g == negInf32 || c > g {
				s.g[k+1] = c
			}
		}
		s.m[k] = negInf32
	}
	s.m, s.m2 = m2, s.m
	s.mi, s.mi2 = mi2, s.mi
	if v := s.m[n-1]; v != negInf32 {
		s.best = max(s.best, v)
	}
}

// skip is step for a character that is not in the query.
func (s *dpState) skip() {
	if len(s.mi) == 0 {
		s.off += gapExtend
		return
	}
	s.step(nil, 0)
}
