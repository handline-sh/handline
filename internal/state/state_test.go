package state

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// shortTemp is a folder whose paths are short enough for unix sockets.
func shortTemp(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "tn")
	if err != nil {
		t.Fatal(err)
	}
	d, _ = filepath.EvalSymlinks(d)
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func openHome(t *testing.T) *Home {
	t.Helper()
	h, err := Open(filepath.Join(shortTemp(t), "home"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	return h
}

func TestOpenMakesPrivateFolder(t *testing.T) {
	h := openHome(t)
	for _, d := range []string{h.Dir, h.Path(LogsDir), h.Path(CodeServerDir)} {
		fi, err := os.Lstat(d)
		if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v %v", d, fi.Mode(), err)
		}
	}
}

// Look makes nothing: a missing folder reads as an empty one, and nothing
// can be written there.
func TestLook(t *testing.T) {
	base := shortTemp(t)
	dir := filepath.Join(base, "h")
	h, err := Look(dir)
	if err != nil || !h.Missing() || h.Dir != dir {
		t.Fatalf("%+v %v", h, err)
	}
	if c, err := h.ReadConfig(); err != nil || c.Folders != nil {
		t.Errorf("config %+v %v", c, err)
	}
	if list, err := h.ReadDevices(); err != nil || len(list) != 0 {
		t.Errorf("devices %v %v", list, err)
	}
	if h.Marked() {
		t.Error("marked")
	}
	unlock, ok, err := h.Lock(ServeLock)
	if !ok || err != nil {
		t.Errorf("lock: %v %v", ok, err)
	} else {
		unlock()
	}
	if _, err := NewDevices(h, log.New(io.Discard, "", 0)).Remove("nPHONE"); !errors.Is(err, ErrNoMatch) {
		t.Errorf("remove: %v", err)
	}
	if h.WriteConfig(Config{}) == nil || h.WriteDevices(nil) == nil || h.CreateConfig(Config{}) == nil {
		t.Error("wrote without a folder")
	}
	h.Close()
	if left, _ := os.ReadDir(base); len(left) != 0 {
		t.Errorf("made %v", left)
	}

	// One that is there is checked and used as Open does.
	if h, err = Open(dir); err != nil {
		t.Fatal(err)
	}
	h.Close()
	if h, err = Look(dir); err != nil || h.Missing() || !h.Marked() {
		t.Fatalf("%+v %v", h, err)
	}
	h.Close()
	os.Chmod(dir, 0o777)
	var ue *UnsafeError
	if _, err := Look(dir); !errors.As(err, &ue) {
		t.Errorf("unsafe folder: %v", err)
	}
}

func TestOpenRefusesUnsafeFolders(t *testing.T) {
	base := shortTemp(t)
	unsafe := func(name string, setup func(p string)) {
		t.Helper()
		p := filepath.Join(base, name)
		setup(p)
		h, err := Open(p)
		var ue *UnsafeError
		if !errors.As(err, &ue) {
			if h != nil {
				h.Close()
			}
			t.Errorf("%s: %v, want it refused", name, err)
		}
	}
	unsafe("group-writable", func(p string) { os.Mkdir(p, 0o700); os.Chmod(p, 0o770) })
	unsafe("world-writable", func(p string) { os.Mkdir(p, 0o700); os.Chmod(p, 0o707) })
	unsafe("link", func(p string) { os.Mkdir(p+"-real", 0o700); os.Symlink(p+"-real", p) })
	unsafe("file", func(p string) { os.WriteFile(p, nil, 0o600) })
	// A parent others may write to, without the sticky bit.
	open := filepath.Join(base, "open")
	os.Mkdir(open, 0o700)
	os.Chmod(open, 0o777)
	unsafe("open/home", func(string) {})
	// With the sticky bit, as /tmp: fine.
	sticky := filepath.Join(base, "sticky")
	os.Mkdir(sticky, 0o700)
	os.Chmod(sticky, 0o777|os.ModeSticky)
	h, err := Open(filepath.Join(sticky, "home"))
	if err != nil {
		t.Fatalf("sticky parent: %v", err)
	}
	h.Close()
	if _, err := Open("relative/home"); err == nil {
		t.Error("a relative path was taken")
	}
}

// A grandparent others may write to is refused too, not only the folder's
// direct parent.
func TestOpenRefusesUnsafeGrandparent(t *testing.T) {
	base := shortTemp(t)
	grand := filepath.Join(base, "grand")
	mid := filepath.Join(grand, "mid")
	if err := os.MkdirAll(mid, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(grand, 0o777); err != nil {
		t.Fatal(err)
	}
	h, err := Open(filepath.Join(mid, "home"))
	var ue *UnsafeError
	if !errors.As(err, &ue) {
		if h != nil {
			h.Close()
		}
		t.Fatalf("world-writable grandparent: %v, want it refused", err)
	}
}

// A trusted user-owned symlink whose resolved target has an unsafe
// grandparent is refused, while one whose resolved chain is safe succeeds.
func TestOpenAncestorSymlinkChain(t *testing.T) {
	base := shortTemp(t)

	safeTarget := filepath.Join(base, "safe", "mid")
	if err := os.MkdirAll(safeTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	safeLink := filepath.Join(base, "safe-link")
	if err := os.Symlink(safeTarget, safeLink); err != nil {
		t.Fatal(err)
	}
	h, err := Open(filepath.Join(safeLink, "home"))
	if err != nil {
		t.Fatalf("trusted symlink with safe ancestors: %v", err)
	}
	h.Close()

	unsafeGrand := filepath.Join(base, "unsafe-grand")
	unsafeTarget := filepath.Join(unsafeGrand, "mid")
	if err := os.MkdirAll(unsafeTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unsafeGrand, 0o777); err != nil {
		t.Fatal(err)
	}
	unsafeLink := filepath.Join(base, "unsafe-link")
	if err := os.Symlink(unsafeTarget, unsafeLink); err != nil {
		t.Fatal(err)
	}
	h, err = Open(filepath.Join(unsafeLink, "home"))
	var ue *UnsafeError
	if !errors.As(err, &ue) {
		if h != nil {
			h.Close()
		}
		t.Fatalf("symlink into world-writable grandparent: %v, want it refused", err)
	}
}

func TestOpenTightensReadableFolder(t *testing.T) {
	p := filepath.Join(shortTemp(t), "home")
	os.Mkdir(p, 0o700)
	os.Chmod(p, 0o755)
	h, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o700 {
		t.Errorf("mode %v", fi.Mode().Perm())
	}
}

func TestDefaultDir(t *testing.T) {
	t.Setenv("HANDLINE_HOME", "relative")
	if _, err := DefaultDir(); err == nil {
		t.Error("a relative HANDLINE_HOME was taken")
	}
	t.Setenv("HANDLINE_HOME", "/x/y/")
	if d, err := DefaultDir(); err != nil || d != "/x/y" {
		t.Errorf("%q %v", d, err)
	}
	t.Setenv("HANDLINE_HOME", "")
	if d, err := DefaultDir(); err != nil || filepath.Base(d) != DirName {
		t.Errorf("%q %v", d, err)
	}
}

func TestReadFileRefusesUnsafeFiles(t *testing.T) {
	h := openHome(t)
	os.WriteFile(h.Path("writable"), []byte("{}"), 0o600)
	os.Chmod(h.Path("writable"), 0o622)
	os.WriteFile(filepath.Join(filepath.Dir(h.Dir), "outside"), []byte("{}"), 0o600)
	os.Symlink(filepath.Join(filepath.Dir(h.Dir), "outside"), h.Path("link"))
	os.Mkdir(h.Path("dir"), 0o700)
	for _, name := range []string{"writable", "link", "dir"} {
		if _, err := h.ReadFile(name); err == nil {
			t.Errorf("%s was read", name)
		}
	}
}

func TestConfig(t *testing.T) {
	h := openHome(t)
	c, err := h.ReadConfig()
	if err != nil || c.Folders != nil || c.ListenPort() != DefaultPort {
		t.Fatalf("missing config: %+v %v", c, err)
	}
	if got := c.FolderList("/Users/me"); len(got) != 1 || got[0] != "/Users/me" {
		t.Errorf("default folders %v", got)
	}
	// An empty list stays empty: no folders, not the home folder.
	if err := h.WriteConfig(Config{Folders: []string{}}); err != nil {
		t.Fatal(err)
	}
	c, err = h.ReadConfig()
	if err != nil || c.Folders == nil || len(c.FolderList("/Users/me")) != 0 {
		t.Fatalf("empty folders: %+v %v", c, err)
	}
	if fi, _ := os.Stat(h.Path(ConfigFile)); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode().Perm())
	}
	want := Config{Folders: []string{"/a", "/b c"}, Port: 9000, CodeServer: "/opt/cs/bin/code-server"}
	if err := h.WriteConfig(want); err != nil {
		t.Fatal(err)
	}
	c, err = h.ReadConfig()
	if err != nil || fmt.Sprint(c) != fmt.Sprint(want) {
		t.Errorf("%+v %v", c, err)
	}
	for _, bad := range []string{
		`{"folders": ["relative"]}`,
		`{"folders": ["/a/../b"]}`,
		`{"port": 70000}`,
		`{"codeServer": "code-server"}`,
		`{"unknown": 1}`,
		`{"port": 1} {"port": 2}`,
		`{"port":`,
		``,
	} {
		os.WriteFile(h.Path(ConfigFile), []byte(bad), 0o600)
		var ce *ConfigError
		if _, err := h.ReadConfig(); !errors.As(err, &ce) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if err := h.WriteConfig(Config{Folders: []string{"rel"}}); err == nil {
		t.Error("wrote a relative folder")
	}
}

func newDevices(t *testing.T) (*Devices, *bytes.Buffer) {
	t.Helper()
	var logs bytes.Buffer
	d := NewDevices(openHome(t), log.New(&logs, "", 0))
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	d.now = func() time.Time { now = now.Add(time.Second); return now }
	return d, &logs
}

func TestDevicesAllowRemove(t *testing.T) {
	d, logs := newDevices(t)
	if d.Approved("nPHONE") {
		t.Fatal("approved without devices.json")
	}
	if _, err := d.Allow("nPHONE"); !errors.Is(err, ErrNoMatch) {
		t.Fatalf("allowed a node that never asked: %v", err)
	}
	d.Waiting("nPHONE", "Alex's iPhone")
	d.Waiting("nPAD", "iPad")
	d.Waiting("nPAD2", "iPad")
	if _, err := d.Allow("ipad"); !errors.Is(err, ErrAmbiguous) {
		t.Errorf("ambiguous name: %v", err)
	}
	dv, err := d.Allow("alex's iphone")
	if err != nil || dv.ID != "nPHONE" || dv.Name != "Alex's iPhone" {
		t.Fatalf("%+v %v", dv, err)
	}
	if !d.Approved("nPHONE") || d.Approved("nPAD") {
		t.Fatal("approval")
	}
	if _, err := d.Allow("nphone"); !errors.Is(err, ErrApproved) {
		t.Errorf("allowed twice: %v", err)
	}
	if _, err := d.Allow("npad2"); err != nil {
		t.Fatal(err)
	}
	approved, waiting, err := d.List()
	if err != nil || len(approved) != 2 || approved[0].ID != "nPHONE" || len(waiting) != 1 || waiting[0].ID != "nPAD" {
		t.Fatalf("%+v %+v %v", approved, waiting, err)
	}
	// Read back by a new reader, as after a restart.
	d2 := NewDevices(d.h, log.New(io.Discard, "", 0))
	if !d2.Approved("nPHONE") || !d2.Approved("nPAD2") {
		t.Error("not kept in devices.json")
	}
	if fi, _ := os.Stat(d.h.Path(DevicesFile)); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode().Perm())
	}
	if _, err := d.Remove("nobody"); !errors.Is(err, ErrNoMatch) {
		t.Error(err)
	}
	if dv, err := d.Remove("Alex's iPhone"); err != nil || dv.ID != "nPHONE" {
		t.Fatal(dv, err)
	}
	if d.Approved("nPHONE") || d2.Approved("nPHONE") || !d2.Approved("nPAD2") {
		t.Error("remove")
	}
	if strings.Contains(logs.String(), "iPhone") || strings.Contains(logs.String(), "nPHONE") {
		t.Errorf("log names a device: %q", logs.String())
	}
	entries, _ := os.ReadDir(d.h.Dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("left %s", e.Name())
		}
	}
}

// devices.json that cannot be read approves nobody, never everybody, and
// is not written over.
func TestDevicesUnreadable(t *testing.T) {
	d, logs := newDevices(t)
	d.Waiting("nPHONE", "phone")
	if _, err := d.Allow("nPHONE"); err != nil {
		t.Fatal(err)
	}
	good, _ := os.ReadFile(d.h.Path(DevicesFile))
	for _, bad := range []string{
		"",
		`{"version":1,"devices":[{"id":"nPHONE","name":"phone","approved":"2026-12-17T10:00:00Z"}`, // cut short
		`{"version":1,"devices":[{"id":"nPHONE"}]} trailing`,
		`{"version":2,"devices":[]}`,
		`{"version":1,"devices":[{"id":"n/../x"}]}`,
		`{"version":1,"devices":[{"id":"nPHONE"},{"id":"nPHONE"}]}`,
		`{"version":1,"devices":[],"all":true}`,
		`null`,
	} {
		os.WriteFile(d.h.Path(DevicesFile), []byte(bad), 0o600)
		// A new stamp: the size or mtime differs from the last write.
		os.Chtimes(d.h.Path(DevicesFile), time.Now(), time.Now().Add(time.Duration(len(bad))*time.Second))
		if d.Approved("nPHONE") || d.Approved("") {
			t.Errorf("%q approved someone", bad)
		}
		if _, _, err := d.List(); err == nil {
			t.Errorf("%q: List has no error", bad)
		}
		d.Waiting("nOTHER", "other")
		if _, err := d.Allow("nOTHER"); err == nil {
			t.Errorf("%q: allowed over an unreadable file", bad)
		}
		if _, err := d.Remove("nPHONE"); err == nil {
			t.Errorf("%q: removed from an unreadable file", bad)
		}
		if got, _ := os.ReadFile(d.h.Path(DevicesFile)); string(got) != bad {
			t.Errorf("%q was written over", bad)
		}
	}
	// Writable by others: refused as well.
	os.WriteFile(d.h.Path(DevicesFile), good, 0o600)
	os.Chmod(d.h.Path(DevicesFile), 0o622)
	if d.Approved("nPHONE") {
		t.Error("a devices.json others may write was used")
	}
	os.Chmod(d.h.Path(DevicesFile), 0o600)
	os.Chtimes(d.h.Path(DevicesFile), time.Now(), time.Now().Add(time.Hour))
	if !d.Approved("nPHONE") {
		t.Error("fixed file not read again")
	}
	if strings.Contains(logs.String(), "phone") {
		t.Errorf("log: %q", logs.String())
	}
}

// A write that stops half way leaves the old devices.json whole: only the
// temporary file is half written, and the next write does not trip on it.
func TestDevicesHalfWritten(t *testing.T) {
	d, _ := newDevices(t)
	d.Waiting("nPHONE", "phone")
	if _, err := d.Allow("nPHONE"); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(d.h.Path("."+DevicesFile+".tmp-0123456789abcdef"), []byte(`{"version":1,"dev`), 0o600)
	if !d.Approved("nPHONE") {
		t.Fatal("lost by a stray temporary file")
	}
	d.Waiting("nPAD", "pad")
	if _, err := d.Allow("nPAD"); err != nil {
		t.Fatal(err)
	}
	// A write that fails (the folder is read-only) changes nothing.
	os.Chmod(d.h.Dir, 0o500)
	d.Waiting("nMAC", "mac")
	_, err := d.Allow("nMAC")
	os.Chmod(d.h.Dir, 0o700)
	if err == nil {
		t.Skip("the folder was writable anyway (root?)")
	}
	if !d.Approved("nPHONE") || !d.Approved("nPAD") || d.Approved("nMAC") {
		t.Error("a failed write changed the list")
	}
}

func TestWaitingList(t *testing.T) {
	d, _ := newDevices(t)
	for i := range MaxWaiting + 3 {
		d.Waiting(fmt.Sprintf("n%d", i), fmt.Sprintf("node %d", i))
	}
	d.Waiting("n/bad", "bad id")
	_, waiting, _ := d.List()
	if len(waiting) != MaxWaiting || waiting[0].ID != "n3" {
		t.Fatalf("%d waiting, first %v", len(waiting), waiting[0])
	}
	// Asking again keeps a node in.
	d.Waiting("n3", "node 3")
	d.Waiting("nNEW", "new")
	_, waiting, _ = d.List()
	for _, w := range waiting {
		if w.ID == "n4" {
			t.Error("n4 should have gone, it is the oldest now")
		}
	}
}

func TestCleanName(t *testing.T) {
	for in, want := range map[string]string{
		"Alex's iPhone":            "Alex's iPhone",
		"evil\x1b[2J\x1b]0;x\x07":  "evil[2J]0;x",
		"rtl\u202egnp.exe":         "rtlgnp.exe",
		"bad\xffutf8":              "badutf8",
		"  spaced\n":               "spaced",
		strings.Repeat("長", 100):   strings.Repeat("長", 64),
		"zero\u200bwidth\ufeffbom": "zerowidthbom",
	} {
		if got := CleanName(in); got != want {
			t.Errorf("CleanName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestListen(t *testing.T) {
	h := openHome(t)
	ln, err := h.Listen(TermSocket)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(h.Path(TermSocket))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v %v", fi.Mode(), err)
	}
	go func(ln net.Listener) {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Write([]byte("hi"))
			c.Close()
		}
	}(ln)
	c, err := net.Dial("unix", h.Path(TermSocket))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(c)
	c.Close()
	if string(b) != "hi" {
		t.Errorf("read %q", b)
	}
	if _, err := h.Listen(TermSocket); !errors.Is(err, ErrRunning) {
		t.Errorf("took over a live socket: %v", err)
	}
	ln.(*ownListener).SetUnlinkOnClose(false)
	ln.Close()
	// A stale socket is replaced.
	ln, err = h.Listen(TermSocket)
	if err != nil {
		t.Fatalf("stale socket: %v", err)
	}
	ln.Close()
	// Not a socket: left alone.
	os.WriteFile(h.Path("x.sock"), nil, 0o600)
	if _, err := h.Listen("x.sock"); err == nil {
		t.Error("replaced a file")
	}
}

func TestSocketPathTooLong(t *testing.T) {
	base := shortTemp(t)
	long := filepath.Join(base, strings.Repeat("d", 100-len(base)))
	h, err := Open(long)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if _, err := h.SocketPath(TermSocket); err == nil {
		t.Error("a path too long for a socket was taken")
	}
	if _, err := h.Listen(TermSocket); err == nil {
		t.Error("listened")
	}
}

func TestLock(t *testing.T) {
	h := openHome(t)
	unlock, ok, err := h.Lock(ServeLock)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	// flock is per open file: a second open in this process is refused too.
	if _, ok, err := h.Lock(ServeLock); ok || err != nil {
		t.Error("locked twice", ok, err)
	}
	unlock()
	unlock2, ok, err := h.Lock(ServeLock)
	if !ok || err != nil {
		t.Error("not free after unlock", ok, err)
	}
	unlock2()
}

// Only a folder Open made is marked, so uninstall never removes a
// HANDLINE_HOME that was there before.
func TestMarker(t *testing.T) {
	base := shortTemp(t)
	h, err := Open(filepath.Join(base, "new"))
	if err != nil {
		t.Fatal(err)
	}
	if !h.Marked() {
		t.Error("a folder Open made is not marked")
	}
	h.Close()
	h, _ = Open(filepath.Join(base, "new"))
	if !h.Marked() {
		t.Error("the mark is gone on the next Open")
	}
	h.Close()
	old := filepath.Join(base, "old")
	os.Mkdir(old, 0o700)
	h, err = Open(old)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if h.Marked() {
		t.Error("a folder that was there before is marked")
	}
	if _, err := os.Stat(filepath.Join(old, MarkerFile)); err == nil {
		t.Error("marker written into a folder that was there before")
	}
	// A marker that says something else is not ours.
	os.WriteFile(filepath.Join(old, MarkerFile), []byte("x"), 0o600)
	if h.Marked() {
		t.Error("a foreign marker counts")
	}
}

func TestWaitingGivesListedName(t *testing.T) {
	h := openHome(t)
	d := NewDevices(h, log.New(io.Discard, "", 0))
	if got := d.Waiting("nPHONE", "phone\x1b[2J‮"); got != "phone[2J" {
		t.Errorf("listed as %q", got)
	}
	if got := d.Waiting("n/bad", "x"); got != "" {
		t.Errorf("invalid id listed as %q", got)
	}
}

// CheckMarked looks at the folder as it is when asked, not as it was
// opened.
func TestCheckMarked(t *testing.T) {
	base := shortTemp(t)
	dir := filepath.Join(base, "made")
	h, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	h.Close()
	if err := CheckMarked(dir); err != nil {
		t.Fatalf("a marked folder: %v", err)
	}
	// Marker taken away after Open.
	os.Remove(filepath.Join(dir, MarkerFile))
	if CheckMarked(dir) == nil {
		t.Error("a folder without the marker passes")
	}
	// The folder swapped for a link to a marked one.
	other := filepath.Join(base, "other")
	if h, err := Open(other); err == nil {
		h.Close()
	}
	os.RemoveAll(dir)
	os.Symlink(other, dir)
	if CheckMarked(dir) == nil {
		t.Error("a link passes")
	}
	// The marker as a link to a marker elsewhere.
	plain := filepath.Join(base, "plain")
	os.Mkdir(plain, 0o700)
	os.Symlink(filepath.Join(other, MarkerFile), filepath.Join(plain, MarkerFile))
	if CheckMarked(plain) == nil {
		t.Error("a linked marker passes")
	}
	if CheckMarked(filepath.Join(base, "missing")) == nil {
		t.Error("a missing folder passes")
	}
}

// RemoveMarked removes a marked folder with everything in it, and refuses
// an unmarked one or a link without touching what is inside.
func TestRemoveMarked(t *testing.T) {
	base := shortTemp(t)
	dir := filepath.Join(base, "made")
	h, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	h.Close()
	svc := filepath.Join(dir, "logs", "serve.log")
	if err := os.WriteFile(svc, []byte("log"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "code-server", "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := RemoveMarked(dir); err != nil {
		t.Fatalf("marked folder: %v", err)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("folder left: %v", err)
	}

	// An unmarked folder stays as it is.
	plain := filepath.Join(base, "plain")
	if err := os.Mkdir(plain, 0o700); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(plain, "keep")
	if err := os.WriteFile(keep, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveMarked(plain); err == nil {
		t.Error("an unmarked folder was removed")
	}
	if b, err := os.ReadFile(keep); err != nil || string(b) != "keep" {
		t.Errorf("unmarked folder contents: %q %v", b, err)
	}

	// A link to a marked folder is refused and its target stays.
	other := filepath.Join(base, "other")
	if h, err := Open(other); err == nil {
		h.Close()
	}
	otherKeep := filepath.Join(other, "logs", "keep")
	if err := os.WriteFile(otherKeep, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	if err := RemoveMarked(link); err == nil {
		t.Error("a link was removed")
	}
	if b, err := os.ReadFile(otherKeep); err != nil || string(b) != "keep" {
		t.Errorf("link target contents: %q %v", b, err)
	}

	// If dir is replaced before final rmdir, the replacement is not removed.
	swapped := filepath.Join(base, "swapped")
	if h, err := Open(swapped); err != nil {
		t.Fatal(err)
	} else {
		h.Close()
	}
	movedAside := filepath.Join(base, "moved-aside")
	err = removeMarked(swapped, func() {
		if err := os.Rename(swapped, movedAside); err != nil {
			t.Fatalf("rename aside: %v", err)
		}
		if err := os.WriteFile(swapped, []byte("precious"), 0o600); err != nil {
			t.Fatalf("write replacement: %v", err)
		}
	})
	var ue *UnsafeError
	if !errors.As(err, &ue) {
		t.Errorf("swapped before rmdir: %v, want UnsafeError", err)
	}
	if b, err := os.ReadFile(swapped); err != nil || string(b) != "precious" {
		t.Errorf("replacement file: %q %v", b, err)
	}
	_ = os.Remove(movedAside)

	// If removing a nested entry fails, the marker stays so retry still works.
	partial := filepath.Join(base, "partial")
	if h, err := Open(partial); err != nil {
		t.Fatal(err)
	} else {
		h.Close()
	}
	lockedDir := filepath.Join(partial, "locked")
	if err := os.Mkdir(lockedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lockedDir, "x"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(lockedDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o700) })
	if err := RemoveMarked(partial); err == nil {
		t.Error("partial failure unexpectedly succeeded")
	}
	if _, err := os.Lstat(filepath.Join(partial, MarkerFile)); err != nil {
		t.Errorf("marker missing after partial cleanup failure: %v", err)
	}
	if err := os.Chmod(lockedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := RemoveMarked(partial); err != nil {
		t.Errorf("retry after fixing permissions: %v", err)
	}
}

func TestWriteExecutable(t *testing.T) {
	h := openHome(t)
	first := []byte("#!/bin/sh\necho one\n")
	if err := h.WriteExecutable(OpenURLHelper, first); err != nil {
		t.Fatal(err)
	}
	p := h.Path(OpenURLHelper)
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o700 {
		t.Fatalf("%s: mode %v regular %v err %v", p, fi.Mode().Perm(), fi.Mode().IsRegular(), err)
	}
	if b, err := os.ReadFile(p); err != nil || !bytes.Equal(b, first) {
		t.Fatalf("content %q %v", b, err)
	}
	second := []byte("#!/bin/sh\necho two\n")
	if err := h.WriteExecutable(OpenURLHelper, second); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(p); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("replaced mode %v err %v", fi.Mode().Perm(), err)
	}
	if b, err := os.ReadFile(p); err != nil || !bytes.Equal(b, second) {
		t.Fatalf("replaced content %q %v", b, err)
	}
	// A symlink in the way is replaced, not followed.
	outside := filepath.Join(filepath.Dir(h.Dir), "outside")
	if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, h.Path("link")); err != nil {
		t.Fatal(err)
	}
	if err := h.WriteExecutable("link", second); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(h.Path("link")); err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o700 {
		t.Errorf("link replaced by %v %v", fi.Mode(), err)
	}
	if b, err := os.ReadFile(outside); err != nil || string(b) != "keep" {
		t.Errorf("followed the link: %q %v", b, err)
	}
	// No temporary files are left behind.
	ents, _ := os.ReadDir(h.Dir)
	for _, e := range ents {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("left %s", e.Name())
		}
	}
	// Without a folder nothing is written.
	missing, err := Look(filepath.Join(shortTemp(t), "missing"))
	if err != nil {
		t.Fatal(err)
	}
	if err := missing.WriteExecutable(OpenURLHelper, first); err == nil {
		t.Error("wrote into a missing folder")
	}
}

// CreateConfig never writes over a config.json that is there.
func TestCreateConfig(t *testing.T) {
	h := openHome(t)
	if err := h.CreateConfig(Config{Folders: []string{"/a"}}); err != nil {
		t.Fatal(err)
	}
	err := h.CreateConfig(Config{Folders: []string{"/b"}})
	if !errors.Is(err, os.ErrExist) {
		t.Errorf("second create: %v", err)
	}
	if c, _ := h.ReadConfig(); len(c.Folders) != 1 || c.Folders[0] != "/a" {
		t.Errorf("config %+v", c)
	}
	if fi, err := os.Stat(h.Path(ConfigFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v %v", fi, err)
	}
	// No temporary files are left.
	ents, _ := os.ReadDir(h.Dir)
	for _, e := range ents {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("left %s", e.Name())
		}
	}
}
