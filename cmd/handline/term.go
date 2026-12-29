package main

import (
	"errors"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/handline-sh/handline/internal/gate"
	"github.com/handline-sh/handline/internal/state"
	"github.com/handline-sh/handline/term"
)

var errTermRunning = errors.New("term is already running")

// runTerm is `handline term`: the shells, on term.sock, until SIGINT or
// SIGTERM. Reaching the socket (0600, in the 0700 folder, this user only)
// is the permission: serve's gate has decided who gets this far, and
// checks again what stays open.
//
// Managed (`term --managed`, by launchd or systemd), it waits for a term
// that runs already, one started by an earlier serve, to end, and takes
// over then: the shells of the old one are not ended for it.
func runTerm(h *state.Home, logger *log.Logger, managed bool) error {
	// Nothing inherited may reach a shell.
	term.PrepareProcess()
	ctx, cancel := signalContext()
	defer cancel()

	unlock, err := takeLock(ctx, h, state.TermLock, managed, logger, errTermRunning)
	if err != nil {
		return err
	}
	if unlock == nil {
		return nil
	}
	defer unlock()
	ln, err := h.Listen(state.TermSocket)
	if errors.Is(err, state.ErrRunning) {
		return errTermRunning
	}
	if err != nil {
		return err
	}
	helper, err := writeBrowserHelper(h)
	if err != nil {
		logger.Printf("could not write the browser helper: %v", err)
		helper = ""
	}
	svc := term.New(term.Options{Auth: term.Trusted{}, Logger: logger, Version: version(), BrowserHelper: helper})
	srv := &http.Server{
		Handler:           svc,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          log.New(gate.Discard{}, "", 0),
	}
	logger.Printf("started (pid %d)", os.Getpid())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	logger.Printf("stopping")
	exit := time.AfterFunc(5*time.Second, func() {
		logger.Printf("did not stop in time; exiting")
		os.Exit(1)
	})
	_ = srv.Close()
	n := svc.Shutdown()
	exit.Stop()
	logger.Printf("stopped; ended %d running sessions", n)
	return nil
}
