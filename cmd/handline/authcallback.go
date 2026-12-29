package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/handline-sh/handline/internal/gate"
	"github.com/handline-sh/handline/internal/state"
)

const (
	authCallbackPath  = gate.AuthPrefix + "/callback"
	authCallbackLimit = 16 << 10
	authResponseLimit = 256 * 1024
	authTargetTimeout = 10 * time.Second
)

type authCallbackRequest struct {
	Host       string `json:"host"`
	Port       int    `json:"port"`
	RequestURI string `json:"requestURI"`
}

type authCallbackResponse struct {
	Status      int    `json:"status"`
	ContentType string `json:"contentType"`
	Location    string `json:"location,omitempty"`
	Body        string `json:"body"`
}

var (
	authLoopbackV4 = netip.MustParseAddr("127.0.0.1")
	authLoopbackV6 = netip.MustParseAddr("::1")
)

// authCallbackHandler answers the app's OAuth loopback handoff: the app
// asks it to make one GET to a listener on this computer's loopback
// interface and returns what that listener said, without the app's web
// view ever opening the listener itself.
func (s *server) authCallbackHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &authStatusWriter{ResponseWriter: w}
		setAuthCallbackHeaders(sw.Header())
		s.serveAuthCallback(sw, r)
		status := sw.status
		if !sw.written {
			status = http.StatusOK
		}
		endpoint := "other"
		if r.URL.Path == authCallbackPath {
			endpoint = authCallbackPath
		}
		// Never the port, request URI, query, code, state, location or
		// body: only what was asked of us and how it went.
		if s.logger != nil {
			s.logger.Printf("auth-callback: %s %s %d %s", r.Method, endpoint, status, time.Since(start).Round(time.Microsecond))
		}
	})
}

type authStatusWriter struct {
	http.ResponseWriter
	status  int
	written bool
}

func (w *authStatusWriter) WriteHeader(code int) {
	if !w.written {
		w.status, w.written = code, true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *authStatusWriter) Write(b []byte) (int, error) {
	if !w.written {
		w.status, w.written = http.StatusOK, true
	}
	return w.ResponseWriter.Write(b)
}

func setAuthCallbackHeaders(h http.Header) {
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
}

func writeAuthCallbackJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		status = http.StatusInternalServerError
		body = []byte(`{"error":"internal","message":"Something went wrong on the computer."}`)
	}
	h := w.Header()
	setAuthCallbackHeaders(h)
	h.Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(append(body, '\n'))
}

func (s *server) serveAuthCallback(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != authCallbackPath {
		writeAuthCallbackJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "message": "No such endpoint."})
		return
	}
	if hasHeaderNamed(r.Header, "Origin") || hasHeaderNamed(r.Header, "Sec-Fetch-Site") {
		writeAuthCallbackJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden", "message": "Requests from web pages are refused."})
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeAuthCallbackJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "bad_request", "message": "Only POST."})
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeAuthCallbackJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_request", "message": "The body must be JSON."})
		return
	}

	var req authCallbackRequest
	if err := decodeAuthCallbackBody(w, r, &req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeAuthCallbackJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "bad_request", "message": "The body is too long."})
		} else {
			writeAuthCallbackJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_request", "message": "The body is not the JSON expected."})
		}
		return
	}

	host := strings.ToLower(strings.TrimSpace(req.Host))
	switch host {
	case "localhost", "127.0.0.1", "::1":
	default:
		writeAuthCallbackJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_request", "message": "The host must be localhost, 127.0.0.1 or ::1."})
		return
	}
	s.mu.Lock()
	servePort := s.cfg.ListenPort()
	s.mu.Unlock()
	if req.Port < 1024 || req.Port > 65535 || req.Port == state.DefaultPort || req.Port == servePort {
		writeAuthCallbackJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_request", "message": "The port is not allowed."})
		return
	}
	u, ok := parseAuthRequestURI(req.RequestURI)
	if !ok {
		writeAuthCallbackJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_request", "message": "The request URI is not allowed."})
		return
	}

	hostHeader := net.JoinHostPort(host, strconv.Itoa(req.Port))
	tr, client := authCallbackClient(authCallbackTargets(host, req.Port))
	resp, body, err := authCallbackGet(r.Context(), client, hostHeader, u)
	tr.CloseIdleConnections()
	if err != nil || resp == nil || resp.StatusCode < 200 || resp.StatusCode > 599 {
		writeAuthCallbackJSON(w, http.StatusBadGateway, map[string]string{"error": "bad_gateway", "message": "Could not reach localhost callback on this computer."})
		return
	}

	writeAuthCallbackJSON(w, http.StatusOK, authCallbackResponse{
		Status:      resp.StatusCode,
		ContentType: sanitizeAuthContentType(resp.Header.Get("Content-Type")),
		Location:    sanitizeAuthLocation(resp.StatusCode, resp.Header.Get("Location")),
		Body:        base64.StdEncoding.EncodeToString(body),
	})
}

func decodeAuthCallbackBody(w http.ResponseWriter, r *http.Request, v any) error {
	limit := http.MaxBytesReader(w, r.Body, authCallbackLimit)
	defer limit.Close()
	dec := json.NewDecoder(limit)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return errors.New("trailing JSON value")
		}
		return err
	}
	return nil
}

// parseAuthRequestURI accepts only an origin-form request target: a path
// starting with a single slash, with an optional query, and only printable
// ASCII without spaces or fragments. The parsed URL carries the raw path
// and query to forward.
func parseAuthRequestURI(raw string) (*url.URL, bool) {
	if len(raw) == 0 || len(raw) > 8192 {
		return nil, false
	}
	if raw[0] != '/' || (len(raw) > 1 && raw[1] == '/') {
		return nil, false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] <= 0x20 || raw[i] >= 0x7f || raw[i] == '#' {
			return nil, false
		}
	}
	u, err := url.ParseRequestURI(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || u.Opaque != "" || !strings.HasPrefix(u.Path, "/") {
		return nil, false
	}
	return u, true
}

func authCallbackTargets(host string, port int) []netip.AddrPort {
	p := uint16(port)
	v4 := netip.AddrPortFrom(authLoopbackV4, p)
	v6 := netip.AddrPortFrom(authLoopbackV6, p)
	switch host {
	case "localhost":
		return []netip.AddrPort{v4, v6}
	case "127.0.0.1":
		return []netip.AddrPort{v4}
	case "::1":
		return []netip.AddrPort{v6}
	}
	return nil
}

// authCallbackGet makes the one GET to the loopback listener, keeping the
// path and query exactly as the program printed them.
func authCallbackGet(ctx context.Context, client *http.Client, hostHeader string, u *url.URL) (*http.Response, []byte, error) {
	outReq, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+hostHeader+"/", nil)
	if err != nil {
		return nil, nil, err
	}
	// Keep the path and query exactly as the program printed them,
	// including a bare "?" with an empty query.
	outReq.URL.Path = u.Path
	outReq.URL.RawPath = u.RawPath
	outReq.URL.RawQuery = u.RawQuery
	outReq.URL.ForceQuery = u.ForceQuery
	outReq.Host = hostHeader
	outReq.Header = http.Header{
		"Accept":     {"text/html,application/xhtml+xml,text/plain;q=0.9,*/*;q=0.8"},
		"Connection": {"close"},
	}
	// Suppress the transport's default User-Agent: only the two
	// headers above go to the loopback listener.
	outReq.Header["User-Agent"] = nil
	res, err := client.Do(outReq)
	if err != nil {
		return nil, nil, err
	}
	if res.StatusCode < 200 || res.StatusCode > 599 {
		_ = res.Body.Close()
		return nil, nil, errors.New("unexpected status")
	}
	body, readErr := io.ReadAll(io.LimitReader(res.Body, authResponseLimit))
	_ = res.Body.Close()
	if readErr != nil {
		return nil, nil, readErr
	}
	return res, body, nil
}

// authCallbackClient dials the literal loopback addresses in order inside
// DialContext: no DNS, no proxy, no keep-alive, no compression, no
// redirects. Only the dial falls back to the next address; once connected,
// the request is never retried against another one.
func authCallbackClient(targets []netip.AddrPort) (*http.Transport, *http.Client) {
	dialer := &net.Dialer{Timeout: authTargetTimeout}
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var lastErr error
			for _, target := range targets {
				network := "tcp6"
				if target.Addr().Is4() {
					network = "tcp4"
				}
				conn, err := dialer.DialContext(ctx, network, target.String())
				if err == nil {
					return conn, nil
				}
				lastErr = err
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
			}
			if lastErr == nil {
				lastErr = errors.New("no loopback target")
			}
			return nil, lastErr
		},
		DisableKeepAlives:     true,
		DisableCompression:    true,
		ResponseHeaderTimeout: authTargetTimeout,
	}
	client := &http.Client{
		Transport: tr,
		Timeout:   authTargetTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return tr, client
}

func sanitizeAuthContentType(header string) string {
	mediaType, params, err := mime.ParseMediaType(header)
	if err != nil {
		return "text/plain; charset=utf-8"
	}
	mediaType = strings.ToLower(mediaType)
	if mediaType != "text/html" && mediaType != "text/plain" {
		return "text/plain; charset=utf-8"
	}
	charset := "utf-8"
	if c, ok := params["charset"]; ok && cleanAuthCharset(c) {
		charset = c
	}
	return mediaType + "; charset=" + charset
}

func cleanAuthCharset(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func hasHeaderNamed(h http.Header, name string) bool {
	for k := range h {
		if strings.EqualFold(k, name) || strings.EqualFold(strings.ReplaceAll(k, "_", "-"), name) {
			return true
		}
	}
	return false
}

func sanitizeAuthLocation(status int, loc string) string {
	if status < 300 || status >= 400 || loc == "" {
		return ""
	}
	for i := 0; i < len(loc); i++ {
		if loc[i] < 0x20 || loc[i] == 0x7f {
			return ""
		}
	}
	u, err := url.Parse(loc)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" {
		return ""
	}
	return loc
}
