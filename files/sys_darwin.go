package files

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func ctimeOf(st *syscall.Stat_t) int64 { return st.Ctimespec.Nano() }

// swapNames swaps two names in the folder dfd in one step. A file system
// that cannot answers ENOTSUP or EINVAL.
func swapNames(dfd int, a, b string) error {
	return unix.RenameatxNp(dfd, a, dfd, b, unix.RENAME_SWAP)
}

// renameExcl renames a to b in the folder dfd unless b exists (EEXIST).
func renameExcl(dfd int, a, b string) error {
	return unix.RenameatxNp(dfd, a, dfd, b, unix.RENAME_EXCL)
}
