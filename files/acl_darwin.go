package files

/*
#include <errno.h>
#include <stdlib.h>
#include <sys/acl.h>
#include <unistd.h>

// copy_acl gives the file `to` exactly the ACL of `from`, or none if
// `from` has none. fcopyfile(COPYFILE_ACL) would keep the entries `to`
// inherited from its folder, which the old file may not have had. It
// returns 0 or an errno.
static int copy_acl(int from, int to) {
	acl_t acl = acl_get_fd_np(from, ACL_TYPE_EXTENDED);
	if (acl == NULL) {
		if (errno != ENOENT) {
			return errno;
		}
		acl_t cur = acl_get_fd_np(to, ACL_TYPE_EXTENDED);
		if (cur == NULL) {
			return errno == ENOENT ? 0 : errno;
		}
		acl_free(cur);
		// An empty ACL is how one is removed.
		if ((acl = acl_init(0)) == NULL) {
			return errno;
		}
	}
	int err = acl_set_fd_np(to, acl, ACL_TYPE_EXTENDED) == 0 ? 0 : errno;
	acl_free(acl);
	return err;
}

// unlink_lifting_acl removes name from the folder dfd when the ACL of the
// file, open as fd, denies deleting it: the ACL is lifted for the moment
// and put back afterwards, which matters only to other hard links.
static int unlink_lifting_acl(int dfd, const char *name, int fd) {
	acl_t acl = acl_get_fd_np(fd, ACL_TYPE_EXTENDED);
	if (acl == NULL) {
		return errno;
	}
	int err = 0;
	acl_t none = acl_init(0);
	if (none == NULL || acl_set_fd_np(fd, none, ACL_TYPE_EXTENDED) != 0) {
		err = errno;
	} else if (unlinkat(dfd, name, 0) != 0) {
		err = errno;
	}
	if (none != NULL) {
		acl_set_fd_np(fd, acl, ACL_TYPE_EXTENDED);
		acl_free(none);
	}
	acl_free(acl);
	return err;
}
*/
import "C"

import (
	"errors"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// copyACL gives the new file the old one's ACL, and only that: entries the
// new file inherited from its folder go. A volume without ACLs has nothing
// to copy. An ACL this user may not read cannot be kept, so the save is
// refused rather than made without it.
func copyACL(from, to *os.File) error {
	errno := C.copy_acl(C.int(from.Fd()), C.int(to.Fd()))
	err := syscall.Errno(errno)
	switch {
	case errno == 0, errors.Is(err, unix.ENOTSUP), errors.Is(err, unix.EOPNOTSUPP):
		return nil
	}
	return saveError(err)
}

// unlinkAt removes name from the folder dfd; fd is the file there. An ACL
// that denies deleting it, copied from the old file or on the old file
// itself, is lifted for the moment: no temporary name may stay behind.
func unlinkAt(dfd int, name string, fd int) {
	err := unix.Unlinkat(dfd, name, 0)
	if !errors.Is(err, unix.EACCES) && !errors.Is(err, unix.EPERM) {
		return
	}
	cname := C.CString(name)
	defer C.free(unsafe.Pointer(cname))
	C.unlink_lifting_acl(C.int(dfd), cname, C.int(fd))
}
