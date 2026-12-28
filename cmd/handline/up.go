package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/handline-sh/handline/internal/state"
)

// flags parses the few flags of up, down and uninstall: known ones only,
// and no other arguments.
func flags(args []string, known ...string) (map[string]bool, bool) {
	set := map[string]bool{}
	for _, a := range args {
		a = strings.TrimLeft(a, "-")
		if a == "y" {
			a = "yes"
		}
		ok := false
		for _, k := range known {
			if a == k {
				ok = true
			}
		}
		if !ok {
			return nil, false
		}
		set[a] = true
	}
	return set, true
}

// console is the command's one reader of the terminal: a second would
// take lines meant for the first.
func (c *cli) console() *console {
	if c.con == nil {
		c.con = &console{out: c.out, in: c.sys.in}
	}
	return c.con
}

// tilde shows a path under the home folder with ~.
func (c *cli) tilde(p string) string {
	if h := c.sys.home; h != "" && within(p, h) {
		return "~" + strings.TrimPrefix(p, h)
	}
	return p
}

// --- up ---------------------------------------------------------------------

func (c *cli) up(args []string) int {
	f, ok := flags(args, "yes", "restart-terminal")
	if !ok {
		fmt.Fprintf(c.err, text.BadArgs, "up", "want: up [--yes] [--restart-terminal]")
		return 2
	}
	if os.Geteuid() == 0 {
		fmt.Fprint(c.err, text.UpAsRoot)
		return 1
	}
	interactive := c.sys.tty && !f["yes"]
	ctx, cancel := c.sys.interrupt()
	defer cancel()

	pf, err := c.sys.paths()
	if err != nil {
		fmt.Fprintf(c.err, text.UpNoProgram, err)
		return 1
	}
	program, err := pf.programPath()
	var pe *pathError
	switch {
	case errors.As(err, &pe) && errors.Is(err, errTempProgram):
		fmt.Fprintf(c.err, text.UpTempProgram, pe.path)
		return 1
	case errors.As(err, &pe) && errors.Is(err, errVersionedProgram):
		fmt.Fprintf(c.err, text.UpVersionedProgram, pe.path)
		return 1
	case err != nil:
		fmt.Fprintf(c.err, text.UpNoProgram, err)
		return 1
	}
	svc, err := c.sys.services(c.sys.home)
	if err != nil {
		fmt.Fprintf(c.err, "handline: %v\n", err)
		return 1
	}
	serveSt, err := svc.State(jobServe)
	if err != nil {
		fmt.Fprintf(c.err, text.ServiceFailed, err)
		return 1
	}

	// What it is about to do, before it does anything.
	if serveSt.Loaded {
		fmt.Fprintf(c.out, text.UpAgain, version())
	} else {
		fmt.Fprintf(c.out, text.UpIntro, svc.Kind(), c.tilde(svc.File(jobServe)), c.tilde(svc.File(jobTerm)), c.tilde(c.h.Dir))
	}

	ts := c.sys.tailscale(ctx)
	c.printTailscale(ts)

	// Not before: where up refuses to install, it leaves nothing behind.
	looked := c.h
	if !c.makeHome() {
		return 1
	}
	if c.h != looked {
		defer c.h.Close()
	}
	cfg, code := c.chooseFolders(ctx, interactive)
	if code >= 0 {
		return code
	}
	if interactive {
		if ide, err := newCodeServer(c.h, cfg.CodeServer, nil); err == nil {
			if _, ok := ide.find(); !ok {
				if cfg.CodeServer != "" {
					fmt.Fprintf(c.out, text.UpIDEConfigMissing, c.tilde(cfg.CodeServer))
				} else if code := c.offerIDE(ctx); code != 0 {
					return code
				}
			}
		}
	}

	// Install, or update, the definitions and the processes.
	specs := jobSpecs(c.h, program, pf.servicePath(program), c.sys.home)
	changed := map[string]bool{}
	for _, s := range specs {
		ch, err := svc.Write(s)
		if err != nil {
			fmt.Fprintf(c.err, text.ServiceFailed, err)
			return 1
		}
		changed[s.Name] = ch
	}
	if code := c.upTerm(svc, changed[jobTerm], f["restart-terminal"]); code != 0 {
		return code
	}
	st, code := c.upServe(svc, changed[jobServe], ts)
	if code != 0 {
		return code
	}
	if st.ListenError == listenInUse {
		fmt.Fprintf(c.out, text.PortInUse, cfg.ListenPort(), cfg.ListenPort())
	}
	if len(st.Blocked) > 0 {
		c.printBlocked(st.Blocked, program)
	}
	if st.Asking != "" {
		fmt.Fprintf(c.out, text.UpAsking, c.tilde(st.Asking))
	}

	// The first device.
	switch {
	case st.Approved > 0:
	case ts.State != tsRunning || ts.Tagged:
		fmt.Fprint(c.out, text.UpAllowLater)
	case !interactive:
		fmt.Fprintf(c.out, text.UpNoWait, ts.Name)
	default:
		fmt.Fprintf(c.out, text.UpWaitDevice, ts.Name)
		c.waitForDevice(ctx, c.console())
	}
	fmt.Fprintln(c.out)
	c.status()
	// Last, below the status: it is what stays on the screen.
	for _, h := range svc.Hints() {
		fmt.Fprint(c.out, h)
	}
	return 0
}

// printTailscale says what keeps the app from reaching this computer, if
// anything, and how to fix it.
func (c *cli) printTailscale(ts tsInfo) {
	switch {
	case ts.State == tsMissing:
		fmt.Fprint(c.out, text.TSMissing)
	case ts.State == tsDown:
		fmt.Fprint(c.out, text.TSDown)
	case ts.State == tsNeedsLogin:
		fmt.Fprint(c.out, text.TSNeedsLogin)
	case ts.State == tsNeedsAdmin:
		fmt.Fprint(c.out, text.TSNeedsAdmin)
	case ts.State == tsStarting:
		fmt.Fprint(c.out, text.TSStarting)
	case ts.Tagged:
		fmt.Fprintf(c.out, text.TSTagged, ts.Name, strings.Join(ts.Tags, ", "))
	default:
		fmt.Fprintf(c.out, text.TSRunning, ts.Name, ts.IP)
	}
}

// chooseFolders asks which folders the app may use, the first time only:
// once config.json exists the choice has been made, and `handline folders`
// changes it. code is -1 to go on.
func (c *cli) chooseFolders(ctx context.Context, interactive bool) (state.Config, int) {
	_, err := c.h.ReadFile(state.ConfigFile)
	if err == nil || !errors.Is(err, fs.ErrNotExist) {
		return c.keptFolders()
	}
	cfg := state.Config{}
	if interactive {
		con := c.console()
		fmt.Fprintf(c.out, text.UpFoldersAsk, c.sys.home)
		for {
			a, err := con.ask(ctx, text.UpFoldersPrompt)
			if errors.Is(err, errInterrupted) {
				fmt.Fprint(c.out, text.UpStopped)
				return cfg, 130
			}
			if err != nil || a == "" {
				break
			}
			list, bad := c.parseFolders(a)
			if bad != "" {
				fmt.Fprint(c.out, bad)
				continue
			}
			if len(list) != 1 || list[0] != c.sys.home {
				cfg.Folders = list
			}
			break
		}
	}
	// Written only if still missing: while the question was open, another
	// handline up or `handline folders add` may have made the choice, and that
	// one stands.
	err = c.h.CreateConfig(cfg)
	if errors.Is(err, fs.ErrExist) {
		return c.keptFolders()
	}
	if err != nil {
		fmt.Fprintf(c.err, text.BadConfig, err)
		return cfg, 1
	}
	fmt.Fprintf(c.out, text.UpFoldersSet, c.tildeList(cfg.FolderList(c.sys.home)))
	return cfg, -1
}

// keptFolders goes on with the folders config.json lists.
func (c *cli) keptFolders() (state.Config, int) {
	cfg, err := c.h.ReadConfig()
	if err != nil {
		fmt.Fprintf(c.err, text.BadConfig, err)
		return cfg, 1
	}
	fmt.Fprintf(c.out, text.UpFoldersKept, c.tildeList(cfg.FolderList(c.sys.home)))
	return cfg, -1
}

func (c *cli) tildeList(ps []string) string {
	if len(ps) == 0 {
		return "none"
	}
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = c.tilde(p)
	}
	return strings.Join(out, ", ")
}

// parseFolders reads "a, b, c": existing folders, made absolute; bad says
// what is wrong with one.
func (c *cli) parseFolders(a string) (list []string, bad string) {
	for _, part := range strings.Split(a, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		p, ok := cleanPath(part)
		if !ok {
			return nil, fmt.Sprintf(text.FolderNotAbs, part)
		}
		fi, err := os.Stat(p)
		switch {
		case err != nil:
			return nil, fmt.Sprintf(text.FolderMissing, p)
		case !fi.IsDir():
			return nil, fmt.Sprintf(text.FolderNotDir, p)
		}
		dup := false
		for _, x := range list {
			dup = dup || x == p
		}
		if !dup {
			list = append(list, p)
		}
	}
	if len(list) == 0 {
		return nil, text.UpFoldersNone
	}
	return list, ""
}

// upTerm starts the terminal service, or updates it when that ends no
// shells: an older one with shells open is left alone, unless asked, and
// so is one that runs but does not answer, since it may hold shells.
func (c *cli) upTerm(svc services, changed, replace bool) int {
	st, err := svc.State(jobTerm)
	if err != nil {
		fmt.Fprintf(c.err, text.ServiceFailed, err)
		return 1
	}
	sock := c.h.Path(state.TermSocket)
	ti := c.askTermWaiting(st)
	outside := ti.OK && ti.Pid != st.Pid
	if outside {
		// A term an earlier serve started: the service's waits for it.
		if !replace {
			fmt.Fprintf(c.out, text.UpTermOutside, ti.Pid, ti.Running)
		} else if ti.Pid > 1 {
			fmt.Fprintf(c.out, text.UpTermEnding, ti.Running)
			_ = syscall.Kill(ti.Pid, syscall.SIGTERM)
		}
	}
	// The job runs and does not answer: hung, or of another HANDLINE_HOME,
	// whose socket is not this one (the definition has changed then, so
	// a changed definition is no reason to reload it either).
	silent := !ti.OK && st.Loaded && st.Pid > 0
	act := ""
	switch {
	case !st.Loaded:
		err, act = svc.Load(jobTerm), "load"
	case outside && replace:
		act = "restart" // the service's term takes over as the other ends
	case outside:
		// The service's term waits for the lock; nothing to restart.
	case silent && !replace:
		fmt.Fprintf(c.out, text.UpTermSilent, st.Pid)
	case silent && changed:
		fmt.Fprintf(c.out, text.UpTermSilentEnding, st.Pid)
		err, act = svc.Reload(jobTerm), "restart"
	case silent:
		fmt.Fprintf(c.out, text.UpTermSilentEnding, st.Pid)
		err, act = svc.Restart(jobTerm), "restart"
	case !ti.OK && changed:
		// Loaded, with no process: nothing to end.
		err, act = svc.Reload(jobTerm), "restart"
	case !ti.OK:
		err, act = svc.Restart(jobTerm), "restart"
	case !changed && ti.Version == version():
		fmt.Fprintf(c.out, text.UpTermSame, ti.Running)
	case ti.Running > 0 && !replace:
		fmt.Fprintf(c.out, text.UpTermKept, orUnknown(ti.Version), ti.Running, ti.Running)
	default:
		if ti.Running > 0 {
			fmt.Fprintf(c.out, text.UpTermEnding, ti.Running)
		}
		if changed {
			err, act = svc.Reload(jobTerm), "restart"
		} else {
			err, act = svc.Restart(jobTerm), "restart"
		}
	}
	if err != nil {
		fmt.Fprintf(c.err, text.ServiceFailed, err)
		return 1
	}
	if act != "" && (!outside || replace) {
		ok := false
		deadline := time.Now().Add(c.sys.answerWait)
		for !ok && time.Now().Before(deadline) {
			ti = askTerm(sock)
			ok = ti.OK && ti.Version == version()
			if !ok {
				time.Sleep(100 * time.Millisecond)
			}
		}
		if ok {
			fmt.Fprint(c.out, map[string]string{"load": text.UpTermStarted, "restart": text.UpTermRestarted}[act])
		} else {
			fmt.Fprintf(c.out, text.UpTermNoAnswer, c.tilde(c.h.Path(state.LogsDir+"/term.log")))
		}
	}
	return 0
}

// askTermWaiting asks the terminal service how it is. When the manager
// says the job has a process and it does not answer, it asks again for a
// few seconds: it may be starting, or busy.
func (c *cli) askTermWaiting(st jobState) termInfo {
	sock := c.h.Path(state.TermSocket)
	ti := askTerm(sock)
	deadline := time.Now().Add(c.sys.termWait)
	for !ti.OK && st.Loaded && st.Pid > 0 && time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
		ti = askTerm(sock)
	}
	return ti
}

func orUnknown(v string) string {
	if v == "" {
		return "an earlier one"
	}
	return v
}

// upServe starts serve, or restarts it on the program as it is now, and
// waits until it answers: listening, or knowing why it cannot.
func (c *cli) upServe(svc services, changed bool, ts tsInfo) (statusJSON, int) {
	st, err := svc.State(jobServe)
	if err != nil {
		fmt.Fprintf(c.err, text.ServiceFailed, err)
		return statusJSON{}, 1
	}
	var before statusJSON
	outside := false
	if c.control().call(http.MethodGet, "/v1/status", nil, &before) == nil && !before.Managed {
		outside = true
		fmt.Fprintf(c.out, text.UpServeOutside, before.Pid)
	}
	switch {
	case !st.Loaded:
		err = svc.Load(jobServe)
	case changed:
		err = svc.Reload(jobServe)
	default:
		err = svc.Restart(jobServe)
	}
	if err != nil {
		fmt.Fprintf(c.err, text.ServiceFailed, err)
		return statusJSON{}, 1
	}
	// Until the new serve answers, and then a little longer, until it
	// has had a look at the address and the folders.
	deadline := time.Now().Add(c.sys.answerWait)
	var now statusJSON
	var settleBy time.Time
	for time.Now().Before(deadline) {
		var s statusJSON
		if c.control().call(http.MethodGet, "/v1/status", nil, &s) == nil && (outside || s.Managed && s.Version == version()) {
			now = s
			if settleBy.IsZero() {
				settleBy = time.Now().Add(settleWait)
			}
			settled := (s.Listen != "" || s.ListenError != "" || ts.State != tsRunning) && s.Probed
			if settled || time.Now().After(settleBy) {
				break
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	answered := !settleBy.IsZero()
	if !answered {
		fmt.Fprintf(c.err, text.UpServeNoAnswer, c.tilde(c.h.Path(state.LogsDir+"/serve.log")))
		return statusJSON{}, 1
	}
	if !outside {
		fmt.Fprint(c.out, map[bool]string{true: text.UpServeStarted, false: text.UpServeRestarted}[!st.Loaded])
	}
	return now, 0
}

// settleWait is how long up waits for a serve that answers to listen.
const settleWait = 5 * time.Second

func (c *cli) printBlocked(blocked []string, program string) {
	fmt.Fprintf(c.out, text.FDABlocked, c.tildeList(blocked), program)
}

// waitForDevice waits for a device to ask, and asks the user about it.
// Ctrl-C stops waiting; the service runs on.
func (c *cli) waitForDevice(ctx context.Context, con *console) int {
	declined := map[string]bool{}
	approved := -1
	for {
		var d devicesJSON
		if err := c.control().call(http.MethodGet, "/v1/devices", nil, &d); err != nil {
			fmt.Fprintf(c.err, text.ControlFailed, err)
			return 1
		}
		if approved >= 0 && len(d.Approved) > approved {
			// Approved elsewhere: another terminal ran `devices allow`.
			fmt.Fprint(c.out, text.WaitApprovedElsewhere)
			return 0
		}
		approved = len(d.Approved)
		for _, w := range d.Waiting {
			if declined[w.ID] {
				continue
			}
			fmt.Fprintf(c.out, text.WaitAsks, shown(w.Name), w.ID)
			yes, err := con.yesNo(ctx, fmt.Sprintf(text.AllowAsk, shown(w.Name)), true)
			if err != nil {
				fmt.Fprint(c.out, text.WaitStopped)
				return 130
			}
			if !yes {
				declined[w.ID] = true
				fmt.Fprintf(c.out, text.WaitDeclined, shown(w.Name))
				continue
			}
			return c.allow(w.ID)
		}
		select {
		case <-ctx.Done():
			fmt.Fprint(c.out, text.WaitStopped)
			return 130
		case <-time.After(c.sys.poll):
		}
	}
}

// allowAsk is `handline devices allow` without a name: the app tells people
// to run exactly that.
func (c *cli) allowAsk() int {
	var d devicesJSON
	err := c.control().call(http.MethodGet, "/v1/devices", nil, &d)
	if errors.Is(err, errNotRunning) {
		code, ok := c.direct(func() int {
			fmt.Fprint(c.err, text.AllowNeedsServe)
			return 1
		})
		if !ok {
			return c.notAnswering()
		}
		return code
	}
	if err != nil {
		fmt.Fprintf(c.err, text.ControlFailed, err)
		return 1
	}
	if d.Error != "" {
		fmt.Fprintf(c.err, text.DevicesUnreadable, d.Error)
		return 1
	}
	switch {
	case len(d.Waiting) > 1:
		fmt.Fprint(c.out, text.DevicesWaiting)
		for _, w := range d.Waiting {
			fmt.Fprintf(c.out, text.DevicesWaitingLine, shown(w.Name), w.ID, shortDate(w.Last))
		}
		fmt.Fprint(c.out, text.DevicesAllowHint)
		return 1
	case !c.sys.tty && len(d.Waiting) == 1:
		w := d.Waiting[0]
		fmt.Fprintf(c.err, text.AllowNoTTY, shown(w.Name), w.ID)
		return 1
	case !c.sys.tty:
		fmt.Fprint(c.err, text.AllowNoneWaiting)
		return 1
	}
	ctx, cancel := c.sys.interrupt()
	defer cancel()
	if len(d.Waiting) == 0 {
		fmt.Fprint(c.out, text.AllowWaiting)
	}
	return c.waitForDevice(ctx, c.console())
}

// --- down and uninstall -------------------------------------------------------

// installed is what is there of the services.
type installed struct {
	files  []string // definitions that exist
	loaded []string // jobs the manager runs
	shells int      // shells the service's term holds
	// termUnknown is a term whose job runs and does not answer: it may
	// hold shells.
	termUnknown bool
	// outside are handline processes not started by the manager, by pid.
	outsideServe, outsideTerm int
}

func (c *cli) inventory(svc services) (installed, error) {
	var in installed
	states := map[string]jobState{}
	for _, j := range jobs {
		if _, err := os.Stat(svc.File(j)); err == nil {
			in.files = append(in.files, svc.File(j))
		}
		st, err := svc.State(j)
		if err != nil {
			return in, err
		}
		states[j] = st
		if st.Loaded {
			in.loaded = append(in.loaded, j)
		}
	}
	termSt := states[jobTerm]
	switch ti := c.askTermWaiting(termSt); {
	case ti.OK && ti.Pid == termSt.Pid:
		in.shells = ti.Running
	case ti.OK:
		in.outsideTerm = ti.Pid
	case termSt.Loaded && termSt.Pid > 0:
		in.termUnknown = true
	}
	var s statusJSON
	if c.control().call(http.MethodGet, "/v1/status", nil, &s) == nil && !s.Managed {
		in.outsideServe = s.Pid
	}
	return in, nil
}

// confirm asks before something that ends shells or removes files: yes
// with --yes, a question on a terminal, else a refusal naming the flag.
func (c *cli) confirm(yes bool, prompt, refusal string) (bool, int) {
	if yes {
		return true, 0
	}
	if !c.sys.tty {
		fmt.Fprint(c.err, refusal)
		return false, 1
	}
	ctx, cancel := c.sys.interrupt()
	defer cancel()
	ok, err := c.console().yesNo(ctx, prompt, false)
	if err != nil || !ok {
		fmt.Fprint(c.out, text.NothingChanged)
		return false, 1
	}
	return true, 0
}

// stopAll unloads serve, then term.
func (c *cli) stopAll(svc services) error {
	for i := len(jobs) - 1; i >= 0; i-- {
		if err := svc.Unload(jobs[i]); err != nil {
			return err
		}
	}
	return nil
}

func (c *cli) down(args []string) int {
	f, ok := flags(args, "yes")
	if !ok {
		fmt.Fprintf(c.err, text.BadArgs, "down", "want: down [--yes]")
		return 2
	}
	svc, err := c.sys.services(c.sys.home)
	if err != nil {
		fmt.Fprintf(c.err, "handline: %v\n", err)
		return 1
	}
	in, err := c.inventory(svc)
	if err != nil {
		fmt.Fprintf(c.err, text.ServiceFailed, err)
		return 1
	}
	if len(in.loaded) == 0 {
		fmt.Fprint(c.out, text.DownNotRunning)
		if len(in.files) > 0 {
			// Not running now, but a plist launchd finds at the next login
			// starts it, and so would an enabled unit: unloading takes the
			// plist away and makes sure the unit is disabled.
			if err := c.stopAll(svc); err != nil {
				fmt.Fprintf(c.err, text.ServiceFailed, err)
				return 1
			}
			gone := text.DownPlistRemoved
			if svc.Kind() == "systemd" {
				gone = text.DownUnitDisabled
			}
			for _, p := range in.files {
				fmt.Fprintf(c.out, gone, c.tilde(p))
			}
		}
		c.printOutside(in)
		return 0
	}
	ask, refusal := "", ""
	switch {
	case in.shells > 0:
		ask, refusal = fmt.Sprintf(text.DownAsk, in.shells), fmt.Sprintf(text.DownRefused, in.shells)
	case in.termUnknown:
		ask, refusal = text.DownAskUnknown, text.DownRefusedUnknown
	}
	if ask != "" {
		if ok, code := c.confirm(f["yes"], ask, refusal); !ok {
			return code
		}
	}
	if err := c.stopAll(svc); err != nil {
		fmt.Fprintf(c.err, text.ServiceFailed, err)
		return 1
	}
	fmt.Fprint(c.out, text.DownDone)
	if in.shells > 0 {
		fmt.Fprintf(c.out, text.DownEnded, in.shells)
	}
	c.printOutside(in)
	fmt.Fprint(c.out, text.DownAgain)
	return 0
}

func (c *cli) printOutside(in installed) {
	if in.outsideServe != 0 {
		fmt.Fprintf(c.out, text.OutsideServe, in.outsideServe)
	}
	if in.outsideTerm != 0 {
		fmt.Fprintf(c.out, text.OutsideTerm, in.outsideTerm)
	}
}

func (c *cli) uninstall(args []string) int {
	f, ok := flags(args, "yes")
	if !ok {
		fmt.Fprintf(c.err, text.BadArgs, "uninstall", "want: uninstall [--yes]")
		return 2
	}
	svc, err := c.sys.services(c.sys.home)
	if err != nil {
		fmt.Fprintf(c.err, "handline: %v\n", err)
		return 1
	}
	in, err := c.inventory(svc)
	if err != nil {
		fmt.Fprintf(c.err, text.ServiceFailed, err)
		return 1
	}
	// Only a folder handline made, ~/.handline included: one that was there
	// before may hold anything.
	ours := c.h.Marked()
	if c.h.Dir == c.sys.home || c.h.Dir == "/" {
		ours = false
	}

	fmt.Fprint(c.out, text.UninstallIntro)
	for _, p := range in.files {
		fmt.Fprintf(c.out, "  %s\n", c.tilde(p))
	}
	if ours {
		fmt.Fprintf(c.out, text.UninstallState, c.tilde(c.h.Dir), sizeOf(c.h.Dir))
	}
	if in.shells > 0 {
		fmt.Fprintf(c.out, text.UninstallShells, in.shells)
	}
	if in.termUnknown {
		fmt.Fprint(c.out, text.UninstallShellsUnknown)
	}
	if !ours && !c.h.Missing() {
		fmt.Fprintf(c.out, text.UninstallNotOurs, c.h.Dir)
	}
	c.printProgramStays()
	if len(in.files) == 0 && len(in.loaded) == 0 && !ours {
		fmt.Fprint(c.out, text.UninstallNothing)
		return 0
	}
	if ok, code := c.confirm(f["yes"], text.UninstallAsk, text.UninstallRefused); !ok {
		return code
	}
	if err := c.stopAll(svc); err != nil {
		fmt.Fprintf(c.err, text.ServiceFailed, err)
		return 1
	}
	for _, j := range jobs {
		if err := svc.Remove(j); err != nil {
			fmt.Fprintf(c.err, text.ServiceFailed, err)
			return 1
		}
	}
	for _, p := range in.files {
		fmt.Fprintf(c.out, text.UninstallRemoved, c.tilde(p))
	}
	if !ours {
		return 0
	}
	// A serve or term started by hand still has its sockets there.
	in2, _ := c.inventory(svc)
	if in2.outsideServe != 0 || in2.outsideTerm != 0 {
		c.printOutside(in2)
		fmt.Fprintf(c.out, text.UninstallStateKept, c.tilde(c.h.Dir))
		return 1
	}
	if err := removeState(c.h.Dir); err != nil {
		fmt.Fprintf(c.err, text.UninstallStateFailed, c.h.Dir, err)
		return 1
	}
	fmt.Fprintf(c.out, text.UninstallRemoved, c.tilde(c.h.Dir))
	return 0
}

// printProgramStays says where the program is, or how Homebrew removes it
// when it came from there.
func (c *cli) printProgramStays() {
	pf, err := c.sys.paths()
	if err != nil {
		return
	}
	if f := brewFormula(pf.exe); f != "" {
		fmt.Fprintf(c.out, text.UninstallKeepsBrew, f)
		return
	}
	fmt.Fprintf(c.out, text.UninstallKeeps, c.tilde(pf.exe))
}

// removeState removes the state folder, after checking once more, on the
// folder as it is now, that it is a folder of this user's, not a link,
// and marked as handline's.
func removeState(dir string) error {
	return state.RemoveMarked(dir)
}

// sizeOf is what a folder holds, for people.
func sizeOf(dir string) string {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.0f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%d KB", (n+1023)/1024)
}
