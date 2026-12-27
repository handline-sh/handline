package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/handline-sh/handline/internal/state"
)

// cli runs the commands that talk to a running serve, or, when none runs,
// do what they can on the files themselves.
type cli struct {
	h        *state.Home
	out, err io.Writer
	sys      *sysEnv
	con      *console
}

func (c *cli) control() control {
	return control{sock: c.h.Path(state.ControlSocket)}
}

// direct runs fn while no serve can start: with serve's lock held. It is
// false when a serve holds the lock but did not answer.
func (c *cli) direct(fn func() int) (int, bool) {
	unlock, ok, err := c.h.Lock(state.ServeLock)
	if err != nil {
		fmt.Fprintf(c.err, text.ControlFailed, err)
		return 1, true
	}
	if !ok {
		return 0, false
	}
	defer unlock()
	return fn(), true
}

func (c *cli) notAnswering() int {
	fmt.Fprint(c.err, text.NotAnswering)
	return 1
}

func shortDate(t time.Time) string {
	if t.IsZero() {
		return "?"
	}
	return t.Local().Format("2006-01-02 15:04")
}

func homeDir() string {
	h, _ := os.UserHomeDir()
	return h
}

// --- status ---------------------------------------------------------------

func (c *cli) status() int {
	var st statusJSON
	err := c.control().call(http.MethodGet, "/v1/status", nil, &st)
	if err == nil {
		c.printStatus(st)
		return 0
	}
	if !errors.Is(err, errNotRunning) {
		fmt.Fprintf(c.err, text.ControlFailed, err)
		return 1
	}
	code, ok := c.direct(func() int {
		fmt.Fprint(c.out, text.StatusNotRunning)
		srv := &server{termSock: c.h.Path(state.TermSocket)}
		running, _, alive := srv.termHealth()
		c.printTerm(alive, running)
		cfg, err := c.h.ReadConfig()
		if err != nil {
			fmt.Fprintf(c.err, text.BadConfig, err)
			return 1
		}
		if ide, err := newCodeServer(c.h, cfg.CodeServer, nil); err == nil {
			c.printIDE(ide.State())
		}
		c.printFolders(cfg.FolderList(homeDir()))
		if list, err := c.h.ReadDevices(); err != nil {
			fmt.Fprintf(c.out, text.StatusDevicesBad, err)
		} else {
			fmt.Fprintf(c.out, text.StatusDevices, len(list), 0)
		}
		if c.h.Missing() {
			fmt.Fprintf(c.out, text.StatusNoHome, c.h.Dir)
		} else {
			fmt.Fprintf(c.out, text.StatusHome, c.h.Dir)
		}
		fmt.Fprint(c.out, text.StatusStartHint)
		return 3
	})
	if !ok {
		return c.notAnswering()
	}
	return code
}

// printStatus says how a running serve is.
func (c *cli) printStatus(st statusJSON) {
	fmt.Fprintf(c.out, text.StatusRunning, st.Pid, st.Version)
	switch {
	case st.Listen != "" && !st.Tailscale:
		// The listener stays, so that all goes on by itself later.
		fmt.Fprintf(c.out, text.StatusListenNoTS, st.Listen)
	case st.Listen != "":
		fmt.Fprintf(c.out, text.StatusListening, st.Listen)
	case st.ListenError == listenInUse:
		port := state.DefaultPort
		if cfg, err := c.h.ReadConfig(); err == nil {
			port = cfg.ListenPort()
		}
		fmt.Fprintf(c.out, text.StatusPortInUse, port, port)
	case st.ListenError != "" && st.Tailscale:
		fmt.Fprintf(c.out, text.StatusListenError, st.ListenError)
	default:
		fmt.Fprint(c.out, text.StatusNotListen)
	}
	switch {
	case !st.Tailscale:
		fmt.Fprint(c.out, text.StatusTSDown)
	case st.Tagged:
		fmt.Fprintf(c.out, text.StatusTSTagged, st.Name)
	default:
		fmt.Fprintf(c.out, text.StatusTS, st.Name)
	}
	c.printTerm(st.Terminal, st.Shells)
	c.printIDE(st.IDE)
	c.printFolders(st.Folders)
	if len(st.Blocked) > 0 {
		fmt.Fprintf(c.out, text.StatusBlocked, strings.Join(st.Blocked, ", "))
	}
	if st.Asking != "" {
		fmt.Fprintf(c.out, text.StatusAsking, st.Asking)
	}
	if st.DevicesError != "" {
		fmt.Fprintf(c.out, text.StatusDevicesBad, st.DevicesError)
	} else {
		fmt.Fprintf(c.out, text.StatusDevices, st.Approved, st.Waiting)
	}
	fmt.Fprintf(c.out, text.StatusHome, c.h.Dir)
}

func (c *cli) printTerm(alive bool, shells int) {
	if alive {
		fmt.Fprintf(c.out, text.StatusTerm, shells)
	} else {
		fmt.Fprint(c.out, text.StatusTermDown)
	}
}

func (c *cli) printIDE(st string) {
	f, ok := text.StatusIDE[st]
	if !ok {
		return
	}
	if strings.Contains(f, "%s") {
		fmt.Fprintf(c.out, f, c.h.Path(state.LogsDir+"/code-server.log"))
		return
	}
	fmt.Fprint(c.out, f)
}

func (c *cli) printFolders(folders []string) {
	if len(folders) == 0 {
		fmt.Fprint(c.out, text.StatusNoFolders)
		return
	}
	fmt.Fprintf(c.out, text.StatusFolders, strings.Join(folders, ", "))
}

// --- devices --------------------------------------------------------------

func (c *cli) devices(args []string) int {
	switch {
	case len(args) == 0:
		return c.listDevices()
	case len(args) == 1 && args[0] == "allow":
		return c.allowAsk()
	case len(args) == 2 && args[0] == "allow":
		return c.allow(args[1])
	case len(args) == 2 && args[0] == "remove":
		return c.remove(args[1])
	}
	fmt.Fprintf(c.err, text.BadArgs, "devices", "want: devices, devices allow [<name|id>], devices remove <name|id>")
	return 2
}

func (c *cli) listDevices() int {
	var d devicesJSON
	err := c.control().call(http.MethodGet, "/v1/devices", nil, &d)
	running := err == nil
	if errors.Is(err, errNotRunning) {
		code, ok := c.direct(func() int {
			list, err := c.h.ReadDevices()
			if err != nil {
				d.Error = err.Error()
			}
			d.Approved = list
			return 0
		})
		if !ok {
			return c.notAnswering()
		}
		if code != 0 {
			return code
		}
	} else if err != nil {
		fmt.Fprintf(c.err, text.ControlFailed, err)
		return 1
	}
	if d.Error != "" {
		fmt.Fprintf(c.err, text.DevicesUnreadable, d.Error)
		return 1
	}
	if len(d.Approved) == 0 && len(d.Waiting) == 0 {
		fmt.Fprint(c.out, text.DevicesNone)
	}
	if len(d.Approved) > 0 {
		fmt.Fprint(c.out, text.DevicesApproved)
		for _, dv := range d.Approved {
			fmt.Fprintf(c.out, text.DevicesLine, shown(dv.Name), dv.ID, shortDate(dv.Approved))
		}
	}
	switch {
	case !running:
		fmt.Fprint(c.out, text.DevicesWaitingOff)
	case len(d.Waiting) > 0:
		fmt.Fprint(c.out, text.DevicesWaiting)
		for _, w := range d.Waiting {
			fmt.Fprintf(c.out, text.DevicesWaitingLine, shown(w.Name), w.ID, shortDate(w.Last))
		}
		fmt.Fprint(c.out, text.DevicesAllowHint)
	case len(d.Approved) > 0:
		fmt.Fprint(c.out, text.DevicesNoWaiting)
	}
	return 0
}

// shown cleans a name once more before it reaches the terminal: what came
// from devices.json may have been edited by hand.
func shown(name string) string {
	n := state.CleanName(name)
	if n == "" {
		return "(no name)"
	}
	return n
}

func (c *cli) allow(who string) int {
	var a deviceAnswer
	err := c.control().call(http.MethodPost, "/v1/devices/allow", whoJSON{who}, &a)
	if errors.Is(err, errNotRunning) {
		// Only a running serve has a waiting list.
		code, ok := c.direct(func() int {
			fmt.Fprint(c.err, text.AllowNeedsServe)
			return 1
		})
		if !ok {
			return c.notAnswering()
		}
		return code
	}
	return c.deviceResult(err, a, who, true)
}

func (c *cli) remove(who string) int {
	var a deviceAnswer
	err := c.control().call(http.MethodPost, "/v1/devices/remove", whoJSON{who}, &a)
	if errors.Is(err, errNotRunning) {
		code, ok := c.direct(func() int {
			dv, err := state.NewDevices(c.h, discardLogger()).Remove(who)
			return c.deviceResult(asControl(err), deviceAnswer{Device: dv}, who, false)
		})
		if !ok {
			return c.notAnswering()
		}
		return code
	}
	return c.deviceResult(err, a, who, false)
}

func asControl(err error) error {
	if err == nil {
		return nil
	}
	return devicesCode(err)
}

func (c *cli) deviceResult(err error, a deviceAnswer, who string, allow bool) int {
	var ce *controlError
	switch {
	case err == nil && allow:
		fmt.Fprintf(c.out, text.Allowed, shown(a.Device.Name), a.Device.ID)
		return 0
	case err == nil && a.Ended > 0:
		fmt.Fprintf(c.out, text.RemovedEnded, shown(a.Device.Name), a.Device.ID, a.Ended)
		return 0
	case err == nil:
		fmt.Fprintf(c.out, text.Removed, shown(a.Device.Name), a.Device.ID)
		return 0
	case !errors.As(err, &ce):
		fmt.Fprintf(c.err, text.ControlFailed, err)
		return 1
	}
	switch ce.Code {
	case codeApproved:
		fmt.Fprintf(c.out, text.AlreadyApproved, shown(a.Device.Name), a.Device.ID)
		return 0
	case codeNoMatch:
		if allow {
			fmt.Fprintf(c.err, text.NoWaitingMatch, who)
		} else {
			fmt.Fprintf(c.err, text.NoMatch, who)
		}
	case codeAmbiguous:
		fmt.Fprintf(c.err, text.Ambiguous, who)
	case codeUnreadable:
		fmt.Fprintf(c.err, text.DevicesUnreadable, ce.Message)
	default:
		fmt.Fprintf(c.err, text.ControlFailed, ce)
	}
	return 1
}

// --- folders --------------------------------------------------------------

func (c *cli) foldersCmd(args []string) int {
	switch {
	case len(args) == 0:
		return c.listFolders()
	case len(args) == 2 && (args[0] == "add" || args[0] == "remove"):
		return c.changeFolder(args[1], args[0] == "add")
	}
	fmt.Fprintf(c.err, text.BadArgs, "folders", "want: folders, folders add <path>, folders remove <path>")
	return 2
}

func (c *cli) listFolders() int {
	var f foldersJSON
	err := c.control().call(http.MethodGet, "/v1/folders", nil, &f)
	if errors.Is(err, errNotRunning) {
		code, ok := c.direct(func() int {
			cfg, err := c.h.ReadConfig()
			if err != nil {
				fmt.Fprintf(c.err, text.BadConfig, err)
				return 1
			}
			f = foldersJSON{Folders: cfg.FolderList(homeDir()), Default: cfg.Folders == nil}
			return 0
		})
		if !ok {
			return c.notAnswering()
		}
		if code != 0 {
			return code
		}
	} else if err != nil {
		fmt.Fprintf(c.err, text.ControlFailed, err)
		return 1
	}
	if len(f.Folders) == 0 {
		fmt.Fprint(c.out, text.FoldersNone)
		return 0
	}
	fmt.Fprint(c.out, text.FoldersHeader)
	for _, p := range f.Folders {
		if f.Default {
			fmt.Fprintf(c.out, text.FoldersDefault, p)
		} else {
			fmt.Fprintf(c.out, "  %s\n", p)
		}
	}
	return 0
}

func (c *cli) changeFolder(arg string, add bool) int {
	p, ok := cleanPath(arg)
	if !ok {
		fmt.Fprintf(c.err, text.FolderNotAbs, arg)
		return 1
	}
	var f foldersJSON
	err := c.control().call(http.MethodPost, map[bool]string{true: "/v1/folders/add", false: "/v1/folders/remove"}[add], pathJSON{p}, &f)
	running := true
	if errors.Is(err, errNotRunning) {
		running = false
		code, ok := c.direct(func() int {
			_, cerr := changeFolders(c.h, homeDir(), p, add)
			if cerr != nil {
				err = cerr
				return 1
			}
			err = nil
			return 0
		})
		if !ok {
			return c.notAnswering()
		}
		_ = code
	}
	var ce *controlError
	switch {
	case err == nil:
		if add {
			fmt.Fprintf(c.out, text.FolderAdded, p)
		} else {
			fmt.Fprintf(c.out, text.FolderRemoved, p)
		}
		if running {
			fmt.Fprint(c.out, text.FoldersApplied)
		} else {
			fmt.Fprint(c.out, text.FoldersNextRun)
		}
		return 0
	case !errors.As(err, &ce):
		fmt.Fprintf(c.err, text.ControlFailed, err)
		return 1
	}
	switch ce.Code {
	case codeExists:
		fmt.Fprintf(c.out, text.FolderExists, p)
		return 0
	case codeNotThere:
		fmt.Fprintf(c.err, text.FolderNotThere, p)
	case codeMissing:
		fmt.Fprintf(c.err, text.FolderMissing, p)
	case codeNotDir:
		fmt.Fprintf(c.err, text.FolderNotDir, p)
	case codeNotAbs:
		fmt.Fprintf(c.err, text.FolderNotAbs, arg)
	default:
		fmt.Fprintf(c.err, text.ControlFailed, ce)
	}
	return 1
}
