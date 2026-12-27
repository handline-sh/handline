package main

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/handline-sh/handline/internal/gate"

	"tailscale.com/client/local"
	"tailscale.com/ipn/ipnstate"
)

// Tailscale as `handline up` finds it.
const (
	tsMissing    = "missing"     // not installed
	tsDown       = "down"        // installed, not running or turned off
	tsNeedsLogin = "needs_login" // signed out
	tsNeedsAdmin = "needs_admin" // waits for the tailnet admin's approval
	tsStarting   = "starting"
	tsRunning    = "running"
)

// tsInfo is this computer on Tailscale.
type tsInfo struct {
	State  string
	Name   string // as the app lists it
	IP     netip.Addr
	Tagged bool
	Tags   []string
}

// probeTailscale asks the local Tailscale how it is.
func probeTailscale(ctx context.Context) tsInfo {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var lc local.Client
	st, err := lc.StatusWithoutPeers(ctx)
	if err != nil {
		if tailscaleInstalled() {
			return tsInfo{State: tsDown}
		}
		return tsInfo{State: tsMissing}
	}
	return tsInfoFrom(st)
}

// tsInfoFrom reads Tailscale's answer.
func tsInfoFrom(st *ipnstate.Status) tsInfo {
	info := tsInfo{}
	switch st.BackendState {
	case "Running":
		info.State = tsRunning
	case "NeedsLogin":
		info.State = tsNeedsLogin
	case "NeedsMachineAuth":
		info.State = tsNeedsAdmin
	case "Starting":
		info.State = tsStarting
	default: // Stopped, NoState, InUseOtherUser
		info.State = tsDown
	}
	if s := st.Self; s != nil {
		// As serve gives it to status and the app: not the DNS label,
		// which is often another name altogether.
		info.Name = gate.SelfName(s.HostName, s.DNSName)
		for _, ip := range s.TailscaleIPs {
			if ip.Is4() {
				info.IP = ip
				break
			}
		}
		if s.Tags != nil && s.Tags.Len() > 0 {
			info.Tagged = true
			info.Tags = s.Tags.AsSlice()
		}
	}
	return info
}

// tailscaleInstalled tells "not installed" from "not running".
func tailscaleInstalled() bool {
	for _, p := range []string{"tailscale", "tailscaled"} {
		if _, err := exec.LookPath(p); err == nil {
			return true
		}
	}
	for _, p := range []string{"/Applications/Tailscale.app", "/usr/sbin/tailscaled", "/usr/local/bin/tailscale", "/opt/homebrew/bin/tailscale"} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

// protectedDirs are folders under a home folder that macOS guards with its
// privacy settings (TCC) and that people keep their work in: Desktop,
// Documents and Downloads each, and iCloud Drive. Mail, Messages and
// Safari's data are guarded too, but nobody opens those here, and naming
// them would tell everyone with the default folder (home) to give Full
// Disk Access for nothing.
var protectedDirs = []string{
	"Desktop", "Documents", "Downloads",
	"Library/Mobile Documents",
}

// foldersToLook are the folders to look at for those the app may use: each
// of them and the guarded ones inside them. Only macOS: elsewhere a folder
// that cannot be read is an ordinary permission. Looking at one may make
// macOS ask the user, once per folder, and wait for the answer, so serve
// looks at each on its own (deniedByMacOS) and can say which one macOS is
// asking about.
func foldersToLook(folders []string, home string) []string {
	if runtime.GOOS != "darwin" {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, f := range folders {
		add(f)
		for _, d := range protectedDirs {
			if home == "" {
				break
			}
			p := filepath.Join(home, d)
			if within(p, f) {
				add(p)
			}
		}
	}
	return out
}

// deniedByMacOS is a folder that exists and that opening or listing fails
// with EPERM: the privacy settings, not the file's mode (EACCES).
func deniedByMacOS(p string) bool {
	f, err := os.Open(p)
	if err == nil {
		_, err = f.Readdirnames(1)
		f.Close()
	}
	return err != nil && errors.Is(err, syscall.EPERM)
}
