package term

import (
	"bytes"
	"math/rand"
	"strings"
	"testing"
	"unicode/utf8"
)

func feedAll(t *tracker, s string, chunk int) bool {
	changed := false
	b := []byte(s)
	for len(b) > 0 {
		n := min(chunk, len(b))
		if t.feed(b[:n]) {
			changed = true
		}
		b = b[n:]
	}
	return changed
}

func TestTrackerModes(t *testing.T) {
	for _, chunk := range []int{1, 2, 3, 1000} {
		tr := newTracker()
		feedAll(tr, "\x1b[?1049h\x1b[?1h\x1b=\x1b[?2004h\x1b[?1000;1006h\x1b[?25l\x1b[?1004h", chunk)
		want := modes{alt: 1049, appCursor: true, appKeypad: true, paste: true, mouse: 1000, mouseEnc: 1006, hideCursor: true, focus: true}
		if tr.modes != want {
			t.Fatalf("chunk %d: %+v", chunk, tr.modes)
		}
		seq := tr.modes.sequence()
		for _, s := range []string{"\x1b[?1049h", "\x1b[?1h", "\x1b=", "\x1b[?2004h", "\x1b[?1000h", "\x1b[?1006h", "\x1b[?25l", "\x1b[?1004h"} {
			if !strings.Contains(seq, s) {
				t.Fatalf("sequence %q lacks %q", seq, s)
			}
		}
		// Feeding the sequence to a fresh tracker gives the same modes.
		tr2 := newTracker()
		feedAll(tr2, seq, chunk)
		if tr2.modes != tr.modes {
			t.Fatalf("round trip %+v", tr2.modes)
		}
		feedAll(tr, "\x1b[?1049l\x1b[?1l\x1b>\x1b[?2004l\x1b[?1000l\x1b[?1006l\x1b[?25h\x1b[?1004l", chunk)
		if tr.modes != (modes{}) {
			t.Fatalf("after reset: %+v", tr.modes)
		}
		feedAll(tr, "\x1b[?47h\x1b[?1002h", chunk)
		feedAll(tr, "\x1bc", chunk)
		if tr.modes != (modes{}) {
			t.Fatalf("after RIS: %+v", tr.modes)
		}
	}
}

func TestTrackerIgnoresInsideStrings(t *testing.T) {
	tr := newTracker()
	// What looks like a mode change inside an OSC, a DCS or an APC does
	// not count; CAN ends a sequence. (An ESC would end the string, as it
	// does in a terminal.)
	feedAll(tr, "\x1b]0;[?1049h\x07\x1bPq[?1h#\x9b?1h\x1b\\\x1b_[?25l\x1b\\\x1b[?10\x1849h", 1)
	if tr.modes != (modes{}) {
		t.Fatalf("%+v", tr.modes)
	}
}

func TestTrackerTitle(t *testing.T) {
	tr := newTracker()
	if !feedAll(tr, "a\x1b]0;hello 世界\x07b", 1) || tr.title != "hello 世界" {
		t.Fatalf("title %q", tr.title)
	}
	if feedAll(tr, "\x1b]2;hello 世界\x1b\\", 1) {
		t.Fatal("same title reported as changed")
	}
	if !feedAll(tr, "\x1b]2;x\x01y\xff\x1b\\", 1) || tr.title != "xy�" {
		t.Fatalf("title %q", tr.title)
	}
	feedAll(tr, "\x1b]1;icon\x07\x1b]7;file:///tmp\x07", 1)
	if tr.title != "xy�" {
		t.Fatalf("OSC 1 or 7 taken as title: %q", tr.title)
	}
	long := strings.Repeat("長", 1000)
	feedAll(tr, "\x1b]0;"+long+"\x07", 7)
	if len(tr.title) > maxTitle || !utf8.ValidString(tr.title) {
		t.Fatalf("long title %d bytes", len(tr.title))
	}
}

// Every checkpoint is a safe place to start: a fresh tracker fed from
// there, starting with the checkpoint's modes, ends in the same modes as
// one that saw everything, and the output from there is valid UTF-8 at its
// start.
func TestCheckpoints(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	pieces := []string{"plain text ", "中文字", "\r\n", "\x1b[1;31m", "\x1b[0m", "\x1b]0;t\x07", "\x1b[?1049h", "\x1b[?1049l",
		"\x1b[?1h", "\x1b[?1l", "\x1b[?2004h", "\x1b[?2004l", "\x1bP" + strings.Repeat("q", 300) + "\x1b\\", "😀", "\x1b=", "\x1b>"}
	var stream []byte
	for len(stream) < 200<<10 {
		stream = append(stream, pieces[r.Intn(len(pieces))]...)
	}
	full := newTracker()
	for b := stream; len(b) > 0; {
		n := min(len(b), 1+r.Intn(5000))
		full.feed(b[:n])
		b = b[n:]
	}
	if len(full.checkpoints) < 20 {
		t.Fatalf("only %d checkpoints", len(full.checkpoints))
	}
	prev := int64(-1)
	for _, cp := range full.checkpoints {
		if cp.off <= prev {
			t.Fatal("checkpoints out of order")
		}
		prev = cp.off
		rest := stream[cp.off:]
		if len(rest) > 0 && !utf8.RuneStart(rest[0]) {
			t.Fatalf("checkpoint %d inside a character", cp.off)
		}
		tr := newTracker()
		tr.feed([]byte(cp.modes.sequence()))
		tr.feed(rest)
		if tr.modes != full.modes {
			t.Fatalf("from checkpoint %d: %+v, want %+v", cp.off, tr.modes, full.modes)
		}
		// And it was safe there: no partial sequence before it.
		pre := newTracker()
		pre.feed(stream[:cp.off])
		if !pre.safe() {
			t.Fatalf("checkpoint %d inside a sequence", cp.off)
		}
	}
	// Most checkpoints follow a newline.
	nl := 0
	for _, cp := range full.checkpoints[1:] {
		if stream[cp.off-1] == '\n' {
			nl++
		}
	}
	if nl < len(full.checkpoints)/2 {
		t.Fatalf("%d of %d checkpoints after a newline", nl, len(full.checkpoints))
	}
	full.prune(100 << 10)
	if off, _ := full.resume(100 << 10); off < 100<<10 || off > 100<<10+3*checkpointEvery {
		t.Fatalf("resume at %d", off)
	}
}

// A program that only moves the cursor and writes sequences, with no plain
// character in between, has safe places too.
func TestCheckpointsBetweenSequences(t *testing.T) {
	tr := newTracker()
	one := "\x1b[12;34H"
	tr.feed([]byte(strings.Repeat(one, 40<<10/len(one))))
	if len(tr.checkpoints) < 4 {
		t.Fatalf("%d checkpoints", len(tr.checkpoints))
	}
	for _, cp := range tr.checkpoints {
		if cp.off%int64(len(one)) != 0 {
			t.Fatalf("checkpoint %d inside a sequence", cp.off)
		}
	}
}

func TestResumeWithoutCheckpoint(t *testing.T) {
	tr := newTracker()
	tr.feed([]byte("\x1b[?1049h\x1bP" + strings.Repeat("x", 50000)))
	tr.prune(1000)
	off, m := tr.resume(1000)
	if off != tr.off || m.alt != 1049 {
		t.Fatalf("%d %+v", off, m)
	}
}

func BenchmarkTracker(b *testing.B) {
	data := bytes.Repeat([]byte("y\n\x1b[1mbold\x1b[0m 中文\n"), 4096)
	tr := newTracker()
	b.SetBytes(int64(len(data)))
	for i := 0; i < b.N; i++ {
		tr.feed(data)
		tr.prune(tr.off - (2 << 20))
	}
}
