package files

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// aclName is where Linux keeps a file's POSIX ACL: an extended attribute,
// so copyXattrs has copied it already.
const aclName = "system.posix_acl_access"

// copyACL gives the new file the old one's ACL, and only that: an ACL the
// new file inherited from its folder's default ACL goes when the old file
// had none.
func copyACL(from, to *os.File) error {
	_, err := unix.Fgetxattr(int(from.Fd()), aclName, nil)
	switch {
	case err == nil:
		return nil
	case !errors.Is(err, unix.ENODATA) && !noACLs(err):
		return saveError(err)
	}
	if err := unix.Fremovexattr(int(to.Fd()), aclName); err != nil && !errors.Is(err, unix.ENODATA) && !noACLs(err) {
		return saveError(err)
	}
	return nil
}

func noACLs(err error) bool {
	return errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP)
}

// unlinkAt removes name from the folder dfd. Linux has no ACL entry that
// denies deleting a file.
func unlinkAt(dfd int, name string, _ int) {
	_ = unix.Unlinkat(dfd, name, 0)
}
