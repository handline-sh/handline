package files

import (
	"errors"
	"syscall"

	"golang.org/x/sys/unix"
)

func ctimeOf(st *syscall.Stat_t) int64 { return st.Ctim.Nano() }

// swapNames swaps two names in the folder dfd in one step. A file system
// that cannot answers EINVAL; a kernel without renameat2 is made to look
// the same.
func swapNames(dfd int, a, b string) error {
	return noSys(unix.Renameat2(dfd, a, dfd, b, unix.RENAME_EXCHANGE))
}

// renameExcl renames a to b in the folder dfd unless b exists (EEXIST).
func renameExcl(dfd int, a, b string) error {
	return noSys(unix.Renameat2(dfd, a, dfd, b, unix.RENAME_NOREPLACE))
}

func noSys(err error) error {
	if errors.Is(err, unix.ENOSYS) {
		return unix.EINVAL
	}
	return err
}
