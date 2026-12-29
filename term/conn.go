package term

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// Close codes, as in API.md.
const (
	closeEnded     = websocket.StatusNormalClosure // 1000
	closeStopping  = websocket.StatusGoingAway     // 1001
	closeBadMsg    = websocket.StatusCode(4400)
	closeSignedOut = websocket.StatusCode(4401)
	closeNoSession = websocket.StatusCode(4404)
	closeTooSlow   = websocket.StatusCode(4408)
	closeReplaced  = websocket.StatusCode(4409)

	// maxInput is the most input bytes in one message.
	maxInput = 64 << 10
	// maxText bounds a text message from the app.
	maxText = 4 << 10
	// outChunk is the most output bytes in one message.
	outChunk = 64 << 10
)

// conn is one WebSocket connection of one client to one session.
type conn struct {
	s      *session
	ws     *websocket.Conn
	client *clientState
	ctx    context.Context
	cancel context.CancelFunc
	wake   chan struct{} // cap 1

	// watch asks whether the client may still be connected; nil: never.
	watch func(context.Context) (bool, error)

	inputHeld atomic.Bool // the reader waits for room in the input queue
	closeOnce sync.Once

	// Guarded by s.mu.
	sent        int64 // offset of the next output byte to send
	caughtUp    bool  // has been within maxLag of the end
	ackSent     uint64
	sizeMsg     bool
	titleMsg    bool
	closed      bool
	cols, rows  int      // the size this client asked for; 0 if none
	pendingURLs []string // open-url requests not yet sent
}

func (c *conn) wakeup() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// dropLocked ends c: it leaves the session at once, and the close
// handshake runs on its own.
func (s *session) dropLocked(c *conn, code websocket.StatusCode, reason string) {
	if c.closed {
		return
	}
	c.closed = true
	delete(s.conns, c)
	if c.client.conn == c {
		c.client.conn = nil
		c.client.lastSeen = s.m.cfg.now()
	}
	c.wakeup()
	s.m.logger.Printf("session %s: client left (%d), %d connected", shortID(s.id), code, len(s.conns))
	go c.finish(code, reason)
}

// finish closes the WebSocket, with a handshake when the peer answers in
// time, and stops c's goroutines.
func (c *conn) finish(code websocket.StatusCode, reason string) {
	c.closeOnce.Do(func() {
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = c.ws.Close(code, reason)
		}()
		select {
		case <-done:
		case <-time.After(c.s.m.cfg.closeTimeout):
			_ = c.ws.CloseNow()
		}
		c.cancel()
	})
}

func (c *conn) drop(code websocket.StatusCode, reason string) {
	c.s.mu.Lock()
	c.s.dropLocked(c, code, reason)
	c.s.mu.Unlock()
}

// recoverConn turns a panic in one of c's goroutines into the end of c.
func (c *conn) recoverConn(where string) {
	if p := recover(); p != nil {
		c.s.m.logger.Printf("session %s: panic in %s: %T\n%s", shortID(c.s.id), where, p, debug.Stack())
		c.drop(websocket.StatusInternalError, "internal error")
	}
}

type helloMsg struct {
	Type    string      `json:"type"`
	Session sessionJSON `json:"session"`
	From    int64       `json:"from"`
	// End is the stream's length now: what comes before it is a replay.
	End      int64  `json:"end"`
	Reset    bool   `json:"reset"`
	InputSeq uint64 `json:"inputSeq"`
	Modes    string `json:"modes"`
}

// attach adds c to s and says where its output starts. hasFrom is false on
// a first connection. With cols and rows 0, the size stays.
func (s *session) attach(c *conn, from int64, hasFrom bool, cols, rows int) (helloMsg, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.removed {
		return helloMsg{}, false
	}
	now := s.m.cfg.now()
	s.pruneClientsLocked()
	cl := s.clients[c.client.id]
	if cl == nil {
		cl = c.client
		s.clients[cl.id] = cl
	}
	c.client = cl
	if old := cl.conn; old != nil {
		s.dropLocked(old, closeReplaced, "replaced")
	}
	cl.conn = c
	cl.lastSeen = now
	s.conns[c] = struct{}{}
	// Acknowledge at once what was written before, so the app can let go
	// of it even if it never saw the earlier acknowledgement.
	c.ackSent = 0

	start, end := s.ring.start(), s.ring.end
	hello := helloMsg{Type: "hello", End: end, InputSeq: cl.accepted}
	switch {
	case hasFrom && from >= start && from <= end:
		hello.From = from
	case start == 0:
		// The whole stream is still here.
		hello.From, hello.Reset = 0, true
	default:
		off, m := s.vt.resume(start)
		hello.From, hello.Reset, hello.Modes = off, true, m.sequence()
	}
	c.sent = hello.From
	if cols > 0 {
		c.cols, c.rows = cols, rows
		s.setSizeLocked(cols, rows, c)
	}
	if hello.Reset && s.vt.modes.alt != 0 {
		s.nudgeLocked()
	}
	hello.Session = s.infoLocked()
	s.m.logger.Printf("session %s: client connected, %d connected", shortID(s.id), len(s.conns))
	return hello, true
}

var (
	errGap  = errors.New("input sequence gap")
	errGone = errors.New("connection gone")
)

// input takes one input message: exactly once per client and sequence
// number, waiting for room in the queue.
func (s *session) input(c *conn, seq uint64, data []byte) error {
	for {
		s.mu.Lock()
		if c.closed || c.client.conn != c {
			s.mu.Unlock()
			return errGone
		}
		cl := c.client
		cl.lastSeen = s.m.cfg.now()
		if !s.inputOpen {
			// The shell is gone; the exit message follows.
			s.mu.Unlock()
			return nil
		}
		if seq <= cl.accepted {
			// Sent again after a reconnection; it was taken before.
			c.wakeup()
			s.mu.Unlock()
			return nil
		}
		// A client with nothing accepted may start anywhere: one that was
		// forgotten (a day unseen, or one of too many) sends again from
		// where its acknowledgements stopped, and a connection loses no
		// message in between, so only a known client can have a gap.
		if cl.accepted != 0 && seq != cl.accepted+1 {
			s.mu.Unlock()
			return errGap
		}
		if s.queued > 0 && s.queued+len(data) > s.m.cfg.maxQueued {
			// The program is not reading. Hold this message, and with it
			// the connection, until there is room.
			gen := s.spaceGen
			s.mu.Unlock()
			c.inputHeld.Store(true)
			select {
			case <-gen:
			case <-c.ctx.Done():
			}
			c.inputHeld.Store(false)
			if c.ctx.Err() != nil {
				return errGone
			}
			continue
		}
		s.queue = append(s.queue, inputItem{client: cl, seq: seq, data: append([]byte(nil), data...)})
		s.queued += len(data)
		cl.accepted = seq
		// The last client to type decides the size.
		if c.cols > 0 {
			s.setSizeLocked(c.cols, c.rows, c)
		}
		select {
		case s.queueWake <- struct{}{}:
		default:
		}
		s.mu.Unlock()
		return nil
	}
}

func (s *session) resize(c *conn, cols, rows int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.closed {
		return
	}
	c.cols, c.rows = cols, rows
	s.setSizeLocked(cols, rows, c)
}

// --- the connection's goroutines ------------------------------------------

// serve runs c until it ends. hello has been computed by attach.
func (c *conn) serve(hello helloMsg) {
	s := c.s
	defer c.cancel()
	b, _ := json.Marshal(hello)
	if err := c.ws.Write(c.ctx, websocket.MessageText, b); err != nil {
		c.drop(closeEnded, "")
		return
	}
	var wg sync.WaitGroup
	wg.Add(3)
	go func() { defer wg.Done(); c.sender() }()
	go func() { defer wg.Done(); c.pinger() }()
	go func() { defer wg.Done(); c.rechecker() }()
	c.reader()
	// The reader ends when the connection does; make sure the rest do.
	c.drop(closeEnded, "")
	<-c.ctx.Done()
	wg.Wait()
	_ = s
}

func (c *conn) reader() {
	defer c.recoverConn("the socket reader")
	s := c.s
	for {
		typ, data, err := c.ws.Read(c.ctx)
		if err != nil {
			return
		}
		switch typ {
		case websocket.MessageBinary:
			if len(data) < 8 || len(data) > 8+maxInput {
				c.drop(closeBadMsg, "bad input message")
				return
			}
			seq := binary.BigEndian.Uint64(data[:8])
			if seq == 0 {
				c.drop(closeBadMsg, "input sequence numbers start at 1")
				return
			}
			switch err := s.input(c, seq, data[8:]); err {
			case nil:
			case errGap:
				c.drop(closeBadMsg, "input sequence gap")
				return
			default:
				return
			}
		case websocket.MessageText:
			if len(data) > maxText {
				c.drop(closeBadMsg, "message too long")
				return
			}
			var msg struct {
				Type string `json:"type"`
				Cols *int   `json:"cols"`
				Rows *int   `json:"rows"`
			}
			if json.Unmarshal(data, &msg) != nil {
				c.drop(closeBadMsg, "bad JSON")
				return
			}
			switch msg.Type {
			case "resize":
				if msg.Cols == nil || msg.Rows == nil || !sizeOK(*msg.Cols) || !sizeOK(*msg.Rows) {
					c.drop(closeBadMsg, "bad size")
					return
				}
				s.resize(c, *msg.Cols, *msg.Rows)
			default:
				// Newer apps may send more; ignored.
			}
		}
	}
}

func sizeOK(n int) bool { return n >= 2 && n <= 1000 }

type ackMsg struct {
	Type string `json:"type"`
	Seq  uint64 `json:"seq"`
}

type sizeMsg struct {
	Type string `json:"type"`
	Cols int    `json:"cols"`
	Rows int    `json:"rows"`
}

type titleMsg struct {
	Type  string `json:"type"`
	Title string `json:"title"`
}

type exitMsg struct {
	Type string `json:"type"`
	Code *int   `json:"code"`
}

type openURLMsg struct {
	Type string `json:"type"`
	URL  string `json:"url"`
}

// marshalOpenURL encodes an open-url message without turning &, < and >
// into \u escapes, keeping the message compact for long URLs.
func marshalOpenURL(rawURL string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(openURLMsg{"open-url", rawURL}); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// sender sends output, acknowledgements and notices in order, reading
// the ring at c's own pace.
func (c *conn) sender() {
	defer c.recoverConn("the socket sender")
	s := c.s
	buf := make([]byte, 8+outChunk)
	for {
		var texts [][]byte
		s.mu.Lock()
		if c.closed {
			s.mu.Unlock()
			return
		}
		if w := c.client.written; w > c.ackSent {
			c.ackSent = w
			b, _ := json.Marshal(ackMsg{"input-ack", w})
			texts = append(texts, b)
		}
		if c.sizeMsg {
			c.sizeMsg = false
			b, _ := json.Marshal(sizeMsg{"size", s.cols, s.rows})
			texts = append(texts, b)
		}
		if c.titleMsg {
			c.titleMsg = false
			b, _ := json.Marshal(titleMsg{"title", s.titleLocked()})
			texts = append(texts, b)
		}
		if len(c.pendingURLs) > 0 {
			for _, u := range c.pendingURLs {
				if b, err := marshalOpenURL(u); err == nil {
					texts = append(texts, b)
				}
			}
			c.pendingURLs = nil
		}
		if c.sent < s.ring.start() {
			s.dropLocked(c, closeTooSlow, "too slow")
			s.mu.Unlock()
			return
		}
		from := c.sent
		n := s.ring.read(from, buf[8:])
		c.sent += int64(n)
		if s.ring.end-c.sent <= int64(s.m.cfg.maxLag) {
			c.caughtUp = true
		}
		var exit []byte
		if !s.running && c.sent == s.ring.end {
			exit, _ = json.Marshal(exitMsg{"exit", s.exitCode})
		}
		s.mu.Unlock()

		for _, t := range texts {
			if c.ws.Write(c.ctx, websocket.MessageText, t) != nil {
				return
			}
		}
		if n > 0 {
			binary.BigEndian.PutUint64(buf[:8], uint64(from))
			if c.ws.Write(c.ctx, websocket.MessageBinary, buf[:8+n]) != nil {
				return
			}
		}
		if exit != nil {
			if c.ws.Write(c.ctx, websocket.MessageText, exit) == nil {
				c.drop(closeEnded, "ended")
			}
			return
		}
		if len(texts) == 0 && n == 0 {
			select {
			case <-c.wake:
			case <-c.ctx.Done():
				return
			}
		}
	}
}

// pinger drops a client that does not answer a ping in time. While the
// reader holds back for room in the input queue, answers cannot be read,
// so a missing one does not count then.
func (c *conn) pinger() {
	defer c.recoverConn("the pinger")
	cfg := c.s.m.cfg
	t := time.NewTicker(cfg.pingInterval)
	defer t.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
		}
		ctx, cancel := context.WithTimeout(c.ctx, cfg.pingTimeout)
		err := c.ws.Ping(ctx)
		cancel()
		if err != nil && c.ctx.Err() == nil && !c.inputHeld.Load() {
			c.s.m.logger.Printf("session %s: client did not answer a ping", shortID(c.s.id))
			c.drop(websocket.StatusPolicyViolation, "no answer")
			return
		}
	}
}

// rechecker asks again, now and then, whether the client is still signed
// in. Only a clear no ends the connection.
func (c *conn) rechecker() {
	defer c.recoverConn("the session check")
	if c.watch == nil {
		return
	}
	cfg := c.s.m.cfg
	t := time.NewTicker(cfg.recheck)
	defer t.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
		}
		ok, err := c.watch(c.ctx)
		if err == nil && !ok {
			c.s.m.logger.Printf("session %s: client signed out", shortID(c.s.id))
			c.drop(closeSignedOut, "signed out")
			return
		}
	}
}
