package files

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// Saves on macOS: file flags and ACLs.

func TestSaveImmutable(t *testing.T) {
	h := newHarness(t)
	p := h.file("a.txt", "old")
	if err := unix.Chflags(p, unix.UF_IMMUTABLE); err != nil {
		t.Skip("cannot set the immutable flag here:", err)
	}
	t.Cleanup(func() { unix.Chflags(p, 0) })
	expectError(t, h.put("a.txt", "new", ifMatch("old")), 403, "forbidden")
	if h.read("a.txt") != "old" {
		t.Fatal("changed")
	}
	h.noTemps()
}

// aclOf is the ACL of p as ls -le shows it, "" for none.
func aclOf(t *testing.T, p string) string {
	t.Helper()
	out, err := exec.Command("/bin/ls", "-led", p).Output()
	if err != nil {
		t.Fatalf("ls -led %s: %v", p, err)
	}
	_, entries, _ := strings.Cut(string(out), "\n")
	return strings.TrimSpace(entries)
}

// addACL adds an ACL entry to each of paths. The test's folder gets its
// ACLs taken off afterwards, so it can be removed.
func addACL(h *harness, entry string, paths ...string) {
	h.t.Helper()
	for _, p := range paths {
		if out, err := exec.Command("/bin/chmod", "+a", entry, p).CombinedOutput(); err != nil {
			h.t.Skipf("no ACLs here: %v %s", err, out)
		}
	}
	h.t.Cleanup(func() { exec.Command("/bin/chmod", "-RN", filepath.Dir(h.root)).Run() })
}

func TestSaveKeepsACL(t *testing.T) {
	h := newHarness(t)
	own := h.file("own.txt", "old")
	addACL(h, "everyone deny readextattr", own)
	// plain.txt was there before the folder passed an ACL on to new files,
	// both.txt came after and has one of its own as well.
	plain := h.file("inh/plain.txt", "old")
	addACL(h, "everyone allow read,file_inherit", filepath.Join(h.root, "inh"))
	both := h.file("inh/both.txt", "old")
	addACL(h, "everyone deny readextattr", both)
	for _, p := range []string{own, plain, both} {
		before := aclOf(t, p)
		rel, _ := filepath.Rel(h.root, p)
		expectSaved(t, h.put(rel, "new", ifMatch("old")), 200, "new")
		if got := aclOf(t, p); got != before {
			t.Errorf("%s: ACL %q, want %q", rel, got, before)
		}
	}
	if aclOf(t, plain) != "" {
		t.Error("plain.txt got its folder's ACL")
	}
	h.noTemps()
}

// TestSaveACLDenies saves files whose ACL denies deleting or writing
// them, and new files in a folder that hands such an ACL down. Whatever
// the answer, no temporary file stays and a refused save changed nothing.
func TestSaveACLDenies(t *testing.T) {
	for _, c := range []struct{ name, entry, path string }{
		{"deny delete", "everyone deny delete", "a.txt"},
		{"deny write", "everyone deny write", "a.txt"},
		{"deny delete, new file", "everyone deny delete,file_inherit", "d/n.txt"},
		{"deny delete, replaced in folder", "everyone deny delete,file_inherit", "d/a.txt"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			h.file("a.txt", "old")
			h.file("d/a.txt", "old")
			target, hdr := filepath.Join(h.root, c.path), ifMatch("old")
			if c.path == "d/n.txt" {
				hdr = ifNone()
			}
			if strings.HasPrefix(c.path, "d/") {
				addACL(h, c.entry, filepath.Join(h.root, "d"))
			} else {
				addACL(h, c.entry, target)
			}
			existed := c.path != "d/n.txt"
			before := ""
			if existed {
				before = aclOf(t, target)
			}
			w := h.put(c.path, "new", hdr)
			t.Logf("%d %s", w.Code, w.Body.String())
			switch w.Code {
			case 200, 201:
				expectSaved(t, w, w.Code, "new")
				if h.read(c.path) != "new" {
					t.Fatal("not saved")
				}
			default:
				expectError(t, w, 403, "forbidden")
				if c.path == "d/n.txt" {
					if _, err := os.Lstat(target); err == nil {
						t.Fatal("made")
					}
				} else if h.read(c.path) != "old" {
					t.Fatal("changed")
				}
			}
			if existed && aclOf(t, target) != before {
				t.Fatalf("ACL %q, want %q", aclOf(t, target), before)
			}
			h.noTemps()
		})
	}
}

// TestSaveACLUnreadable: an ACL this user may not read cannot be kept,
// so the save is refused rather than made without it.
func TestSaveACLUnreadable(t *testing.T) {
	h := newHarness(t)
	p := h.file("a.txt", "old")
	addACL(h, "everyone deny readsecurity", p)
	expectError(t, h.put("a.txt", "new", ifMatch("old")), 403, "forbidden")
	if h.read("a.txt") != "old" {
		t.Fatal("changed")
	}
	h.noTemps()
}

// TestUnlinkAtLiftsACL removes a name whose file denies deleting it, as
// the old file swapped out to the temporary name may. Another hard link
// to the file keeps the ACL.
func TestUnlinkAtLiftsACL(t *testing.T) {
	h := newHarness(t)
	p := h.file(tempPrefix+"x", "old")
	other := filepath.Join(h.root, "other")
	if err := os.Link(p, other); err != nil {
		t.Fatal(err)
	}
	addACL(h, "everyone deny delete", p)
	want := aclOf(t, other)
	if err := os.Remove(p); err == nil {
		t.Fatal("the ACL did not deny deleting")
	}
	d, _ := os.Open(h.root)
	defer d.Close()
	f, _ := os.Open(p)
	defer f.Close()
	unlinkAt(int(d.Fd()), tempPrefix+"x", int(f.Fd()))
	h.noTemps()
	if got := aclOf(t, other); got != want || h.read("other") != "old" {
		t.Fatalf("other link: ACL %q, want %q", got, want)
	}
}
