package term

import (
	"bytes"
	"os"
	"syscall"
	"unsafe"
)

// The foreground process and a process's current folder, the way tmux
// finds them on macOS: tcgetpgrp on the pty, then proc_pidinfo. libproc's
// proc_pidinfo is a thin wrapper around the proc_info system call, which
// is called directly here, so no cgo is needed.

const (
	procInfoCallPIDInfo = 2 // PROC_INFO_CALL_PIDINFO

	procPIDTBSDInfo      = 3   // PROC_PIDTBSDINFO
	procPIDTBSDInfoSize  = 136 // sizeof(struct proc_bsdinfo)
	bsdInfoCommOff       = 48  // pbi_comm[16]
	bsdInfoNameOff       = 64  // pbi_name[32]
	procPIDShortBSDInfo  = 13  // PROC_PIDT_SHORTBSDINFO
	shortBSDInfoSize     = 64  // sizeof(struct proc_bsdshortinfo)
	shortBSDInfoCommOff  = 16  // pbsi_comm[16]
	procPIDVnodePathInfo = 9   // PROC_PIDVNODEPATHINFO
	// struct proc_vnodepathinfo is two struct vnode_info_path (cdir, rdir),
	// each a struct vnode_info (152 bytes) and a path of MAXPATHLEN.
	vnodePathInfoSize = 2 * (152 + 1024)
	cdirPathOff       = 152
)

func procInfo(pid, flavor int, buf []byte) bool {
	n, _, errno := syscall.Syscall6(syscall.SYS_PROC_INFO, procInfoCallPIDInfo, uintptr(pid), uintptr(flavor), 0,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	return errno == 0 && int(n) == len(buf)
}

func cString(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return string(b)
}

// processName is the short name of pid, or "".
func processName(pid int) string {
	if pid <= 0 {
		return ""
	}
	buf := make([]byte, procPIDTBSDInfoSize)
	if procInfo(pid, procPIDTBSDInfo, buf) {
		if name := cString(buf[bsdInfoNameOff : bsdInfoNameOff+32]); name != "" {
			return name
		}
		return cString(buf[bsdInfoCommOff : bsdInfoCommOff+16])
	}
	// Another user's process (sudo, say) answers only the short form.
	buf = buf[:shortBSDInfoSize]
	if procInfo(pid, procPIDShortBSDInfo, buf) {
		return cString(buf[shortBSDInfoCommOff : shortBSDInfoCommOff+16])
	}
	return ""
}

// processCwd is the current folder of pid, or "".
func processCwd(pid int) string {
	if pid <= 0 {
		return ""
	}
	buf := make([]byte, vnodePathInfoSize)
	if !procInfo(pid, procPIDVnodePathInfo, buf) {
		return ""
	}
	return cString(buf[cdirPathOff : cdirPathOff+1024])
}

// foregroundGroup is the terminal's foreground process group, or 0.
func foregroundGroup(f *os.File) int {
	sc, err := f.SyscallConn()
	if err != nil {
		return 0
	}
	var pgrp int32
	var errno syscall.Errno
	if sc.Control(func(fd uintptr) {
		_, _, errno = syscall.Syscall(syscall.SYS_IOCTL, fd, uintptr(syscall.TIOCGPGRP), uintptr(unsafe.Pointer(&pgrp)))
	}) != nil || errno != 0 {
		return 0
	}
	return int(pgrp)
}
