package term

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	ossignal "os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// The output seen across many connections, each cut at a random point,
// is byte for byte what the program wrote.
func TestReplayAcrossReconnects(t *testing.T) {
	h := newHarness(t, func(c *config) { c.ringSize = 2 << 20; c.maxLag = 1 << 20 })
	const size = 1_500_000
	h.useHelper("gen:42:"+fmt.Sprint(size), "TERM_TEST_EXIT=1")
	s := h.create("")
	want := genOutput(42, size)
	r := rand.New(rand.NewSource(1))
	id := randomClientID()
	var got []byte
	from := int64(-1)
	conns := 0
	for {
		c := h.dial(s.ID, id, from)
		conns++
		if from >= 0 && (c.hello.Reset || c.hello.From != from) {
			t.Fatalf("reconnect at %d: %+v", from, c.hello)
		}
		cut := len(got) + r.Intn(200_000)
		for len(got)+len(c.out) < cut && c.pump(5*time.Second) {
			if len(c.texts) > 0 && c.texts[len(c.texts)-1]["type"] == "exit" {
				break
			}
		}
		got = append(got, c.out...)
		from = c.next
		ended := false
		for _, m := range c.texts {
			ended = ended || m["type"] == "exit"
		}
		c.ws.CloseNow()
		if ended {
			break
		}
		if conns > 200 {
			t.Fatal("too many connections")
		}
	}
	if !bytes.Equal(got, want) {
		i := 0
		for i < len(got) && i < len(want) && got[i] == want[i] {
			i++
		}
		t.Fatalf("output differs at byte %d of %d (want %d bytes), over %d connections", i, len(got), len(want), conns)
	}
	if conns < 5 {
		t.Fatalf("only %d connections", conns)
	}
}

// Input sent over connections that drop at random arrives exactly once,
// in order, when the client resends what was not acknowledged.
func TestInputExactlyOnce(t *testing.T) {
	h := newHarness(t)
	file := filepath.Join(t.TempDir(), "input")
	h.useHelper("record:" + file)
	s := h.create("")
	r := rand.New(rand.NewSource(3))
	id := randomClientID()
	var want bytes.Buffer
	var unacked []string // unacked[i] has seq base+i+1
	base := uint64(0)    // acknowledged or accepted up to here
	seq := uint64(0)
	const n = 600
	c := h.dial(s.ID, id, -1)
	c.waitOutput("READY", 5*time.Second)
	for sent := 0; sent < n || len(unacked) > 0; {
		if sent < n {
			msg := fmt.Sprintf("<%04d:%s>", sent, strings.Repeat("中", r.Intn(4)))
			want.WriteString(msg)
			unacked = append(unacked, msg)
			seq++
			sent++
			if c.send(seq, msg) != nil {
				// Dropped while sending: resent below.
			}
		}
		// Now and then a resend of the oldest, as after a lost ack.
		if len(unacked) > 0 && r.Intn(10) == 0 {
			c.send(base+1, unacked[0])
		}
		if r.Intn(25) == 0 || sent == n {
			// Read what came, then maybe drop the connection.
			for c.pump(20 * time.Millisecond) {
			}
			for _, m := range c.texts {
				if m["type"] == "input-ack" {
					if a := uint64(m["seq"].(float64)); a > base {
						unacked = unacked[a-base:]
						base = a
					}
				}
			}
			c.texts = nil
			if r.Intn(2) == 0 || sent == n {
				c.ws.CloseNow()
				c = h.dial(s.ID, id, c.next)
				if a := c.hello.InputSeq; a > base {
					unacked = unacked[a-base:]
					base = a
				}
				for i, msg := range unacked {
					if c.send(base+uint64(i)+1, msg) != nil {
						break
					}
				}
			}
			if sent == n && len(unacked) > 0 {
				time.Sleep(20 * time.Millisecond)
			}
		}
	}
	waitFor(t, "all input written", 10*time.Second, func() bool {
		b, _ := os.ReadFile(file)
		return len(b) >= want.Len()
	})
	time.Sleep(100 * time.Millisecond)
	got, _ := os.ReadFile(file)
	if !bytes.Equal(got, want.Bytes()) {
		t.Fatalf("input differs:\n got %d bytes %q...\nwant %d bytes %q...", len(got), got[:min(200, len(got))], want.Len(), want.Bytes()[:200])
	}
}

func TestUTF8Input(t *testing.T) {
	h := newHarness(t)
	file := filepath.Join(t.TempDir(), "input")
	h.useHelper("record:" + file)
	s := h.create("")
	c := h.dial(s.ID, randomClientID(), -1)
	c.waitOutput("READY", 5*time.Second)
	text := "中文輸入 é 😀 ok"
	// Cut inside characters.
	parts := []string{text[:1], text[1:4], text[4:8], text[8:]}
	for i, p := range parts {
		c.send(uint64(i+1), p)
	}
	waitFor(t, "input", 5*time.Second, func() bool { b, _ := os.ReadFile(file); return string(b) == text })

	// And a shell echoes it.
	h.use(h.shell)
	s = h.create("")
	c = h.dial(s.ID, randomClientID(), -1)
	cmd := "echo 中文測試\r"
	for i := 0; i < len(cmd); i++ {
		c.send(uint64(i+1), cmd[i:i+1])
	}
	c.waitOutput("\r\n中文測試\r\n", 5*time.Second)
}

func TestOverflowAndReset(t *testing.T) {
	h := newHarness(t) // 64 KiB ring
	const size = 300_000
	h.useHelper("gen:9:" + fmt.Sprint(size))
	s := h.create("")
	want := genOutput(9, size)
	ss := h.m.get(s.ID)
	total := int64(len(want))
	waitFor(t, "output", 10*time.Second, func() bool { ss.mu.Lock(); defer ss.mu.Unlock(); return ss.ring.end == total })
	for _, from := range []int64{-1, 0, 1000, size - 70_000} {
		c := h.dial(s.ID, randomClientID(), from)
		if !c.hello.Reset {
			t.Fatalf("from %d: no reset", from)
		}
		start := total - 64<<10
		if c.hello.From < start || c.hello.From > start+3*checkpointEvery {
			t.Fatalf("from %d: replay starts at %d, ring at %d", from, c.hello.From, start)
		}
		c.until("replay", 5*time.Second, func() bool { return c.next == total })
		if !bytes.Equal(c.out, want[c.hello.From:]) {
			t.Fatalf("replay differs")
		}
		if want[c.hello.From-1] != '\n' {
			t.Errorf("replay does not start after a newline: %q", want[c.hello.From-8:c.hello.From+8])
		}
	}
	// Asking for bytes not written yet is a reset too.
	c := h.dial(s.ID, randomClientID(), total+10)
	if !c.hello.Reset {
		t.Fatal("from past the end: no reset")
	}
	// Still in the ring: no reset.
	c = h.dial(s.ID, randomClientID(), total-100)
	if c.hello.Reset || c.hello.From != total-100 || c.hello.Modes != "" {
		t.Fatalf("%+v", c.hello)
	}
}

// A full-screen program whose switch to the alternate screen fell out of
// the ring: the replay comes with the modes, and the program is made to
// draw again.
func TestAlternateScreen(t *testing.T) {
	h := newHarness(t)
	h.useHelper("alt:200000")
	s := h.create(`{"cols": 80, "rows": 24}`)
	ss := h.m.get(s.ID)
	waitFor(t, "filler", 10*time.Second, func() bool {
		ss.mu.Lock()
		defer ss.mu.Unlock()
		return ss.ring.end > 200_000
	})
	c := h.dial(s.ID, randomClientID(), -1)
	if !c.hello.Reset || c.hello.From == 0 {
		t.Fatalf("%+v", c.hello)
	}
	for _, m := range []string{"\x1b[?1049h", "\x1b[?1h", "\x1b=", "\x1b[?2004h", "\x1b[?1002h", "\x1b[?1006h", "\x1b[?25l"} {
		if !strings.Contains(c.hello.Modes, m) {
			t.Fatalf("modes %q lack %q", c.hello.Modes, m)
		}
	}
	c.waitOutput("WINCH 23 80", 5*time.Second)
	c.waitOutput("WINCH 24 80", 5*time.Second)
	if got, _ := h.session(s.ID); got.Rows != 24 {
		t.Fatalf("size left at %d rows", got.Rows)
	}
	for _, m := range c.texts {
		if m["type"] == "size" {
			t.Fatalf("the nudge was announced: %v", m)
		}
	}
	// Not cut: the stream from 0 carries the modes itself, and no nudge
	// is needed.
	h2 := newHarness(t)
	h2.useHelper("alt:1000")
	s2 := h2.create("")
	c2 := h2.dial(s2.ID, randomClientID(), -1)
	c2.waitOutput("FILLED", 5*time.Second)
	if !c2.hello.Reset || c2.hello.From != 0 || c2.hello.Modes != "" {
		t.Fatalf("%+v", c2.hello)
	}
}

func TestSlowClient(t *testing.T) {
	h := newHarness(t, func(c *config) { c.pingInterval = time.Hour })
	h.useHelper("gen:5:"+fmt.Sprint(16<<20), "TERM_TEST_EXIT=1")
	s := h.create("")
	// slow never reads; fast reads everything.
	slow, _, err := h.dialRaw(s.ID, mustValues("client", randomClientID()), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer slow.CloseNow()
	// fast reads everything; were it dropped as too slow itself, it
	// reconnects as the app would.
	start := time.Now()
	id := randomClientID()
	fast := h.dial(s.ID, id, 0)
	for {
		fast.until("exit", 30*time.Second, func() bool {
			return fast.err != nil || len(fast.texts) > 0 && fast.texts[len(fast.texts)-1]["type"] == "exit"
		})
		if fast.err == nil {
			break
		}
		next := fast.next
		for fast, err = h.tryDial(s.ID, id, next); err != nil; fast, err = h.tryDial(s.ID, id, next) {
			if websocket.CloseStatus(err) != 4408 {
				t.Fatalf("no hello: %v", err)
			}
		}
	}
	t.Logf("16 MiB through the pty and to a reading client in %v", time.Since(start))
	if want := int64(len(genOutput(5, 16<<20))); fast.next != want {
		t.Fatalf("fast client at %d, want %d", fast.next, want)
	}
	if !strings.Contains(h.log.String(), "client left (4408)") {
		t.Fatalf("slow client not dropped; log:\n%s", h.log.String())
	}
	// The slow one finds its connection closed, without the exit.
	done := make(chan error, 1)
	go func() {
		for {
			typ, data, err := slow.Read(context.Background())
			if err != nil {
				done <- err
				return
			}
			if typ == websocket.MessageText && strings.Contains(string(data), `"exit"`) {
				done <- fmt.Errorf("slow client got the exit")
				return
			}
		}
	}()
	select {
	case err := <-done:
		if code := websocket.CloseStatus(err); code != closeTooSlow && code != -1 {
			t.Fatalf("slow client: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("slow client still connected")
	}
}

func mustValues(kv ...string) map[string][]string {
	q := map[string][]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		q[kv[i]] = []string{kv[i+1]}
	}
	return q
}

// A program that never reads its input: input waits in a bounded queue,
// and nothing else waits for it.
func TestUnreadInput(t *testing.T) {
	h := newHarness(t, func(c *config) { c.pingTimeout = 300 * time.Millisecond })
	h.useHelper("noread")
	s := h.create("")
	// watch reads the output; the typing client c reads nothing, so that
	// it does not answer pings either.
	watch := h.dial(s.ID, randomClientID(), -1)
	watch.waitOutput("READY", 5*time.Second)
	c, _, err := h.dialRaw(s.ID, mustValues("client", randomClientID()), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	// It sends until it is stopped: how much the network takes on the way
	// differs by system, so what counts is what the service takes.
	sendDone := make(chan int, 1)
	var stop atomic.Bool
	go func() {
		chunk := strings.Repeat("z", maxInput)
		i := 1
		for ; !stop.Load(); i++ {
			b := make([]byte, 8+len(chunk))
			binary.BigEndian.PutUint64(b, uint64(i))
			copy(b[8:], chunk)
			if c.Write(context.Background(), websocket.MessageBinary, b) != nil {
				break
			}
		}
		sendDone <- i
	}()
	ss := h.m.get(s.ID)
	taken := func() (accepted uint64, queued int, held bool) {
		ss.mu.Lock()
		defer ss.mu.Unlock()
		for c := range ss.conns {
			accepted = max(accepted, c.client.accepted)
			held = held || c.inputHeld.Load()
		}
		return accepted, ss.queued, held
	}
	waitFor(t, "input to be held back", 10*time.Second, func() bool { _, _, held := taken(); return held })
	// Output keeps coming, long enough for a missing pong to count, the
	// service answers, another shell works.
	n := bytes.Count(watch.out, []byte("beat"))
	watch.until("heartbeats", 10*time.Second, func() bool { return bytes.Count(watch.out, []byte("beat")) > n+20 })
	t0 := time.Now()
	h.sessions()
	if d := time.Since(t0); d > time.Second {
		t.Fatalf("list took %v", d)
	}
	if accepted, queued, held := taken(); !held || queued > h.m.cfg.maxQueued+maxInput || accepted*maxInput > uint64(h.m.cfg.maxQueued+2*maxInput) {
		t.Fatalf("%d messages taken from a program that reads none, %d bytes queued, held %v", accepted, queued, held)
	}
	h.use(h.shell)
	other := h.create("")
	oc := h.dial(other.ID, randomClientID(), -1)
	oc.send(1, "echo fine\r")
	oc.waitOutput("fine", 5*time.Second)
	// The held connection was not dropped for missing pings.
	if strings.Contains(h.log.String(), "did not answer a ping") {
		t.Fatal("dropped while holding input")
	}
	select {
	case i := <-sendDone:
		t.Fatalf("the sender's connection ended after %d messages", i)
	default:
	}
	// Deleting it ends everything, and what is on its way is let through.
	stop.Store(true)
	h.do("DELETE", prefix+"/sessions/"+s.ID, "")
	watch.waitText("exit", 5*time.Second)
	select {
	case <-sendDone:
	case <-time.After(5 * time.Second):
		t.Fatal("sender still blocked")
	}
}

func TestFloodStaysResponsive(t *testing.T) {
	h := newHarness(t, func(c *config) { c.ringSize = 2 << 20; c.maxLag = 1 << 20 })
	s := h.create("")
	c := h.dial(s.ID, randomClientID(), -1)
	c.send(1, "yes\r")
	c.waitOutput("y\r\ny\r\ny\r\n", 5*time.Second)
	// While it floods: the list answers and another shell echoes.
	stop := make(chan struct{})
	pumped := make(chan struct{})
	go func() {
		defer close(pumped)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if !c.pump(time.Second) && c.err != nil {
				return
			}
			if len(c.out) > 1<<20 {
				c.out = c.out[len(c.out)-1024:]
			}
		}
	}()
	h.use(h.shell)
	other := h.create("")
	oc := h.dial(other.ID, randomClientID(), -1)
	worst := time.Duration(0)
	for i := 1; i <= 10; i++ {
		t0 := time.Now()
		h.sessions()
		oc.send(uint64(i), fmt.Sprintf("echo mark%d\r", i))
		oc.waitOutput(fmt.Sprintf("mark%d\r\n", i), 5*time.Second)
		worst = max(worst, time.Since(t0))
	}
	t.Logf("worst list + echo while flooding: %v", worst)
	if worst > time.Second {
		t.Fatalf("worst %v", worst)
	}
	ss := h.m.get(s.ID)
	ss.mu.Lock()
	flooded := ss.ring.end
	ss.mu.Unlock()
	// ^C stops it. Should the flooded client have fallen behind and been
	// dropped, a new one sends it.
	if c.send(2, "\x03") != nil {
		nc := h.dial(s.ID, randomClientID(), -1)
		go func() {
			for nc.pump(time.Second) || nc.err == nil {
				nc.out = nil
			}
		}()
		nc.send(1, "\x03")
	}
	waitFor(t, "yes to stop", 5*time.Second, func() bool {
		ss.mu.Lock()
		e1 := ss.ring.end
		ss.mu.Unlock()
		time.Sleep(200 * time.Millisecond)
		ss.mu.Lock()
		defer ss.mu.Unlock()
		return ss.ring.end == e1
	})
	close(stop)
	<-pumped
	t.Logf("flooded %d MB", flooded>>20)
}

func TestNoLeakedFDs(t *testing.T) {
	// A descriptor without close-on-exec, as start.sh may leave one.
	fd, err := syscall.Dup(2)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	markFDsCloseOnExec()
	h := newHarness(t)
	h.useHelper("fds")
	for i := 0; i < 3; i++ { // the masters of earlier sessions too
		s := h.create("")
		c := h.dial(s.ID, randomClientID(), -1)
		c.waitOutput("FDS", 5*time.Second)
		c.waitOutput("\r\n", 5*time.Second)
		line := string(c.out[bytes.Index(c.out, []byte("FDS")):])
		line = line[:strings.Index(line, "\r")]
		if line != "FDS 0 1 2" {
			t.Fatalf("open in the shell: %s (dup'd fd %d)", line, fd)
		}
	}
}

// The service is started as under nohup in a non-interactive shell's
// background, with SIGHUP and SIGINT ignored; its shells must not inherit
// that. The check runs in a test binary of its own, started that way.
func TestSignalsNotIgnoredInShells(t *testing.T) {
	if os.Getenv("TERM_TEST_SIGNALS") == "1" {
		signalsInChild(t)
		return
	}
	exe, _ := os.Executable()
	cmd := exec.Command("/bin/sh", "-c", `trap '' INT HUP; exec "$0" -test.run='^TestSignalsNotIgnoredInShells$' -test.v`, exe)
	cmd.Env = append(os.Environ(), "TERM_TEST_SIGNALS=1")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "--- PASS") {
		t.Fatalf("%v\n%s", err, out)
	}
}

func signalsInChild(t *testing.T) {
	signal := func() string {
		h := newHarness(t)
		h.useHelper("sigs")
		s := h.create("")
		c := h.dial(s.ID, randomClientID(), -1)
		c.waitOutput("\r\n", 5*time.Second)
		return string(c.out)
	}
	// Go programs, such as the helper, can tell only for SIGHUP and
	// SIGINT.
	if out := signal(); !strings.Contains(out, "INT=true HUP=true") {
		t.Fatalf("not started with the signals ignored: %q", out)
	}
	// What main does.
	catchInheritedSignals()
	stop := make(chan os.Signal, 1)
	ossignal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	if out := signal(); !strings.Contains(out, "INT=false HUP=false") {
		t.Fatalf("in the shell: %q", out)
	}
}

func TestShellEnvironment(t *testing.T) {
	base := []string{
		"HOME=/Users/me", "PATH=/opt/bin:/usr/bin", "PASSWORD=secret", "HASHED_PASSWORD=x", "PORT=8765",
		"CODE_SERVER_PARENT_PID=1", "VSCODE_IPC_HOOK_CLI=/tmp/x", "TN_RUN_DIR=/tmp/run", "TERM=dumb",
		"TERM_PROGRAM=vscode", "GIT_ASKPASS=/opt/homebrew/Cellar/code-server/lib/vscode/askpass.sh",
		"SHLVL=3", "ITERM_SESSION_ID=w0", "SSH_AUTH_SOCK=/tmp/agent", "LC_ALL=", "EDITOR=vim", "MY_VAR=1", "CLAUDECODE=1", "API_TOKEN=secret",
		"BROWSER=/x/code-server/bin/helpers/browser.sh",
	}
	env := shellEnv(base, "/bin/zsh", "/Users/me")
	got := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if _, dup := got[k]; dup {
			t.Fatalf("%s twice", k)
		}
		got[k] = v
	}
	for _, k := range []string{"PASSWORD", "HASHED_PASSWORD", "PORT", "CODE_SERVER_PARENT_PID", "VSCODE_IPC_HOOK_CLI", "TN_RUN_DIR", "GIT_ASKPASS", "SHLVL", "ITERM_SESSION_ID", "BROWSER", "EDITOR", "MY_VAR", "CLAUDECODE", "API_TOKEN", "LC_ALL"} {
		if _, ok := got[k]; ok {
			t.Errorf("%s kept", k)
		}
	}
	for k, v := range map[string]string{"TERM": "xterm-256color", "COLORTERM": "truecolor", "TERM_PROGRAM": "Handline", "LANG": "en_US.UTF-8",
		"SHELL": "/bin/zsh", "HOME": "/Users/me", "PATH": systemPath, "SSH_AUTH_SOCK": "/tmp/agent"} {
		if got[k] != v {
			t.Errorf("%s=%q, want %q", k, got[k], v)
		}
	}
	if got["USER"] == "" || got["LOGNAME"] == "" {
		t.Error("no USER or LOGNAME")
	}
	if e := shellEnv([]string{"LANG=de_DE.UTF-8"}, "/bin/sh", ""); !strings.Contains(strings.Join(e, " "), "LANG=de_DE.UTF-8") {
		t.Error("LANG replaced")
	}
	// The real thing, through a login shell's command.
	cfg := defaultConfig("/bin/sh", append(base, "TERM_TEST_HELPER=x"), t.TempDir())
	cmd := cfg.command("/")
	if cmd.Args[0] != "-sh" || cmd.Path != "/bin/sh" || cmd.Dir != "/" {
		t.Fatalf("%v %v %v", cmd.Path, cmd.Args, cmd.Dir)
	}
	if usableShell("") || usableShell("sh") || !usableShell("/bin/sh") {
		t.Fatal("usableShell")
	}
	if sh := loginShell([]string{"SHELL=/bin/sh"}); sh != "/bin/sh" {
		t.Fatal(sh)
	}
	if sh := loginShell(nil); !usableShell(sh) {
		t.Fatalf("directory service gave %q", sh)
	}
}

// A panic in one session's output handling ends that session only.
func TestPanicInOneSession(t *testing.T) {
	testHookOutput = func(s *session, p []byte) {
		if bytes.Contains(p, []byte("PANIC-NOW")) {
			panic("test panic")
		}
	}
	// Registered first, so it runs after the harness has stopped.
	t.Cleanup(func() { testHookOutput = nil })
	h := newHarness(t)
	a := h.create("")
	b := h.create("")
	ca := h.dial(a.ID, randomClientID(), -1)
	cb := h.dial(b.ID, randomClientID(), -1)
	ca.send(1, "echo PANIC-NO''W\r")
	ca.waitText("exit", 5*time.Second)
	cb.send(1, "echo still-alive\r")
	cb.waitOutput("still-alive", 5*time.Second)
	if !strings.Contains(h.log.String(), "panic in the pty reader") {
		t.Fatal("panic not logged")
	}
}

func TestShutdown(t *testing.T) {
	h := newHarness(t, func(c *config) { c.hangupGrace = 3 * time.Second })
	h.useScript("trap '' HUP; printf 'ready\\r\\n'; while :; do sleep 1; done")
	s1 := h.create("")
	h.use(h.shell)
	s2 := h.create("")
	c1 := h.dial(s1.ID, randomClientID(), -1)
	c2 := h.dial(s2.ID, randomClientID(), -1)
	c1.waitOutput("ready", 5*time.Second)
	p1, p2 := h.m.get(s1.ID).pid, h.m.get(s2.ID).pid
	t0 := time.Now()
	n := h.m.shutdown()
	d := time.Since(t0)
	if n != 2 || d > 5*time.Second {
		t.Fatalf("ended %d in %v", n, d)
	}
	for _, c := range []*client{c1, c2} {
		if code := c.waitClose(2 * time.Second); code != websocket.StatusGoingAway {
			t.Fatalf("close %d", code)
		}
	}
	for _, p := range []int{p1, p2} {
		if syscall.Kill(p, 0) == nil {
			t.Fatalf("pid %d still running", p)
		}
	}
	t.Logf("shutdown with a shell ignoring SIGHUP took %v", d)
}

func TestNoGoroutineLeaks(t *testing.T) {
	runtime.GC()
	before := runtime.NumGoroutine()
	func() {
		h := newHarness(t)
		for i := 0; i < 3; i++ {
			s := h.create("")
			c := h.dial(s.ID, randomClientID(), -1)
			c.send(1, "echo hi\r")
			c.waitOutput("hi", 5*time.Second)
			c2 := h.dial(s.ID, c.id, c.next) // replaces c
			c2.ws.CloseNow()
			if i == 1 {
				h.do("DELETE", prefix+"/sessions/"+s.ID, "")
			}
		}
		h.close()
		h.cs.srv.Close()
	}()
	var after int
	deadline := time.Now().Add(5 * time.Second)
	for {
		runtime.GC()
		after = runtime.NumGoroutine()
		if after <= before+1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if after > before+1 {
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		t.Fatalf("%d goroutines before, %d after:\n%s", before, after, buf[:n])
	}
}
