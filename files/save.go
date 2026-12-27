package files

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// maxSaves bounds the saves in progress, counting bodies still on
	// their way: each holds up to 20 MB in memory.
	maxSaves = 4
	// bodyIdle is how long the body of a PUT may stall, and bodyTimeout
	// how long it may take in all: 20 MB over a slow mobile link takes a
	// while, a stalled upload must not hold a slot for ever.
	bodyIdle    = 20 * time.Second
	bodyTimeout = 5 * time.Minute

	tempPrefix = ".ide-save-"
	// maxLinks bounds the symbolic links followed in one path.
	maxLinks = 40
	// maxXattr is the largest extended attribute copied to the new file.
	maxXattr = 32 << 20
	// saveTries bounds how often a save starts over when the path changed
	// under it.
	saveTries = 4
)

var (
	errSaveBusy       = &apiError{http.StatusServiceUnavailable, "busy", "Too many saves at once. Try again."}
	errNoLength       = &apiError{http.StatusLengthRequired, "bad_request", "A save needs a Content-Length."}
	errBodyTooLarge   = &apiError{http.StatusRequestEntityTooLarge, "too_large", "The file is over 20 MB."}
	errNoCondition    = &apiError{http.StatusPreconditionRequired, "bad_request", `Send exactly one of If-Match: "<version>" and If-None-Match: *.`}
	errWriteForbidden = &apiError{http.StatusForbidden, "forbidden", "The computer refused to write this."}
	errSaveStuck      = &apiError{http.StatusForbidden, "forbidden",
		"The computer did not finish saving this in time, and nothing was changed. " + whyStuck(runtime.GOOS)}
	errUnknown = &apiError{http.StatusGatewayTimeout, "unknown",
		"The disk did not answer at the last step of the save. The file may hold either the old or the new content: read it to find out."}
	errDiskFull = &apiError{http.StatusInsufficientStorage, "disk_full", "The disk on the computer is full. Nothing was changed."}

	// errMoved means the path changed between following it and using it:
	// the save starts over.
	errMoved = errors.New("path changed during the save")
	// errDangling is a last symbolic link that points at nothing.
	errDangling = errors.New("link to nothing")
)

type saveRequest struct {
	path    string // cleaned, relative to the root
	create  bool   // If-None-Match: *
	expect  string // the version If-Match names
	body    []byte
	version string // of body
}

type saveResult struct {
	status int
	stat   statResult
}

func (s *server) serveFile(w http.ResponseWriter, r *http.Request) error {
	q, err := query(r)
	if err != nil {
		return err
	}
	root, err := s.rootParam(q)
	if err != nil {
		return err
	}
	p, err := pathParam(q)
	if err != nil {
		return err
	}
	req := &saveRequest{path: p}
	if req.create, req.expect, err = saveCondition(r.Header); err != nil {
		return err
	}
	n, err := bodyLength(r)
	if err != nil {
		return err
	}
	select {
	case s.saveSlots <- struct{}{}:
	default:
		return errSaveBusy
	}
	defer func() { <-s.saveSlots }()
	// The whole body comes first, outside the root's gate: a slow upload
	// holds no file system slot, and nothing is touched for a request
	// that breaks off.
	if req.body, err = s.readBody(w, r, n); err != nil {
		return err
	}
	sum := sha256.Sum256(req.body)
	req.version = hex.EncodeToString(sum[:])

	res, err := fsRunOp(s, r.Context(), root.Path, func(op *fsOp) (saveResult, error) {
		return s.save(op, root.Path, req)
	}, nil)
	if err == errStuck {
		return errSaveStuck
	}
	if err != nil {
		return err
	}
	if res.status == http.StatusCreated {
		s.search.markStale(root.Path)
	}
	res.stat.Path = q.Get("path")
	writeJSON(w, res.status, res.stat)
	return nil
}

// saveCondition reads what the save expects to replace: exactly one of
// If-Match with one strong version, or If-None-Match: *.
func saveCondition(h http.Header) (create bool, expect string, err error) {
	im, hasIM := h["If-Match"]
	inm, hasINM := h["If-None-Match"]
	switch {
	case hasIM == hasINM:
		return false, "", errNoCondition
	case hasINM:
		if len(inm) != 1 || inm[0] != "*" {
			return false, "", errBadRequest("If-None-Match must be *.")
		}
		return true, "", nil
	}
	if len(im) == 1 {
		v := im[0]
		if len(v) == 66 && v[0] == '"' && v[65] == '"' && isHex(v[1:65]) {
			return false, strings.ToLower(v[1:65]), nil
		}
	}
	return false, "", errBadRequest(`If-Match must be one version in quotes: "<64 hex digits>".`)
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
			return false
		}
	}
	return true
}

// bodyLength insists on a Content-Length, so a body over the limit is
// refused before any of it is read.
func bodyLength(r *http.Request) (int, error) {
	if len(r.TransferEncoding) > 0 || r.Header.Get("Content-Length") == "" || r.ContentLength < 0 {
		return 0, errNoLength
	}
	if r.ContentLength > maxRaw {
		return 0, errBodyTooLarge
	}
	return int(r.ContentLength), nil
}

// readBody reads exactly n bytes. The read deadline moves on while bytes
// arrive, up to bodyTimeout in all, and the answer gets its own time
// afterwards: the server's timeouts are counted from the request's start
// and are too short for a big body on a slow link.
func (s *server) readBody(w http.ResponseWriter, r *http.Request, n int) ([]byte, error) {
	rc := http.NewResponseController(w)
	body := make([]byte, n)
	last := time.Now().Add(s.bodyTimeout)
	for got := 0; got < n; {
		_ = rc.SetReadDeadline(earliest(time.Now().Add(s.bodyIdle), last))
		k, err := r.Body.Read(body[got:min(n, got+64<<10)])
		got += k
		if err != nil && got < n {
			var ne net.Error
			switch {
			case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
				return nil, errBadRequest("The body is shorter than its Content-Length.")
			case errors.As(err, &ne) && ne.Timeout():
				return nil, errBadRequest("The body did not arrive in time.")
			case r.Context().Err() != nil:
				return nil, r.Context().Err()
			default:
				return nil, errBadRequest("The body is shorter than its Content-Length.")
			}
		}
	}
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Now().Add(s.opTimeout + time.Minute))
	return body, nil
}

func earliest(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// save writes req.body to req.path under the root. It runs inside
// fsRunOp; everything it touches is reached through the root.
func (s *server) save(op *fsOp, rootPath string, req *saveRequest) (saveResult, error) {
	rt, err := openRoot(rootPath)
	if err != nil {
		return saveResult{}, err
	}
	defer rt.Close()
	for range saveTries {
		res, err := s.saveOnce(op, rt, req)
		if err != errMoved {
			return res, err
		}
	}
	// Something keeps changing the path while it is saved to.
	return saveResult{}, &changedError{}
}

// saveOnce finds the folder and the name the file really has there,
// following links, and from then on works on that folder's descriptor
// with single names that are never followed: the folder is inside the
// root, so the save stays inside even if the tree changes meanwhile.
func (s *server) saveOnce(op *fsOp, rt *os.Root, req *saveRequest) (saveResult, error) {
	dir, name, err := resolve(rt, req.path)
	switch {
	case err == errDangling && req.create:
		// A link is there, even if it points at nothing.
		return saveResult{}, &changedError{}
	case err == errDangling:
		return saveResult{}, errNotFound
	case err != nil:
		return saveResult{}, err
	}
	d, err := rt.OpenFile(dir, openFlags|syscall.O_DIRECTORY, 0)
	if err != nil {
		return saveResult{}, fsError(err)
	}
	defer d.Close()
	dfd := int(d.Fd())
	var dst unix.Stat_t
	if err := unix.Fstat(dfd, &dst); err != nil {
		return saveResult{}, saveError(err)
	}
	if dst.Mode&unix.S_IFMT != unix.S_IFDIR {
		return saveResult{}, errMoved
	}
	// One save at a time for one name in one folder, however the path
	// reached it.
	at := lockKey{dev: uint64(dst.Dev), ino: dst.Ino, name: name}
	unlock, ok := s.fileLocks.lock(at, op.gone)
	if !ok {
		return saveResult{}, errCancelled
	}
	defer unlock()

	var st unix.Stat_t
	err = unix.Fstatat(dfd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	switch {
	case errors.Is(err, unix.ENOENT) && req.create:
		return s.create(op, rt, dfd, at, req)
	case errors.Is(err, unix.ENOENT):
		return saveResult{}, errNotFound
	case err != nil:
		return saveResult{}, saveError(err)
	case st.Mode&unix.S_IFMT == unix.S_IFLNK:
		return saveResult{}, errMoved // a link appeared since the path was followed
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		return saveResult{}, errNotFile
	}
	return s.replace(op, rt, dfd, at, req)
}

// resolve follows the links in p the way os.Root does, relative ones while
// they stay inside the root and never absolute ones, and returns the folder
// (relative to the root) and the name the file has, or would have, there.
// Each step is looked at through rt, so a tree changed meanwhile can make
// the answer wrong but never lead outside; the caller checks the name
// again on the folder it opens.
func resolve(rt *os.Root, p string) (dir, name string, err error) {
	pending := strings.Split(p, "/")
	var cur []string
	links := 0
	// lastLink: the last part of the path was a link, so a missing target
	// is a dangling link rather than a free name.
	lastLink := false
	missing := func(err error) error {
		if lastLink && (errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)) {
			return errDangling
		}
		return fsError(err)
	}
	for len(pending) > 0 {
		part := pending[0]
		pending = pending[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			if len(cur) == 0 {
				return "", "", errNotFound // leaves the root
			}
			cur = cur[:len(cur)-1]
			continue
		}
		full := strings.Join(append(cur[:len(cur):len(cur)], part), "/")
		fi, err := rt.Lstat(full)
		if err != nil {
			if len(pending) == 0 && errors.Is(err, fs.ErrNotExist) {
				if lastLink {
					return "", "", errDangling
				}
				return joinDir(cur), part, nil
			}
			return "", "", missing(err)
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			if links++; links > maxLinks {
				return "", "", errNotFound
			}
			target, err := rt.Readlink(full)
			if errors.Is(err, syscall.EINVAL) {
				return "", "", errMoved // no longer a link
			}
			if err != nil {
				return "", "", missing(err)
			}
			if strings.HasPrefix(target, "/") {
				return "", "", errNotFound // counts as leaving the root
			}
			if len(pending) == 0 {
				lastLink = true
			}
			pending = append(strings.Split(target, "/"), pending...)
			continue
		}
		if len(pending) == 0 {
			if fi.IsDir() {
				return "", "", errNotFile
			}
			return joinDir(cur), part, nil
		}
		if !fi.IsDir() {
			return "", "", missing(syscall.ENOTDIR)
		}
		cur = append(cur, part)
	}
	// The path, or the last link, ends in a folder ("", "." or "..").
	return "", "", errNotFile
}

func joinDir(parts []string) string {
	if len(parts) == 0 {
		return "."
	}
	return strings.Join(parts, "/")
}

// replace saves over the regular file at.name in the folder dfd.
func (s *server) replace(op *fsOp, rt *os.Root, dfd int, at lockKey, req *saveRequest) (saveResult, error) {
	name := at.name
	// Opening for writing, without truncating, is how the system says
	// whether this user may write the file: mode, ACLs and immutable
	// flags all count, although the save itself only needs the folder.
	old, err := s.openAt(dfd, name, unix.O_RDWR)
	if err != nil {
		return saveResult{}, err
	}
	defer old.f.Close()
	if old.version == req.version {
		return unchanged(old.info, old.kind, req), nil
	}
	if req.create || old.version != req.expect {
		return saveResult{}, &changedError{old.version}
	}

	tmp, err := newTemp(dfd, 0o600)
	if err != nil {
		return saveResult{}, err
	}
	defer tmp.discard()
	if _, err := tmp.f.Write(req.body); err != nil {
		return saveResult{}, saveError(err)
	}
	if err := copyOwnerMode(tmp.f, old.info); err != nil {
		return saveResult{}, err
	}
	if err := copyXattrs(old.f, tmp.f); err != nil {
		return saveResult{}, err
	}
	// Last: an ACL may deny this user writing attributes.
	if err := copyACL(old.f, tmp.f); err != nil {
		return saveResult{}, err
	}
	if err := tmp.f.Sync(); err != nil {
		return saveResult{}, saveError(err)
	}
	if err := s.hook("written"); err != nil {
		return saveResult{}, err
	}

	// Check again, as late as possible: the content first, without the
	// cache, then that the name still is that same, unchanged file.
	cur, info, err := s.hashNow(old.f)
	if err != nil {
		return saveResult{}, err
	}
	if cur != req.version && cur != req.expect {
		return saveResult{}, &changedError{cur}
	}
	key, _ := s.keyOf(info)
	if oldKey, _ := s.keyOf(old.info); cur == req.expect && key != oldKey {
		// Same content, but the file changed, by a chmod say, after the
		// temporary file took its owner and mode: the swap would undo
		// that. Start over from the file as it is now.
		return saveResult{}, errMoved
	}
	// The path, followed again, must still lead here. Before the identity
	// check, which stays right before the swap: the longer that gap, the
	// likelier a link put at the name is swapped in and must be undone.
	if err := samePlace(rt, req.path, at); err != nil {
		return saveResult{}, err
	}
	if err := s.hook("checked"); err != nil {
		return saveResult{}, err
	}
	var st unix.Stat_t
	err = unix.Fstatat(dfd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	switch now := s.keyOfStat(&st); {
	case err != nil || !now.sameContent(key):
		return saveResult{}, &changedError{s.presentVersion(dfd, name)}
	case now != key:
		return saveResult{}, errMoved // a chmod, say: as above
	}
	// Only now: a 200 means the path holds the body.
	if cur == req.version {
		return unchanged(info, detectKind(head(req.body), len(req.body) <= headSize), req), nil
	}
	if !op.commit() {
		return saveResult{}, errCancelled
	}
	if err := s.hook("commit"); err != nil {
		return saveResult{}, err
	}
	tmp.old = old.f
	if err := s.place(dfd, tmp, name, base{f: old.f, key: key, version: cur}, req.version); err != nil {
		var ce *changedError
		if errors.As(err, &ce) {
			ce.version = s.presentVersion(dfd, name)
		}
		return saveResult{}, err
	}
	// Makes the rename itself last; a failure here changes nothing the
	// app can act on.
	_ = unix.Fsync(dfd)
	return tmp.result(req, http.StatusOK), nil
}

// base is the file a save replaces, as it was checked last.
type base struct {
	f       *os.File
	key     fileKey
	version string
}

// place puts the temporary file at name, which was the file old a moment
// ago. Where the file system can, the two names are swapped in one step
// and what came out is looked at: anything but old as it was checked, such
// as a link put there or a write into it at the last moment, is swapped
// back, never replaced. Elsewhere a plain rename does it, after the same
// look, with a short gap in between that the swap closes. body is the
// version of the new content.
func (s *server) place(dfd int, tmp *tempFile, name string, old base, body string) error {
	err := s.swap(dfd, tmp.name, name)
	switch {
	case errors.Is(err, unix.ENOTSUP), errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.EINVAL):
		if err := s.stillBase(dfd, name, old); err != nil {
			return err
		}
		if err := unix.Renameat(dfd, tmp.name, dfd, name); err != nil {
			return saveError(err)
		}
		tmp.placed = true
		return nil
	case errors.Is(err, unix.ENOENT):
		return &changedError{}
	case err != nil:
		return saveError(err)
	}
	// tmp.name now holds what was at name.
	tmp.swapped = true
	err = s.hook("swapped")
	if err == nil {
		err = s.stillBase(dfd, tmp.name, old)
	}
	if err == nil {
		tmp.holdsOld = old.key
		return nil
	}
	// Also when what came out cannot be read: whether it changed is not
	// known then, and it must not go.
	if serr := s.swap(dfd, tmp.name, name); serr != nil {
		// The new content is at name and what came out is kept at the
		// temporary name: nothing is lost, but nobody expected this.
		tmp.placed = true
		s.logger.Printf("a save lost a race and could not be undone: %v", serr)
		return errUnknown
	}
	// Whoever changed the file may have done so again while the new one
	// was in its place, and written into that.
	if now, _, herr := s.hashNow(tmp.f); herr != nil || now != body {
		tmp.placed = true
		s.logger.Printf("a save lost a race; what was written into it meanwhile is kept as %s*", tempPrefix)
	}
	return err
}

// stillBase says whether name in the folder dfd is the file old with the
// content it was checked to have. The size and times are a first look, and
// save reading a file that has plainly changed; the content decides, since
// a write within one step of the clock leaves the times as they were. A
// file that only changed its owner or mode is errMoved: the save starts
// over and takes those.
func (s *server) stillBase(dfd int, name string, old base) error {
	var st unix.Stat_t
	// Not its ctime: a swap itself may have changed that.
	if unix.Fstatat(dfd, name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil || !s.keyOfStat(&st).sameContent(old.key) {
		return &changedError{}
	}
	version, info, err := s.hashNow(old.f)
	if err != nil {
		return err
	}
	if version != old.version {
		return &changedError{}
	}
	if now, _ := s.keyOf(info); !now.sameAccess(old.key) {
		return errMoved
	}
	return nil
}

// create makes at.name in the folder dfd, which held nothing by that name
// a moment ago. The last step is exclusive, so a file that appears
// meanwhile is never overwritten.
func (s *server) create(op *fsOp, rt *os.Root, dfd int, at lockKey, req *saveRequest) (saveResult, error) {
	name := at.name
	// 0644 here becomes 0644 less the umask.
	tmp, err := newTemp(dfd, 0o644)
	if err != nil {
		return saveResult{}, err
	}
	defer tmp.discard()
	if _, err := tmp.f.Write(req.body); err != nil {
		return saveResult{}, saveError(err)
	}
	if err := tmp.f.Sync(); err != nil {
		return saveResult{}, saveError(err)
	}
	if err := s.hook("written"); err != nil {
		return saveResult{}, err
	}
	if err := samePlace(rt, req.path, at); err != nil {
		return saveResult{}, err
	}
	if !op.commit() {
		return saveResult{}, errCancelled
	}
	if err := s.hook("commit"); err != nil {
		return saveResult{}, err
	}
	err = renameExcl(dfd, tmp.name, name)
	switch {
	case err == nil:
		tmp.placed = true
	case errors.Is(err, unix.ENOTSUP), errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.EINVAL):
		// Not every file system has an exclusive rename. A hard link
		// fails the same way when the name is taken; the temporary name
		// goes away afterwards.
		err = unix.Linkat(dfd, tmp.name, dfd, name, 0)
		if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) {
			// exFAT has neither: take the name with an empty file, which
			// is exclusive everywhere, and rename over that.
			err = tmp.renameOverEmpty(name)
		}
	}
	if errors.Is(err, unix.EEXIST) {
		if o, err := s.openAt(dfd, name, unix.O_RDONLY); err == nil {
			defer o.f.Close()
			if o.version == req.version {
				return unchanged(o.info, o.kind, req), nil
			}
			return saveResult{}, &changedError{o.version}
		}
		return saveResult{}, &changedError{}
	}
	if err != nil {
		return saveResult{}, saveError(err)
	}
	_ = unix.Fsync(dfd)
	return tmp.result(req, http.StatusCreated), nil
}

// samePlace follows p through the root again and says whether it still
// leads to the folder and name at: a folder moved out of the root, or a
// link in the path pointed elsewhere, makes the save start over, so that
// it goes where the path leads now or gets that place's answer. A change
// in the moment between this check and the rename is not caught; closing
// that would need the rename itself to follow the path.
func samePlace(rt *os.Root, p string, at lockKey) error {
	dir, name, err := resolve(rt, p)
	if err != nil || name != at.name {
		return errMoved
	}
	fi, err := rt.Stat(dir)
	if err != nil {
		return errMoved
	}
	if sys, ok := fi.Sys().(*syscall.Stat_t); !ok || uint64(sys.Dev) != at.dev || sys.Ino != at.ino {
		return errMoved
	}
	return nil
}

func (s *server) hook(step string) error {
	if s.saveHook == nil {
		return nil
	}
	if err := s.saveHook(step); err != nil {
		return saveError(err)
	}
	return nil
}

// openAt opens the regular file name in the folder dfd, never through a
// link, and works out its kind and version.
func (s *server) openAt(dfd int, name string, mode int) (*openedFile, error) {
	fd, err := unix.Openat(dfd, name, mode|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	switch {
	case errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOENT):
		return nil, errMoved
	case err != nil:
		return nil, saveError(err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return nil, saveError(err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		unix.Close(fd)
		return nil, errNotFile
	}
	// O_NONBLOCK only kept a FIFO from holding up the open.
	if err := unix.SetNonblock(fd, false); err != nil {
		unix.Close(fd)
		return nil, saveError(err)
	}
	o := &openedFile{f: os.NewFile(uintptr(fd), name)}
	if err := s.describe(o); err != nil {
		o.f.Close()
		return nil, err
	}
	return o, nil
}

// presentVersion is the version of what is at name now, for a 412, or ""
// if there is no file with a version.
func (s *server) presentVersion(dfd int, name string) string {
	o, err := s.openAt(dfd, name, unix.O_RDONLY)
	if err != nil {
		return ""
	}
	defer o.f.Close()
	return o.version
}

func unchanged(info fs.FileInfo, kind string, req *saveRequest) saveResult {
	size := info.Size()
	return saveResult{http.StatusOK, statResult{
		Type:     "file",
		Size:     &size,
		Modified: formatTime(info.ModTime()),
		Kind:     kind,
		Version:  req.version,
	}}
}

func head(b []byte) []byte { return b[:min(len(b), headSize)] }

// hashNow hashes f without the cache. It returns "" when f is over the
// limit or changed while it was read, and the state it hashed.
func (s *server) hashNow(f *os.File) (string, fs.FileInfo, error) {
	before, err := f.Stat()
	if err != nil {
		return "", nil, saveError(err)
	}
	if before.Size() > maxRaw {
		return "", before, nil
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(f, 0, maxRaw+1)); err != nil {
		return "", nil, saveError(err)
	}
	after, err := f.Stat()
	if err != nil {
		return "", nil, saveError(err)
	}
	k1, ok1 := s.keyOf(before)
	k2, ok2 := s.keyOf(after)
	if !ok1 || !ok2 || k1 != k2 {
		return "", after, nil
	}
	return hex.EncodeToString(h.Sum(nil)), after, nil
}

func (s *server) keyOfStat(st *unix.Stat_t) fileKey {
	return fileKey{
		dev:   uint64(st.Dev),
		ino:   st.Ino,
		size:  st.Size,
		mtime: s.fileTime(st.Mtim.Nano()),
		ctime: s.fileTime(st.Ctim.Nano()),
		uid:   st.Uid,
		gid:   st.Gid,
		mode:  uint32(st.Mode),
	}
}

// --- the temporary file -----------------------------------------------------

type tempFile struct {
	dfd      int
	name     string
	f        *os.File
	ino      uint64
	placed   bool     // renamed to the file's name: nothing to remove
	swapped  bool     // the temporary name was swapped with the file's at least once
	holdsOld fileKey  // swapped: the temporary name holds the old file
	old      *os.File // the old file, open, to lift its ACL when it is in the way
}

// newTemp makes .ide-save-<random> in the folder dfd, new and never
// through a link.
func newTemp(dfd int, perm uint32) (*tempFile, error) {
	for range 3 {
		var b [16]byte
		_, _ = rand.Read(b[:])
		name := tempPrefix + hex.EncodeToString(b[:])
		fd, err := unix.Openat(dfd, name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, perm)
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			return nil, saveError(err)
		}
		t := &tempFile{dfd: dfd, name: name, f: os.NewFile(uintptr(fd), name)}
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			t.f.Close()
			_ = unix.Unlinkat(dfd, name, 0)
			return nil, saveError(err)
		}
		t.ino = st.Ino
		return t, nil
	}
	return nil, errInternal
}

// discard closes the temporary file and removes the temporary name: the
// new file if the save did not happen, the old one if it was swapped out.
// Anything else found there is someone else's and stays. It runs on every
// way out of a save, a panic included.
func (t *tempFile) discard() {
	// Open until the name is gone: an ACL that denies deleting it is
	// lifted through the descriptor.
	defer t.f.Close()
	if t.placed {
		return
	}
	var st unix.Stat_t
	if unix.Fstatat(t.dfd, t.name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil {
		return
	}
	switch {
	case !t.swapped, st.Ino == t.ino:
		// Never swapped, the random name is still this save's. The inode
		// cannot say so everywhere: on exFAT it changes with the first
		// write.
		unlinkAt(t.dfd, t.name, int(t.f.Fd()))
	case t.holdsOld != fileKey{} && uint64(st.Dev) == t.holdsOld.dev && st.Ino == t.holdsOld.ino:
		unlinkAt(t.dfd, t.name, int(t.old.Fd()))
	}
}

// renameOverEmpty puts the temporary file at name if nothing is there. An
// empty file holds the name for the moment in between, and goes again if
// the rename fails.
func (t *tempFile) renameOverEmpty(name string) error {
	fd, err := unix.Openat(t.dfd, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o644)
	if err != nil {
		return err
	}
	unix.Close(fd)
	if err := unix.Renameat(t.dfd, t.name, t.dfd, name); err != nil {
		_ = unix.Unlinkat(t.dfd, name, 0)
		return err
	}
	t.placed = true
	return nil
}

func (t *tempFile) result(req *saveRequest, status int) saveResult {
	modified := time.Now()
	if info, err := t.f.Stat(); err == nil {
		modified = info.ModTime()
	}
	size := int64(len(req.body))
	return saveResult{status, statResult{
		Type:     "file",
		Size:     &size,
		Modified: formatTime(modified),
		Kind:     detectKind(head(req.body), len(req.body) <= headSize),
		Version:  req.version,
	}}
}

// copyOwnerMode gives the new file the old one's owner, group and mode,
// as far as this user may.
func copyOwnerMode(t *os.File, old fs.FileInfo) error {
	sys, ok := old.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	fd := int(t.Fd())
	mode := uint32(sys.Mode) & 0o7777
	var cur unix.Stat_t
	if err := unix.Fstat(fd, &cur); err != nil {
		return saveError(err)
	}
	if cur.Uid != sys.Uid || cur.Gid != sys.Gid {
		// Only root may give a file away; a group this user is in works.
		if unix.Fchown(fd, int(sys.Uid), int(sys.Gid)) != nil {
			_ = unix.Fchown(fd, -1, int(sys.Gid))
		}
		if err := unix.Fstat(fd, &cur); err != nil {
			return saveError(err)
		}
		if cur.Uid != sys.Uid || cur.Gid != sys.Gid {
			// Set-id bits run a program as its owner or group: they must
			// not move to a different one.
			mode &^= unix.S_ISUID | unix.S_ISGID
		}
	}
	if err := unix.Fchmod(fd, mode); err != nil && !refused(err) {
		return saveError(err)
	}
	return nil
}

// copyXattrs copies the extended attributes it can. One the system will
// not set, such as com.apple.provenance, is left out: the content matters
// more. A full disk is not left out.
func copyXattrs(from, to *os.File) error {
	src, dst := int(from.Fd()), int(to.Fd())
	names, err := listXattrs(src)
	if err != nil {
		return nil
	}
	for _, name := range names {
		val, ok := getXattr(src, name)
		if !ok {
			continue
		}
		if err := unix.Fsetxattr(dst, name, val, 0); isDiskFull(err) {
			return errDiskFull
		}
	}
	return nil
}

func listXattrs(fd int) ([]string, error) {
	for range 3 {
		n, err := unix.Flistxattr(fd, nil)
		if err != nil || n == 0 {
			return nil, err
		}
		buf := make([]byte, n)
		n, err = unix.Flistxattr(fd, buf)
		if errors.Is(err, unix.ERANGE) {
			continue // grew meanwhile
		}
		if err != nil {
			return nil, err
		}
		var names []string
		for _, name := range strings.Split(string(buf[:n]), "\x00") {
			if name != "" {
				names = append(names, name)
			}
		}
		return names, nil
	}
	return nil, unix.ERANGE
}

func getXattr(fd int, name string) ([]byte, bool) {
	for range 3 {
		n, err := unix.Fgetxattr(fd, name, nil)
		if err != nil || n > maxXattr {
			return nil, false
		}
		buf := make([]byte, n)
		n, err = unix.Fgetxattr(fd, name, buf)
		if errors.Is(err, unix.ERANGE) {
			continue
		}
		if err != nil {
			return nil, false
		}
		return buf[:n], true
	}
	return nil, false
}

func refused(err error) bool {
	return errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) ||
		errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP)
}

func isDiskFull(err error) bool {
	return errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EDQUOT)
}

// saveError is fsError for writing.
func saveError(err error) error {
	var e *apiError
	switch {
	case errors.As(err, &e):
		return e
	case isDiskFull(err):
		return errDiskFull
	case errors.Is(err, fs.ErrPermission), errors.Is(err, unix.EROFS):
		return errWriteForbidden
	}
	return fsError(err)
}

// --- one save at a time per file --------------------------------------------

type lockKey struct {
	dev, ino uint64 // the folder
	name     string
}

type fileLock struct {
	ch   chan struct{}
	refs int
}

type fileLocks struct {
	mu sync.Mutex
	m  map[lockKey]*fileLock
}

// lock waits for k, or until gone is closed. Entries live only while
// someone holds or waits for them.
func (l *fileLocks) lock(k lockKey, gone <-chan struct{}) (unlock func(), ok bool) {
	l.mu.Lock()
	fl := l.m[k]
	if fl == nil {
		fl = &fileLock{ch: make(chan struct{}, 1)}
		l.m[k] = fl
	}
	fl.refs++
	l.mu.Unlock()
	release := func() {
		l.mu.Lock()
		if fl.refs--; fl.refs == 0 {
			delete(l.m, k)
		}
		l.mu.Unlock()
	}
	select {
	case fl.ch <- struct{}{}:
		return func() { <-fl.ch; release() }, true
	case <-gone:
		release()
		return nil, false
	}
}
