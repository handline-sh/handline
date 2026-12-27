package term

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The service does not emulate a terminal. It follows just enough of the
// output to know two things a client needs after its replay was cut short
// (the oldest output fell out of the ring):
//
//   - modes the program set that the replay may no longer contain, such as
//     the switch to the alternate screen that vim, less, htop or tmux make
//     once at start, the cursor-key and keypad modes, mouse reporting,
//     bracketed paste and a hidden cursor;
//   - places where the replay can start without landing inside a UTF-8
//     character or an escape sequence.
//
// Every few KiB of output, at such a place, it notes the offset and the
// modes in force there (a checkpoint). A replay that cannot start at the
// requested offset starts at the oldest checkpoint still in the ring,
// preceded by escape sequences that put the modes back.
//
// It also picks up the window title from OSC 0 and 2.

// modes is the part of the terminal state that survives a redraw and is
// set rarely, so it is likely to be gone from the ring.
type modes struct {
	alt        int // 0, or the private mode that switched: 47, 1047 or 1049
	appCursor  bool
	appKeypad  bool
	hideCursor bool
	mouse      int // 0, 9, 1000, 1001, 1002 or 1003
	mouseEnc   int // 0, 1005, 1006 or 1015
	focus      bool
	paste      bool
}

// sequence gives escape sequences that set m on a terminal in its initial
// state.
func (m modes) sequence() string {
	var b strings.Builder
	set := func(n int) {
		b.WriteString("\x1b[?")
		b.WriteString(strconv.Itoa(n))
		b.WriteByte('h')
	}
	if m.alt != 0 {
		set(m.alt)
	}
	if m.appCursor {
		set(1)
	}
	if m.appKeypad {
		b.WriteString("\x1b=")
	}
	if m.hideCursor {
		b.WriteString("\x1b[?25l")
	}
	if m.mouse != 0 {
		set(m.mouse)
	}
	if m.mouseEnc != 0 {
		set(m.mouseEnc)
	}
	if m.focus {
		set(1004)
	}
	if m.paste {
		set(2004)
	}
	return b.String()
}

type checkpoint struct {
	off   int64
	modes modes
}

const (
	// checkpointEvery is the least output between two checkpoints. A cut
	// replay loses at most about this much more than it must.
	checkpointEvery = 4 << 10
	// maxOSC bounds the OSC payload kept; a longer one is skipped.
	maxOSC = 2048
	// maxTitle bounds a title, in bytes.
	maxTitle = 256
	// maxCSI bounds a control sequence's parameters; a longer one is
	// skipped.
	maxCSI = 64
)

type vtState int

const (
	stGround vtState = iota
	stEsc
	stEscInter
	stCSI
	stOSC
	stOSCEsc
	stString // DCS, SOS, PM, APC: skipped up to ST
	stStringEsc
)

// tracker follows the output stream. Not safe for concurrent use.
type tracker struct {
	st       vtState
	utf8Need int // continuation bytes still expected
	modes    modes

	csi      [maxCSI]byte
	csiLen   int
	csiOver  bool
	osc      []byte
	oscOver  bool
	title    string
	titleSet bool

	off         int64 // offset of the next byte
	lastCP      int64
	checkpoints []checkpoint
}

func newTracker() *tracker {
	return &tracker{checkpoints: []checkpoint{{off: 0}}}
}

// safe reports whether the next byte starts a fresh character outside any
// escape sequence.
func (t *tracker) safe() bool {
	return t.st == stGround && t.utf8Need == 0
}

// feed follows p, which starts at t.off. It reports whether the title
// changed.
func (t *tracker) feed(p []byte) (titleChanged bool) {
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch t.st {
		case stGround:
			switch {
			case c == 0x1b:
				t.utf8Need = 0
				t.st = stEsc
			case c < 0x80:
				t.utf8Need = 0
			case c&0xc0 == 0x80:
				if t.utf8Need > 0 {
					t.utf8Need--
				}
			case c&0xe0 == 0xc0:
				t.utf8Need = 1
			case c&0xf0 == 0xe0:
				t.utf8Need = 2
			case c&0xf8 == 0xf0:
				t.utf8Need = 3
			default:
				t.utf8Need = 0
			}
		case stEsc:
			t.escape(c)
		case stEscInter:
			switch {
			case c == 0x1b:
				t.st = stEsc
			case c == 0x18 || c == 0x1a:
				t.st = stGround
			case c >= 0x20 && c <= 0x2f:
			case c >= 0x30 && c <= 0x7e:
				t.st = stGround
			}
		case stCSI:
			switch {
			case c == 0x1b:
				t.st = stEsc
			case c == 0x18 || c == 0x1a:
				t.st = stGround
			case c >= 0x40 && c <= 0x7e:
				t.dispatchCSI(c)
				t.st = stGround
			case c >= 0x20 && c <= 0x3f:
				if t.csiLen < maxCSI {
					t.csi[t.csiLen] = c
					t.csiLen++
				} else {
					t.csiOver = true
				}
			}
			// C0 controls inside a sequence act but do not end it.
		case stOSC:
			switch {
			case c == 0x07:
				titleChanged = t.dispatchOSC() || titleChanged
				t.st = stGround
			case c == 0x1b:
				t.st = stOSCEsc
			case c == 0x18 || c == 0x1a:
				t.st = stGround
			default:
				if len(t.osc) < maxOSC {
					t.osc = append(t.osc, c)
				} else {
					t.oscOver = true
				}
			}
		case stOSCEsc:
			// ESC \ ends it; ESC anything else ends it too and starts a
			// new sequence.
			titleChanged = t.dispatchOSC() || titleChanged
			if c == '\\' {
				t.st = stGround
			} else {
				t.escape(c)
			}
		case stString:
			switch c {
			case 0x1b:
				t.st = stStringEsc
			case 0x18, 0x1a:
				t.st = stGround
			}
		case stStringEsc:
			if c == '\\' {
				t.st = stGround
			} else {
				t.escape(c)
			}
		}
		if t.safe() {
			// A checkpoint after a newline when one comes soon, else
			// anywhere safe, the end of an escape sequence included.
			pos := t.off + int64(i) + 1
			if since := pos - t.lastCP; since >= checkpointEvery && (c == '\n' || since >= 2*checkpointEvery) {
				t.checkpoints = append(t.checkpoints, checkpoint{pos, t.modes})
				t.lastCP = pos
			}
		}
	}
	t.off += int64(len(p))
	return titleChanged
}

// escape handles the byte after ESC.
func (t *tracker) escape(c byte) {
	switch {
	case c == '[':
		t.csiLen, t.csiOver = 0, false
		t.st = stCSI
	case c == ']':
		t.osc, t.oscOver = t.osc[:0], false
		t.st = stOSC
	case c == 'P' || c == 'X' || c == '^' || c == '_':
		t.st = stString
	case c == 0x1b:
		t.st = stEsc
	case c == 0x18 || c == 0x1a:
		t.st = stGround
	case c >= 0x20 && c <= 0x2f:
		t.st = stEscInter
	case c == '=':
		t.modes.appKeypad = true
		t.st = stGround
	case c == '>':
		t.modes.appKeypad = false
		t.st = stGround
	case c == 'c': // RIS: full reset
		t.modes = modes{}
		t.st = stGround
	case c < 0x20:
		// A control inside the sequence; it goes on.
	default:
		t.st = stGround
	}
}

func (t *tracker) dispatchCSI(final byte) {
	if t.csiOver || t.csiLen == 0 {
		return
	}
	params := t.csi[:t.csiLen]
	if final == 'p' && string(params) == "!" { // DECSTR: soft reset
		t.modes.appCursor = false
		t.modes.appKeypad = false
		t.modes.hideCursor = false
		return
	}
	if params[0] != '?' || (final != 'h' && final != 'l') {
		return
	}
	on := final == 'h'
	for _, f := range strings.Split(string(params[1:]), ";") {
		n, err := strconv.Atoi(f)
		if err != nil {
			continue
		}
		t.setMode(n, on)
	}
}

func (t *tracker) setMode(n int, on bool) {
	m := &t.modes
	switch n {
	case 1:
		m.appCursor = on
	case 25:
		m.hideCursor = !on
	case 47, 1047, 1049:
		if on {
			m.alt = n
		} else {
			m.alt = 0
		}
	case 9, 1000, 1001, 1002, 1003:
		if on {
			m.mouse = n
		} else {
			m.mouse = 0
		}
	case 1005, 1006, 1015:
		if on {
			m.mouseEnc = n
		} else if m.mouseEnc == n {
			m.mouseEnc = 0
		}
	case 1004:
		m.focus = on
	case 2004:
		m.paste = on
	}
}

// dispatchOSC takes the title from OSC 0 and OSC 2.
func (t *tracker) dispatchOSC() bool {
	if t.oscOver {
		return false
	}
	s := t.osc
	if len(s) < 2 || (s[0] != '0' && s[0] != '2') || s[1] != ';' {
		return false
	}
	title := cleanTitle(s[2:])
	if t.titleSet && title == t.title {
		return false
	}
	t.title, t.titleSet = title, true
	return true
}

// cleanTitle makes a title safe to put in JSON and show: valid UTF-8, no
// control characters, at most maxTitle bytes.
func cleanTitle(b []byte) string {
	var out strings.Builder
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		b = b[size:]
		if r == utf8.RuneError && size <= 1 {
			r = '�'
		}
		if unicode.IsControl(r) {
			continue
		}
		if out.Len()+utf8.RuneLen(r) > maxTitle {
			break
		}
		out.WriteRune(r)
	}
	return out.String()
}

// prune forgets checkpoints before start, keeping at least one at or
// after it when there is one.
func (t *tracker) prune(start int64) {
	i := 0
	for i < len(t.checkpoints) && t.checkpoints[i].off < start {
		i++
	}
	if i > 0 {
		t.checkpoints = append(t.checkpoints[:0], t.checkpoints[i:]...)
	}
}

// resume picks where a replay that cannot start where asked starts: the
// oldest checkpoint at or after start, with the modes in force there. With
// none (one escape sequence as long as the ring), it starts at the end,
// with the current modes.
func (t *tracker) resume(start int64) (int64, modes) {
	for _, cp := range t.checkpoints {
		if cp.off >= start {
			return cp.off, cp.modes
		}
	}
	return t.off, t.modes
}
