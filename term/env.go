package term

import (
	"context"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// loginShell finds the user's shell: $SHELL, else what the directory
// service has for the user, else the system's default.
func loginShell(env []string) string {
	if sh := lookupEnv(env, "SHELL"); usableShell(sh) {
		return sh
	}
	if u, err := user.Current(); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if sh := directoryShell(ctx, u.Username); usableShell(sh) {
			return sh
		}
	}
	return defaultShell
}

func usableShell(p string) bool {
	if p == "" || !filepath.IsAbs(p) {
		return false
	}
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0
}

func lookupEnv(env []string, name string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if k, v, ok := strings.Cut(env[i], "="); ok && k == name {
			return v
		}
	}
	return ""
}

// keptNames is everything a shell gets from the service's own environment:
// about what macOS gives the shell in a new Terminal window. The service's
// environment is whatever host/start.sh was run in: code-server's terminal,
// an editor, a coding agent, a script with secrets. A list of what to drop
// would always miss something, and a shell that believes it runs inside one
// of those misbehaves. The login shell sets up PATH and the rest itself.
var keptNames = map[string]bool{
	"HOME": true, "USER": true, "LOGNAME": true, "TMPDIR": true,
	"LANG": true, "SSH_AUTH_SOCK": true, "__CF_USER_TEXT_ENCODING": true,
	// HANDLINE_HOME lets `handline open-url` find the same state folder
	// as the service that started the shell.
	"HANDLINE_HOME": true,
}

const systemPath = "/usr/bin:/bin:/usr/sbin:/sbin"

// shellEnv builds the environment of a new shell from the service's own.
func shellEnv(base []string, shell, home string, browserHelper ...string) []string {
	helper := ""
	if len(browserHelper) > 0 {
		helper = browserHelper[0]
	}
	out := make([]string, 0, len(base)+9)
	seen := map[string]int{}
	add := func(kv string) {
		k, _, _ := strings.Cut(kv, "=")
		if i, ok := seen[k]; ok {
			out[i] = kv
			return
		}
		seen[k] = len(out)
		out = append(out, kv)
	}
	for _, kv := range base {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || v == "" || !(keptNames[k] || strings.HasPrefix(k, "LC_") && !strings.HasPrefix(k, "LC_TERMINAL")) {
			continue
		}
		add(kv)
	}
	add("TERM=xterm-256color")
	add("COLORTERM=truecolor")
	add("TERM_PROGRAM=Handline")
	add("SHELL=" + shell)
	if _, ok := seen["HOME"]; !ok && home != "" {
		add("HOME=" + home)
	}
	if u, err := user.Current(); err == nil {
		if _, ok := seen["USER"]; !ok {
			add("USER=" + u.Username)
		}
		if _, ok := seen["LOGNAME"]; !ok {
			add("LOGNAME=" + u.Username)
		}
	}
	add("PATH=" + systemPath)
	if _, ok := seen["LANG"]; !ok {
		add("LANG=en_US.UTF-8")
	}
	// BROWSER takes one word only: a path with whitespace or a colon
	// (which some tools read as a list) is left out instead.
	if helper != "" && !strings.ContainsAny(helper, " \t\r\n:") {
		add("BROWSER=" + helper)
	}
	return out
}

// markFDsCloseOnExec makes sure no descriptor the service inherited (from
// start.sh, say) reaches a shell. Descriptors Go opens are close-on-exec
// already.
func markFDsCloseOnExec() {
	var lim syscall.Rlimit
	n := 1024
	if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim) == nil && lim.Cur < 1<<16 {
		n = int(lim.Cur)
	}
	if entries, err := os.ReadDir("/dev/fd"); err == nil {
		for _, e := range entries {
			if fd, err := strconv.Atoi(e.Name()); err == nil && fd > 2 {
				syscall.CloseOnExec(fd)
			}
		}
		return
	}
	for fd := 3; fd < n; fd++ {
		syscall.CloseOnExec(fd)
	}
}
