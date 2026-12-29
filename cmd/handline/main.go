// Command handline gives the user's own devices files, terminals and VS Code
// on this computer, over Tailscale, with no password: a device the user
// approved once, of the user's own Tailscale account, gets in; nothing
// else does. docs/host-service.md is the contract.
//
//	handline up       install and start serve and term as background services
//	handline down | uninstall
//	handline serve    the gate, the files, and code-server when asked for
//	handline term     the shells, in a process of their own
//	handline open-url a URL from a shell, by way of the app
//	handline status | devices | folders | ide | version
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"syscall"

	"github.com/handline-sh/handline/internal/state"
)

// Version is set at build time (-ldflags "-X main.Version=…").
var Version = "0.1.0-dev"

// version is Version, with the commit it was built from when Go knows it.
func version() string {
	v := Version
	if bi, ok := debug.ReadBuildInfo(); ok {
		var rev, dirty string
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				if s.Value == "true" {
					dirty = "+dirty"
				}
			}
		}
		if len(rev) >= 12 {
			v += " (" + rev[:12] + dirty + ")"
		}
	}
	return v
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run is handline with its arguments; it returns the exit code.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, text.Usage)
		return 2
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "help", "-h", "--help":
		fmt.Fprint(stdout, text.Usage)
		return 0
	case "version", "--version":
		if len(rest) != 0 {
			fmt.Fprintf(stderr, text.BadArgs, cmd, "takes no arguments")
			return 2
		}
		fmt.Fprintf(stdout, text.Version, version())
		return 0
	case "serve", "term", "open-url", "status", "devices", "folders", "ide", "up", "down", "uninstall":
	default:
		fmt.Fprintf(stderr, text.UnknownCommand, cmd)
		return 2
	}

	// Only what sets handline up, or changes its settings, makes the state
	// folder. Asking how things are, or taking handline away, leaves a
	// computer without one as it is; up makes it once it knows that it can
	// install (makeHome).
	open := state.Look
	switch cmd {
	case "serve", "term":
		open = state.Open
	case "folders":
		if len(rest) > 0 {
			open = state.Open
		}
	}
	h, code := openHome(open, stderr)
	if h == nil {
		return code
	}
	defer h.Close()

	switch cmd {
	case "serve", "term":
		// --managed: started by launchd or systemd (handline up).
		managed := len(rest) == 1 && rest[0] == "--managed"
		if len(rest) != 0 && !managed {
			fmt.Fprintf(stderr, text.BadArgs, cmd, "takes no arguments")
			return 2
		}
		if cmd == "serve" {
			return serveMain(h, stderr, managed)
		}
		return termMain(h, stderr, managed)
	case "open-url":
		return runOpenURL(h, rest, stderr)
	}
	c := &cli{h: h, out: stdout, err: stderr, sys: newSysEnv()}
	switch cmd {
	case "status":
		if len(rest) != 0 {
			fmt.Fprintf(stderr, text.BadArgs, cmd, "takes no arguments")
			return 2
		}
		return c.status()
	case "devices":
		return c.devices(rest)
	case "ide":
		return c.ideCmd(rest)
	case "up":
		return c.up(rest)
	case "down":
		return c.down(rest)
	case "uninstall":
		return c.uninstall(rest)
	default:
		return c.foldersCmd(rest)
	}
}

func openHome(open func(string) (*state.Home, error), stderr io.Writer) (*state.Home, int) {
	dir, err := state.DefaultDir()
	if err != nil {
		fmt.Fprintf(stderr, text.NoHome, err)
		return nil, 1
	}
	h, err := open(dir)
	var ue *state.UnsafeError
	switch {
	case errors.As(err, &ue):
		fmt.Fprintf(stderr, text.UnsafeHome, ue.Path, ue.Why)
		return nil, 1
	case err != nil:
		fmt.Fprintf(stderr, text.NoHome, err)
		return nil, 1
	}
	return h, 0
}

// makeHome makes the state folder where Look found none.
func (c *cli) makeHome() bool {
	if !c.h.Missing() {
		return true
	}
	h, _ := openHome(state.Open, c.err)
	if h == nil {
		return false
	}
	c.h = h
	return true
}

// signalContext ends at SIGINT or SIGTERM.
func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
}

func serveMain(h *state.Home, stderr io.Writer, managed bool) int {
	logger := log.New(stderr, "serve: ", log.LstdFlags)
	ctx, cancel := signalContext()
	defer cancel()
	deps := defaultServeDeps(logger)
	deps.managed = managed
	if !managed {
		// Looking at guarded folders may make macOS ask the user; only
		// the background service, set up by `handline up` with the user at
		// the computer, does it.
		deps.denied = nil
	}
	err := runServe(ctx, h, deps)
	var ce *state.ConfigError
	var ue *state.UnsafeError
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errServeRunning):
		fmt.Fprint(stderr, text.ServeRunning)
		return 1
	case errors.As(err, &ce):
		fmt.Fprintf(stderr, text.BadConfig, ce)
		return 1
	case errors.As(err, &ue):
		fmt.Fprintf(stderr, text.RefusedPath, ue.Path, ue.Why)
		return 1
	}
	logger.Printf("%v", err)
	return 1
}

func termMain(h *state.Home, stderr io.Writer, managed bool) int {
	logger := log.New(stderr, "term: ", log.LstdFlags)
	err := runTerm(h, logger, managed)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errTermRunning):
		fmt.Fprint(stderr, text.TermRunning)
		return 1
	}
	logger.Printf("%v", err)
	return 1
}

// cleanPath makes a path the user typed absolute and clean, with ~ for the
// home folder.
func cleanPath(p string) (string, bool) {
	home, _ := os.UserHomeDir()
	switch {
	case p == "":
		return "", false
	case p == "~":
		p = home
	case len(p) > 1 && p[:2] == "~/":
		p = filepath.Join(home, p[2:])
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", false
	}
	return filepath.Clean(abs), true
}

func discardLogger() *log.Logger { return log.New(io.Discard, "", 0) }
