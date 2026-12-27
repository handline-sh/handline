package term

import (
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// The foreground process and a process's current folder, from /proc.

// processName is the short name of pid, or "".
func processName(pid int) string {
	if pid <= 0 {
		return ""
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/comm")
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(string(b), "\n")
}

// processCwd is the current folder of pid, or "".
func processCwd(pid int) string {
	if pid <= 0 {
		return ""
	}
	p, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/cwd")
	if err != nil {
		return ""
	}
	return p
}

// foregroundGroup is the terminal's foreground process group, or 0.
func foregroundGroup(f *os.File) int {
	sc, err := f.SyscallConn()
	if err != nil {
		return 0
	}
	pgrp := 0
	if sc.Control(func(fd uintptr) {
		pgrp, err = unix.IoctlGetInt(int(fd), unix.TIOCGPGRP)
	}) != nil || err != nil {
		return 0
	}
	return pgrp
}
