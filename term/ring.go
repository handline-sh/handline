package term

// ring keeps the last max bytes of a stream whose bytes are numbered from
// 0. It starts small and grows to max, so an idle session costs little.
// Not safe for concurrent use; the session's lock guards it.
type ring struct {
	buf []byte
	max int
	end int64 // offset of the next byte to be written
}

func newRing(max int) *ring {
	return &ring{max: max}
}

// start is the offset of the oldest byte still kept.
func (r *ring) start() int64 {
	if r.end > int64(r.max) {
		return r.end - int64(r.max)
	}
	return 0
}

func (r *ring) write(p []byte) {
	if len(p) >= r.max {
		r.end += int64(len(p) - r.max)
		p = p[len(p)-r.max:]
	}
	// Grow until full; offsets below max sit at their own index.
	if len(r.buf) < r.max {
		need := int(r.end) + len(p)
		if need <= r.max {
			if need > cap(r.buf) {
				c := max(2*cap(r.buf), need, 4096)
				c = min(c, r.max)
				nb := make([]byte, len(r.buf), c)
				copy(nb, r.buf)
				r.buf = nb
			}
			r.buf = append(r.buf, p...)
			r.end += int64(len(p))
			return
		}
		// This write fills it: switch to the full, wrapping layout.
		nb := make([]byte, r.max)
		copy(nb, r.buf)
		r.buf = nb
	}
	for len(p) > 0 {
		i := int(r.end % int64(r.max))
		n := copy(r.buf[i:], p)
		p = p[n:]
		r.end += int64(n)
	}
}

// read copies bytes from offset from into dst and returns how many. from
// must be in [start, end].
func (r *ring) read(from int64, dst []byte) int {
	if from < r.start() || from >= r.end {
		return 0
	}
	n := 0
	for n < len(dst) && from < r.end {
		i := int(from % int64(r.max))
		if len(r.buf) < r.max {
			i = int(from)
		}
		stop := len(r.buf)
		if left := r.end - from; int64(stop-i) > left {
			stop = i + int(left)
		}
		k := copy(dst[n:], r.buf[i:stop])
		n += k
		from += int64(k)
	}
	return n
}
