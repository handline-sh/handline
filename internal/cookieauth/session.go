// Package cookieauth decides whether a request is signed in to
// code-server, for the file and terminal services that host/start.sh runs
// behind Tailscale Serve. It asks code-server; it never sees or stores the
// password.
package cookieauth

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	// sessionTTL is how long a positive answer from code-server is reused.
	// A signed-out answer is never kept: logging in must work at once.
	sessionTTL = 10 * time.Second
	// maxSessions bounds the cache. Each entry is a hash and a time.
	maxSessions = 1024
	// sessionAskTimeout bounds one question to code-server.
	sessionAskTimeout = 5 * time.Second
)

// Sessions asks code-server whether a request's cookies make a valid
// session, the way host/measure does: code-server's login page sends a
// signed-in browser on to the IDE and shows anyone else the form. Only the
// Cookie header goes along.
type Sessions struct {
	upstream *url.URL
	client   *http.Client
	// TTL and Now are for tests.
	TTL time.Duration
	Now func() time.Time

	mu       sync.Mutex
	valid    map[[32]byte]time.Time // cookie hash -> expiry
	inflight map[[32]byte]*sessionCall
}

type sessionCall struct {
	done chan struct{}
	ok   bool
	err  error
}

// New asks the code-server at upstream.
func New(upstream *url.URL) *Sessions {
	dialer := &net.Dialer{Timeout: sessionAskTimeout}
	return &Sessions{
		upstream: upstream,
		client: &http.Client{
			Transport: &http.Transport{
				Proxy:               nil,
				DialContext:         dialer.DialContext,
				MaxIdleConnsPerHost: 8,
				IdleConnTimeout:     90 * time.Second,
			},
			Timeout:       sessionAskTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		TTL:      sessionTTL,
		Now:      time.Now,
		valid:    map[[32]byte]time.Time{},
		inflight: map[[32]byte]*sessionCall{},
	}
}

// SignedIn reports whether r carries a valid code-server session. An error
// means code-server could not be asked.
func (s *Sessions) SignedIn(r *http.Request) (bool, error) {
	return s.CheckCookies(r.Context(), r.Header.Values("Cookie"), r.Host)
}

// Watch gives what an open WebSocket calls now and then to learn whether
// the request that opened it is still signed in: the same check, on the
// cookies and host kept from r.
func (s *Sessions) Watch(r *http.Request) func(context.Context) (bool, error) {
	cookies, host := r.Header.Values("Cookie"), r.Host
	return func(ctx context.Context) (bool, error) { return s.CheckCookies(ctx, cookies, host) }
}

// CheckCookies is SignedIn for cookies kept from a request. Concurrent
// checks of the same cookies share one question.
func (s *Sessions) CheckCookies(ctx context.Context, cookies []string, host string) (bool, error) {
	key := sha256.Sum256([]byte(strings.Join(cookies, "\x00")))

	s.mu.Lock()
	if exp, ok := s.valid[key]; ok {
		if s.Now().Before(exp) {
			s.mu.Unlock()
			return true, nil
		}
		delete(s.valid, key)
	}
	call, ok := s.inflight[key]
	if !ok {
		call = &sessionCall{done: make(chan struct{})}
		s.inflight[key] = call
		go s.run(key, call, cookies, host)
	}
	s.mu.Unlock()

	select {
	case <-call.done:
		return call.ok, call.err
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// run asks code-server once on behalf of every request waiting on call. It
// does not use any one request's context, so a client that gives up does
// not fail the others.
func (s *Sessions) run(key [32]byte, call *sessionCall, cookies []string, host string) {
	started := s.Now()
	var ok bool
	var err error
	func() {
		defer func() {
			if p := recover(); p != nil {
				ok, err = false, fmt.Errorf("session check panicked: %T", p)
			}
		}()
		ok, err = s.ask(cookies, host)
	}()
	s.mu.Lock()
	delete(s.inflight, key)
	if ok && err == nil {
		s.pruneLocked()
		// Counted from when the question was asked, so an answer is never
		// used for longer than ttl after code-server gave it.
		s.valid[key] = started.Add(s.TTL)
	}
	s.mu.Unlock()
	call.ok, call.err = ok, err
	close(call.done)
}

func (s *Sessions) pruneLocked() {
	if len(s.valid) < maxSessions {
		return
	}
	now := s.Now()
	for k, exp := range s.valid {
		if !now.Before(exp) {
			delete(s.valid, k)
		}
	}
	// Still full: forget everything. The next requests ask again.
	if len(s.valid) >= maxSessions {
		clear(s.valid)
	}
}

func (s *Sessions) ask(cookies []string, host string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), sessionAskTimeout)
	defer cancel()
	u := *s.upstream
	u.Path = "/login"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return false, err
	}
	req.Host = host
	for _, c := range cookies {
		req.Header.Add("Cookie", c)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return false, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	switch {
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return true, nil
	case resp.StatusCode == http.StatusOK:
		return false, nil
	default:
		return false, fmt.Errorf("/login answered %d", resp.StatusCode)
	}
}
