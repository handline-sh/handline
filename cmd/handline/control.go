package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/handline-sh/handline/internal/gate"
	"github.com/handline-sh/handline/internal/state"
)

// The control socket: HTTP on serve.sock (0600, in the 0700 folder, peers
// checked to be this user), for the commands that need the running serve
// to act at once. JSON in and out.

type statusJSON struct {
	Pid       int    `json:"pid"`
	Version   string `json:"version"`
	Listen    string `json:"listen"`
	Tailscale bool   `json:"tailscale"`
	// Tagged is this computer signed in with a tag: the gate lets nobody
	// in then.
	Tagged       bool     `json:"tagged,omitempty"`
	Name         string   `json:"name"`
	Terminal     bool     `json:"terminal"`
	Shells       int      `json:"shells"`
	TermPid      int      `json:"termPid"`
	IDE          string   `json:"ide"`
	IDEPid       int      `json:"idePid"`
	Folders      []string `json:"folders"`
	Approved     int      `json:"approved"`
	Waiting      int      `json:"waiting"`
	DevicesError string   `json:"devicesError,omitempty"`
	Open         int      `json:"open"`
	// ListenError is why serve cannot listen: listenInUse, or a reason.
	ListenError string `json:"listenError,omitempty"`
	// Blocked are folders macOS does not let serve read; Probed is
	// whether that has been looked at yet.
	Blocked []string `json:"blocked,omitempty"`
	Probed  bool     `json:"probed"`
	// Asking is the folder macOS has been asking about, on the
	// computer's screen, for a while: whether handline may read it.
	Asking      string `json:"asking,omitempty"`
	TermVersion string `json:"termVersion,omitempty"`
	Managed     bool   `json:"managed"`
}

type devicesJSON struct {
	Approved []state.Device  `json:"approved"`
	Waiting  []state.Waiting `json:"waiting"`
	Error    string          `json:"error,omitempty"`
}

type whoJSON struct {
	Who string `json:"who"`
}

type pathJSON struct {
	Path string `json:"path"`
}

type deviceAnswer struct {
	Device state.Device `json:"device"`
	Ended  int          `json:"ended"`
}

type foldersJSON struct {
	Folders []string `json:"folders"`
	Default bool     `json:"default"`
}

// Error codes of the control socket.
const (
	codeNoMatch    = "no_match"
	codeAmbiguous  = "ambiguous"
	codeApproved   = "approved"
	codeUnreadable = "unreadable"
	codeExists     = "exists"
	codeNotThere   = "not_there"
	codeMissing    = "missing"
	codeNotDir     = "not_dir"
	codeNotAbs     = "not_abs"
	codeFailed     = "failed"
)

type controlError struct {
	Code    string `json:"error"`
	Message string `json:"message,omitempty"`
}

func (e *controlError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return e.Code
}

func devicesCode(err error) *controlError {
	var de *state.DevicesError
	switch {
	case errors.Is(err, state.ErrNoMatch):
		return &controlError{Code: codeNoMatch}
	case errors.Is(err, state.ErrAmbiguous):
		return &controlError{Code: codeAmbiguous}
	case errors.Is(err, state.ErrApproved):
		return &controlError{Code: codeApproved}
	case errors.As(err, &de):
		return &controlError{Code: codeUnreadable, Message: de.Why}
	}
	return &controlError{Code: codeFailed, Message: err.Error()}
}

func (s *server) status(ctx context.Context) statusJSON {
	st := statusJSON{Pid: os.Getpid(), Version: version(), Listen: s.listenAddr(), Folders: s.folders(), Open: s.gate.OpenCount()}
	if self, ok := s.tailscaleNow(ctx); ok {
		st.Tailscale, st.Name, st.Tagged = true, self.Name, self.Tagged
	}
	ti := askTerm(s.termSock)
	st.Shells, st.TermPid, st.Terminal, st.TermVersion = ti.Running, ti.Pid, ti.OK, ti.Version
	s.mu.Lock()
	st.ListenError, st.Blocked, st.Probed = s.listenErr, s.blocked, s.probed
	st.Asking = s.askingLocked(time.Now())
	s.mu.Unlock()
	st.Managed = s.deps.managed
	st.IDE, st.IDEPid = s.ide.State(), s.ide.Pid()
	approved, waiting, err := s.devices.List()
	st.Approved, st.Waiting = len(approved), len(waiting)
	if err != nil {
		st.DevicesError = err.Error()
	}
	return st
}

// askAgainAfter is the pause before Tailscale is asked once more.
const askAgainAfter = 300 * time.Millisecond

// tailscaleNow asks Tailscale who this computer is, and whether it is
// connected at all. A question that merely fails is asked once more: one
// that went wrong is not an outage, and status must not say so now and
// then while all is well. A clear "not running" counts at once.
func (s *server) tailscaleNow(ctx context.Context) (gate.Self, bool) {
	for try := 0; ; try++ {
		lctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		self, err := s.cached.Self(lctx)
		cancel()
		if err == nil {
			return self, true
		}
		if try > 0 || errors.Is(err, gate.ErrNotRunning) {
			return gate.Self{}, false
		}
		select {
		case <-ctx.Done():
			return gate.Self{}, false
		case <-time.After(askAgainAfter):
		}
	}
}

func (s *server) controlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, r *http.Request) {
		writeControl(w, s.status(r.Context()), nil)
	})
	mux.HandleFunc("GET /v1/devices", func(w http.ResponseWriter, r *http.Request) {
		approved, waiting, err := s.devices.List()
		out := devicesJSON{Approved: approved, Waiting: waiting}
		if err != nil {
			out.Error = err.Error()
		}
		writeControl(w, out, nil)
	})
	mux.HandleFunc("POST /v1/devices/allow", func(w http.ResponseWriter, r *http.Request) {
		var in whoJSON
		if !readControl(w, r, &in) {
			return
		}
		dv, err := s.devices.Allow(in.Who)
		if err != nil && !errors.Is(err, state.ErrApproved) {
			writeControl(w, nil, devicesCode(err))
			return
		}
		if err == nil {
			s.logger.Printf("a device was approved")
		}
		writeControl(w, deviceAnswer{Device: dv}, codeIf(err))
	})
	mux.HandleFunc("POST /v1/devices/remove", func(w http.ResponseWriter, r *http.Request) {
		var in whoJSON
		if !readControl(w, r, &in) {
			return
		}
		dv, err := s.devices.Remove(in.Who)
		if err != nil {
			writeControl(w, nil, devicesCode(err))
			return
		}
		n := s.gate.EndNode(dv.ID)
		s.logger.Printf("a device was removed; ended %d open requests", n)
		writeControl(w, deviceAnswer{Device: dv, Ended: n}, nil)
	})
	mux.HandleFunc("GET /v1/folders", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		out := foldersJSON{Folders: s.cfg.FolderList(s.homeDir), Default: s.cfg.Folders == nil}
		s.mu.Unlock()
		writeControl(w, out, nil)
	})
	folderOp := func(add bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var in pathJSON
			if !readControl(w, r, &in) {
				return
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			cfg, cerr := changeFolders(s.h, s.homeDir, in.Path, add)
			if cerr != nil {
				writeControl(w, nil, cerr)
				return
			}
			s.cfg = cfg
			s.probeFoldersLocked()
			s.logger.Printf("the folders changed")
			writeControl(w, foldersJSON{Folders: cfg.FolderList(s.homeDir), Default: cfg.Folders == nil}, nil)
		}
	}
	mux.HandleFunc("POST /v1/folders/add", folderOp(true))
	mux.HandleFunc("POST /v1/folders/remove", folderOp(false))
	mux.HandleFunc("POST /v1/ide/start", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), ideStartTimeout)
		defer cancel()
		writeControl(w, map[string]string{"ide": s.ide.Ensure(ctx)}, nil)
	})
	return mux
}

func codeIf(err error) *controlError {
	if err == nil {
		return nil
	}
	return devicesCode(err)
}

// changeFolders adds or removes a folder in config.json, read fresh: the
// file is the truth, and an unreadable one is not written over. path is
// absolute and clean already.
func changeFolders(h *state.Home, home, path string, add bool) (state.Config, *controlError) {
	cfg, err := h.ReadConfig()
	if err != nil {
		return cfg, &controlError{Code: codeFailed, Message: err.Error()}
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return cfg, &controlError{Code: codeNotAbs}
	}
	list := append([]string{}, cfg.FolderList(home)...)
	at := -1
	for i, f := range list {
		if f == path {
			at = i
		}
	}
	if add {
		if at >= 0 {
			return cfg, &controlError{Code: codeExists}
		}
		fi, err := os.Stat(path)
		switch {
		case err != nil:
			return cfg, &controlError{Code: codeMissing}
		case !fi.IsDir():
			return cfg, &controlError{Code: codeNotDir}
		}
		list = append(list, path)
	} else {
		if at < 0 {
			return cfg, &controlError{Code: codeNotThere}
		}
		list = append(list[:at], list[at+1:]...)
	}
	cfg.Folders = list
	if err := h.WriteConfig(cfg); err != nil {
		return cfg, &controlError{Code: codeFailed, Message: err.Error()}
	}
	return cfg, nil
}

func readControl(w http.ResponseWriter, r *http.Request, v any) bool {
	b, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err == nil {
		err = json.Unmarshal(b, v)
	}
	if err != nil {
		writeControl(w, nil, &controlError{Code: codeFailed, Message: "bad request"})
		return false
	}
	return true
}

// writeControl answers v, or the error with v beside it.
func writeControl(w http.ResponseWriter, v any, cerr *controlError) {
	w.Header().Set("Content-Type", "application/json")
	if cerr != nil {
		w.WriteHeader(http.StatusConflict)
		body := map[string]any{"error": cerr.Code}
		if cerr.Message != "" {
			body["message"] = cerr.Message
		}
		if v != nil {
			body["answer"] = v
		}
		_ = json.NewEncoder(w).Encode(body)
		return
	}
	_ = json.NewEncoder(w).Encode(v)
}

// errNotRunning is a control socket nobody listens on.
var errNotRunning = errors.New("not running")

// control is the commands' side of the socket.
type control struct {
	sock string
}

// call sends in (nil for GET) and decodes the answer into out. A control
// error comes back as *controlError, with out filled from "answer" if
// there was one.
func (c control) call(method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, "http://handline"+path, body)
	res, err := unixClient(c.sock, 90*time.Second).Do(req)
	if err != nil {
		// Nobody listening, or a socket left behind: the caller takes the
		// lock to tell these from a serve that hangs.
		return errNotRunning
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err
	}
	if res.StatusCode == http.StatusConflict {
		var e struct {
			Code    string          `json:"error"`
			Message string          `json:"message"`
			Answer  json.RawMessage `json:"answer"`
		}
		if err := json.Unmarshal(b, &e); err != nil {
			return err
		}
		if len(e.Answer) > 0 && out != nil {
			_ = json.Unmarshal(e.Answer, out)
		}
		return &controlError{Code: e.Code, Message: e.Message}
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("answered %d", res.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}
