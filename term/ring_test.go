package term

import (
	"bytes"
	"math/rand"
	"strings"
	"testing"
)

func TestRing(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for _, size := range []int{1, 7, 64, 4096} {
		rg := newRing(size)
		var all []byte
		for i := 0; i < 400; i++ {
			n := r.Intn(3 * size)
			p := make([]byte, n)
			r.Read(p)
			rg.write(p)
			all = append(all, p...)
			if rg.end != int64(len(all)) {
				t.Fatalf("end %d, want %d", rg.end, len(all))
			}
			start := rg.start()
			if want := int64(max(0, len(all)-size)); start != want {
				t.Fatalf("start %d, want %d", start, want)
			}
			// Every slice of what is kept reads back.
			for k := 0; k < 5; k++ {
				from := start + int64(r.Intn(int(rg.end-start)+1))
				buf := make([]byte, r.Intn(size+2)+1)
				got := rg.read(from, buf)
				want := all[from:min(int64(len(all)), from+int64(len(buf)))]
				if !bytes.Equal(buf[:got], want) {
					t.Fatalf("size %d read(%d, %d): got %d bytes, want %d", size, from, len(buf), got, len(want))
				}
			}
			if start > 0 && rg.read(start-1, make([]byte, 4)) != 0 {
				t.Fatal("read before start")
			}
		}
		if len(rg.buf) > size {
			t.Fatalf("buffer grew to %d", len(rg.buf))
		}
	}
}

func TestRingGrowsLazily(t *testing.T) {
	rg := newRing(2 << 20)
	rg.write([]byte(strings.Repeat("x", 100)))
	if cap(rg.buf) > 8192 {
		t.Fatalf("idle ring holds %d bytes", cap(rg.buf))
	}
}
