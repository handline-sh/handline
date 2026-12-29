package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/handline-sh/handline/internal/state"
)

const termSessionEnv = "HANDLINE_TERM_SESSION"

// writeBrowserHelper writes the open-url script in the state folder and
// returns the path to give shells as BROWSER, or "" when that path cannot
// be one word in a shell environment (whitespace or a colon).
func writeBrowserHelper(h *state.Home) (string, error) {
	exe, err := browserHelperProgram()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	if home := os.Getenv("HANDLINE_HOME"); home != "" {
		b.WriteString("export HANDLINE_HOME=" + shQuote(home) + "\n")
	}
	b.WriteString("exec " + shQuote(exe) + " open-url \"$@\"\n")
	if err := h.WriteExecutable(state.OpenURLHelper, []byte(b.String())); err != nil {
		return "", err
	}
	p := h.Path(state.OpenURLHelper)
	if strings.ContainsAny(p, " \t\r\n:") {
		return "", nil
	}
	return p, nil
}

// browserHelperProgram finds the stable path of this handline: an
// absolute argv[0] that is an executable regular file is preferred over
// the resolved path, which under Homebrew is a versioned folder that the
// next upgrade removes.
func browserHelperProgram() (string, error) {
	if p := os.Args[0]; filepath.IsAbs(p) {
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return filepath.Clean(p), nil
		}
	}
	return os.Executable()
}

// shQuote quotes s as one single-quoted word for /bin/sh.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func validOpenURL(raw string) bool {
	if len(raw) == 0 || len(raw) > 4096 {
		return false
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return false
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return true
	}
	return false
}

// marshalJSONNoEscape encodes v as compact JSON without turning &, < and >
// into \u escapes, so a long URL does not grow past the /open-url body cap.
func marshalJSONNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func validTermSessionID(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// runOpenURL is `handline open-url <url>`: the $BROWSER helper in shells
// started by handline term. It hands the URL to the terminal service on
// this computer's unix socket, which sends it to the app's attached
// terminal clients. It never opens a browser on this computer itself.
func runOpenURL(h *state.Home, args []string, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) != 1 || !validOpenURL(args[0]) {
		fmt.Fprint(stderr, text.OpenURLBadArgs)
		return 2
	}
	rawURL := args[0]
	sess := os.Getenv(termSessionEnv)
	if !validTermSessionID(sess) {
		return 1
	}
	if h.Missing() {
		return 1
	}
	payload, err := marshalJSONNoEscape(struct {
		Session string `json:"session"`
		URL     string `json:"url"`
	}{sess, rawURL})
	if err != nil {
		return 1
	}
	req, err := http.NewRequest(http.MethodPost, "http://term/open-url", bytes.NewReader(payload))
	if err != nil {
		return 1
	}
	req.Header.Set("Content-Type", "application/json")
	sock, err := h.SocketPath(state.TermSocket)
	if err != nil {
		return 1
	}
	res, err := unixClient(sock, 2*time.Second).Do(req)
	if err != nil {
		fmt.Fprint(stderr, text.OpenURLFailed)
		return 1
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return 1
	}
	var out struct {
		Delivered bool `json:"delivered"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 4<<10)).Decode(&out); err != nil {
		return 1
	}
	if out.Delivered {
		return 0
	}
	return 1
}
