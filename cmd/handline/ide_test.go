package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/handline-sh/handline/internal/state"
)

// tarFile describes one entry of a test tarball.
type tarFile struct {
	name     string
	typeflag byte
	mode     int64
	body     []byte
	linkname string
}

func makeTarGz(t *testing.T, entries []tarFile) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, e := range entries {
		typ := e.typeflag
		if typ == 0 {
			typ = tar.TypeReg
		}
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		hdr := &tar.Header{
			Name:     e.name,
			Typeflag: typ,
			Mode:     mode,
			Size:     int64(len(e.body)),
			Linkname: e.linkname,
		}
		if typ != tar.TypeReg && typ != tar.TypeRegA {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if hdr.Size > 0 {
			if _, err := tw.Write(e.body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func testArchiveTop(t *testing.T, tag string) string {
	t.Helper()
	osName, arch, err := idePlatform(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("code-server-%s-%s-%s", strings.TrimPrefix(tag, "v"), osName, arch)
}

func codeServerTarball(t *testing.T, tag, script string) []byte {
	t.Helper()
	top := testArchiveTop(t, tag)
	return makeTarGz(t, []tarFile{
		{name: top + "/", typeflag: tar.TypeDir, mode: 0o755},
		{name: top + "/bin/", typeflag: tar.TypeDir, mode: 0o755},
		{name: top + "/bin/code-server", mode: 0o755, body: []byte(script)},
		{name: top + "/lib/", typeflag: tar.TypeDir, mode: 0o755},
		{name: top + "/lib/readme", mode: 0o644, body: []byte(tag + "\n")},
	})
}

type fakeIDEAsset struct {
	tag    string
	name   string
	body   []byte
	digest string
	size   *int64
	url    string
	status int
}

type fakeIDEServer struct {
	t          *testing.T
	srv        *httptest.Server
	mu         sync.Mutex
	releases   map[string]*fakeIDEAsset
	latest     string
	downloads  map[string]int
	assetCount int
	metaCount  int
	requests   []string
	lastUA     string
	lastAccept string
}

func newFakeIDEServer(t *testing.T) *fakeIDEServer {
	t.Helper()
	s := &fakeIDEServer{t: t, releases: map[string]*fakeIDEAsset{}, downloads: map[string]int{}}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *fakeIDEServer) addRelease(tag string, body []byte) *fakeIDEAsset {
	s.t.Helper()
	tag = "v" + strings.TrimPrefix(tag, "v")
	name, err := ideAssetName(tag, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		s.t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	a := &fakeIDEAsset{tag: tag, name: name, body: body, digest: "sha256:" + hex.EncodeToString(sum[:])}
	s.mu.Lock()
	s.releases[tag] = a
	s.latest = tag
	s.mu.Unlock()
	return a
}

func (s *fakeIDEServer) setLatest(tag string) {
	s.mu.Lock()
	s.latest = "v" + strings.TrimPrefix(tag, "v")
	s.mu.Unlock()
}

func (s *fakeIDEServer) installer() *ideInstaller {
	in := newIDEInstaller()
	in.apiBase = s.srv.URL
	in.allowHTTP = true
	return in
}

func (s *fakeIDEServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	const prefix = "/repos/coder/code-server/releases/"
	switch {
	case strings.HasPrefix(r.URL.Path, prefix):
		s.mu.Lock()
		s.requests = append(s.requests, r.URL.Path)
		s.lastUA = r.Header.Get("User-Agent")
		s.lastAccept = r.Header.Get("Accept")
		s.mu.Unlock()
		rest := strings.TrimPrefix(r.URL.Path, prefix)
		var tag string
		switch {
		case rest == "latest":
			s.mu.Lock()
			tag = s.latest
			s.mu.Unlock()
		case strings.HasPrefix(rest, "tags/"):
			tag = strings.TrimPrefix(rest, "tags/")
		default:
			http.NotFound(w, r)
			return
		}
		s.mu.Lock()
		a := s.releases[tag]
		s.metaCount++
		s.mu.Unlock()
		if a == nil {
			http.NotFound(w, r)
			return
		}
		assetURL := "http://" + r.Host + "/download/" + tag
		if a.url != "" {
			assetURL = a.url
		}
		size := int64(len(a.body))
		if a.size != nil {
			size = *a.size
		}
		body := map[string]any{
			"tag_name": a.tag,
			"assets": []map[string]any{{
				"name":                 a.name,
				"size":                 size,
				"digest":               a.digest,
				"browser_download_url": assetURL,
			}},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	case strings.HasPrefix(r.URL.Path, "/download/"):
		tag := strings.TrimPrefix(r.URL.Path, "/download/")
		s.mu.Lock()
		a := s.releases[tag]
		if a != nil {
			s.assetCount++
			s.downloads[tag]++
		}
		s.mu.Unlock()
		if a == nil {
			http.NotFound(w, r)
			return
		}
		if a.status != 0 {
			w.WriteHeader(a.status)
			return
		}
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(a.body)
	default:
		http.NotFound(w, r)
	}
}

func (s *fakeIDEServer) counts() (meta, assets int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.metaCount, s.assetCount
}

func (s *fakeIDEServer) downloadCount(tag string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.downloads["v"+strings.TrimPrefix(tag, "v")]
}

func (w *upWorld) withIDE(in *ideInstaller) {
	newSysEnv = func() *sysEnv {
		e := w.env()
		e.ide = func() *ideInstaller { return in }
		return e
	}
}

// clearTestPATH removes any real code-server from PATH for a test that
// expects it to be missing.
func (w *upWorld) clearTestPATH() {
	dir := filepath.Join(w.home, "empty-bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		w.t.Fatal(err)
	}
	w.t.Setenv("PATH", dir)
}

func openWorldHome(t *testing.T, w *upWorld) *state.Home {
	t.Helper()
	h, err := state.Open(w.state)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	return h
}

func idEDir(w *upWorld) string { return filepath.Join(w.state, state.IDEDir) }

func assertNoIDELeftovers(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		t.Fatal(err)
	}
	for _, e := range entries {
		switch {
		case strings.HasPrefix(e.Name(), ".install-"),
			strings.HasPrefix(e.Name(), ".download-"),
			strings.HasPrefix(e.Name(), ".current-"),
			strings.HasPrefix(e.Name(), ".old-"):
			t.Errorf("temporary entry left behind: %s", e.Name())
		}
	}
}

// ideCurrent reads ide/current's symlink target and resolves it.
func ideCurrent(t *testing.T, ide string) (linkTarget, resolved string) {
	t.Helper()
	linkTarget, err := os.Readlink(filepath.Join(ide, "current"))
	if err != nil {
		t.Fatalf("ide/current: %v", err)
	}
	resolved, err = filepath.EvalSymlinks(filepath.Join(ide, "current"))
	if err != nil {
		t.Fatalf("resolve ide/current: %v", err)
	}
	return linkTarget, resolved
}

func ideVersionAt(t *testing.T, release string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(release, ".version"))
	if err != nil {
		t.Fatalf("read .version: %v", err)
	}
	return string(b)
}

// writeTestManagedIDE makes a valid managed install in the release layout
// for tests that only need a working code-server binary.
func writeTestManagedIDE(t *testing.T, ide, relName, tag, script string) string {
	t.Helper()
	release := filepath.Join(ide, "releases", relName)
	binDir := filepath.Join(release, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ide, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(ide, "releases"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "code-server"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if tag != "" {
		if err := os.WriteFile(filepath.Join(release, ".version"), []byte(tag+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	current := filepath.Join(ide, "current")
	_ = os.RemoveAll(current)
	if err := os.Symlink(filepath.Join("releases", relName), current); err != nil {
		t.Fatal(err)
	}
	return release
}

func assertNoIDEReleases(t *testing.T, ide string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(ide, "releases"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		t.Fatal(err)
	}
	for _, e := range entries {
		t.Errorf("release left behind: %s", e.Name())
	}
}

func checkMaskedTree(t *testing.T, root string) {
	t.Helper()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return nil
		}
		if fi.Mode().Perm()&0o022 != 0 {
			t.Errorf("%s is writable by others: %v", p, fi.Mode().Perm())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestIDEInstallAndLookup(t *testing.T) {
	w := newUpWorld(t)
	w.tty = false
	srv := newFakeIDEServer(t)
	script := "#!/bin/sh\necho v4.151.0\n"
	srv.addRelease("v4.151.0", codeServerTarball(t, "v4.151.0", script))
	w.withIDE(srv.installer())

	s := w.start("ide", "install", "--yes")
	if s.wait() != 0 {
		t.Fatalf("ide install: %d\n%s", s.code, s.out)
	}
	out := s.out.String()
	for _, want := range []string{
		"Downloading code-server v4.151.0 (",
		"Verifying SHA-256…",
		"Extracting…",
		"Installed code-server v4.151.0.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	if meta, assets := srv.counts(); meta != 1 || assets != 1 {
		t.Errorf("requests: meta %d assets %d", meta, assets)
	}
	srv.mu.Lock()
	ua, accept := srv.lastUA, srv.lastAccept
	srv.mu.Unlock()
	if !strings.HasPrefix(ua, "handline/") {
		t.Errorf("User-Agent %q", ua)
	}
	if accept != "application/vnd.github+json" {
		t.Errorf("Accept %q", accept)
	}
	ide := idEDir(w)
	linkTarget, release := ideCurrent(t, ide)
	if filepath.IsAbs(linkTarget) || filepath.Clean(linkTarget) != filepath.Join("releases", filepath.Base(release)) {
		t.Errorf("ide/current = %q, want relative releases/%s", linkTarget, filepath.Base(release))
	}
	if !strings.HasPrefix(filepath.Base(release), "v4.151.0-") {
		t.Errorf("release folder %q is not versioned by tag", release)
	}
	verPath := filepath.Join(release, ".version")
	b, err := os.ReadFile(verPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "v4.151.0\n" {
		t.Errorf("version file %q", b)
	}
	if fi, err := os.Stat(verPath); err != nil || fi.Mode().Perm()&0o022 != 0 {
		t.Errorf("version file mode %v %v", fi, err)
	}
	if _, err := os.Lstat(filepath.Join(ide, "version")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("old ide/version exists: %v", err)
	}
	checkMaskedTree(t, idEDir(w))
	assertNoIDELeftovers(t, idEDir(w))

	h := openWorldHome(t, w)
	managed := filepath.Join(idEDir(w), "current", "bin", "code-server")
	if got, ok := managedCodeServer(h); !ok || got != managed {
		t.Fatalf("managedCodeServer = %q, %v", got, ok)
	}
	if b, err := os.ReadFile(managed); err != nil || string(b) != script {
		t.Errorf("installed script: %q %v", b, err)
	}

	// The managed install wins over one on PATH.
	fakePath := filepath.Join(w.home, "path-code-server")
	if err := os.WriteFile(fakePath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	c, err := newCodeServer(h, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	c.lookPath = func(string) (string, error) { return fakePath, nil }
	if got, ok := c.find(); !ok || got != managed {
		t.Errorf("find = %q, %v; want managed %q", got, ok, managed)
	}
	// config.json's codeServer still overrides the managed install.
	custom := filepath.Join(w.home, "custom-code-server")
	if err := os.WriteFile(custom, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	c2, err := newCodeServer(h, custom, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := c2.find(); !ok || got != custom {
		t.Errorf("configured find = %q, %v; want %q", got, ok, custom)
	}

	s = w.start("ide", "status")
	if s.wait() != 0 {
		t.Fatalf("ide status: %d\n%s", s.code, s.out)
	}
	sout := s.out.String()
	for _, want := range []string{"managed install", "version v4.151.0", "~/.handline/ide"} {
		if !strings.Contains(sout, want) {
			t.Errorf("status lacks %q:\n%s", want, sout)
		}
	}
}

func TestIDEInstallAlreadyInstalled(t *testing.T) {
	w := newUpWorld(t)
	w.tty = false
	srv := newFakeIDEServer(t)
	srv.addRelease("v4.151.0", codeServerTarball(t, "v4.151.0", "#!/bin/sh\n"))
	w.withIDE(srv.installer())
	if s := w.start("ide", "install", "--yes"); s.wait() != 0 {
		t.Fatalf("install: %d\n%s", s.code, s.out)
	}
	metaBefore, assetsBefore := srv.counts()

	s := w.start("ide", "install", "--yes")
	if s.wait() != 0 || !strings.Contains(s.out.String(), "code-server v4.151.0 is already installed.") {
		t.Errorf("second install: %d\n%s", s.code, s.out)
	}
	if meta, assets := srv.counts(); meta != metaBefore+1 || assets != assetsBefore {
		t.Errorf("re-downloaded: meta %d->%d assets %d->%d", metaBefore, meta, assetsBefore, assets)
	}

	// A tag without the leading v normalizes to the installed one too.
	s = w.start("ide", "install", "--version", "4.151.0", "--yes")
	if s.wait() != 0 || !strings.Contains(s.out.String(), "code-server v4.151.0 is already installed.") {
		t.Errorf("tagged install: %d\n%s", s.code, s.out)
	}
	srv.mu.Lock()
	reqs := append([]string{}, srv.requests...)
	srv.mu.Unlock()
	foundTag := false
	for _, r := range reqs {
		if r == "/repos/coder/code-server/releases/tags/v4.151.0" {
			foundTag = true
		}
	}
	if !foundTag {
		t.Errorf("requests: %v", reqs)
	}
	if _, assets := srv.counts(); assets != assetsBefore {
		t.Errorf("downloaded again: assets %d", assets)
	}
}

func TestIDEUpgradeSwapsCurrent(t *testing.T) {
	w := newUpWorld(t)
	w.tty = false
	srv := newFakeIDEServer(t)
	oldScript := "#!/bin/sh\necho old\n"
	newScript := "#!/bin/sh\necho new\n"
	srv.addRelease("v4.150.0", codeServerTarball(t, "v4.150.0", oldScript))
	w.withIDE(srv.installer())

	s := w.start("ide", "install", "--version", "4.150.0", "--yes")
	if s.wait() != 0 || !strings.Contains(s.out.String(), "Installed code-server v4.150.0.") {
		t.Fatalf("install old: %d\n%s", s.code, s.out)
	}
	ide := idEDir(w)
	oldTarget, oldRelease := ideCurrent(t, ide)
	curBin := filepath.Join(ide, "current", "bin", "code-server")
	if oldTarget != filepath.Join("releases", filepath.Base(oldRelease)) {
		t.Errorf("old current target %q", oldTarget)
	}
	if got := ideVersionAt(t, oldRelease); got != "v4.150.0\n" {
		t.Fatalf("old version %q", got)
	}
	if b, _ := os.ReadFile(curBin); string(b) != oldScript {
		t.Fatalf("old binary %q", b)
	}

	srv.addRelease("v4.151.0", codeServerTarball(t, "v4.151.0", newScript))
	s = w.start("ide", "upgrade", "--yes")
	if s.wait() != 0 || !strings.Contains(s.out.String(), "Installed code-server v4.151.0.") {
		t.Fatalf("upgrade: %d\n%s", s.code, s.out)
	}
	newTarget, newRelease := ideCurrent(t, ide)
	if newRelease == oldRelease || newTarget == oldTarget {
		t.Errorf("current did not change: %q -> %q", oldTarget, newTarget)
	}
	if newTarget != filepath.Join("releases", filepath.Base(newRelease)) {
		t.Errorf("new current target %q is not relative releases/...", newTarget)
	}
	if got := ideVersionAt(t, newRelease); got != "v4.151.0\n" {
		t.Errorf("new version %q", got)
	}
	if _, err := os.Stat(filepath.Join(newRelease, "bin", "code-server")); err != nil {
		t.Errorf("new binary not in release: %v", err)
	}
	if b, _ := os.ReadFile(curBin); string(b) != newScript {
		t.Errorf("new binary %q", b)
	}
	if _, err := os.Lstat(oldRelease); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("old release %s still exists: %v", oldRelease, err)
	}
	if got := srv.downloadCount("v4.150.0"); got != 1 {
		t.Errorf("old downloads %d", got)
	}
	if got := srv.downloadCount("v4.151.0"); got != 1 {
		t.Errorf("new downloads %d", got)
	}
	assertNoIDELeftovers(t, ide)
	entries, err := os.ReadDir(ide)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "current" && e.Name() != "releases" {
			t.Errorf("unexpected entry after upgrade: %s", e.Name())
		}
	}
	releases, err := os.ReadDir(filepath.Join(ide, "releases"))
	if err != nil {
		t.Fatal(err)
	}
	if len(releases) != 1 || releases[0].Name() != filepath.Base(newRelease) {
		t.Errorf("releases after upgrade: %v", releases)
	}

	// The new binary is the one found; old is gone.
	check, err := newCodeServer(openWorldHome(t, w), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	check.lookPath = func(string) (string, error) { return "", errors.New("not found") }
	if got, ok := check.find(); !ok || got != curBin {
		t.Errorf("find after upgrade = %q, %v", got, ok)
	}
}

func TestIDEDigestMismatchKeepsOldInstall(t *testing.T) {
	w := newUpWorld(t)
	w.tty = false
	srv := newFakeIDEServer(t)
	oldScript := "#!/bin/sh\necho old\n"
	srv.addRelease("v4.150.0", codeServerTarball(t, "v4.150.0", oldScript))
	w.withIDE(srv.installer())
	if s := w.start("ide", "install", "--yes"); s.wait() != 0 {
		t.Fatalf("install old: %d\n%s", s.code, s.out)
	}
	ide := idEDir(w)
	oldTarget, oldRelease := ideCurrent(t, ide)
	oldVer := ideVersionAt(t, oldRelease)
	bad := srv.addRelease("v4.151.0", codeServerTarball(t, "v4.151.0", "#!/bin/sh\necho new\n"))
	bad.digest = "sha256:" + strings.Repeat("0", 64)

	s := w.start("ide", "upgrade", "--yes")
	if s.wait() != 1 || !strings.Contains(s.out.String(), "SHA-256") {
		t.Errorf("upgrade with bad digest: %d\n%s", s.code, s.out)
	}
	newTarget, newRelease := ideCurrent(t, ide)
	if newTarget != oldTarget || newRelease != oldRelease {
		t.Errorf("current changed: %q -> %q", oldTarget, newTarget)
	}
	if got := ideVersionAt(t, newRelease); got != oldVer {
		t.Errorf("version changed to %q", got)
	}
	curBin := filepath.Join(ide, "current", "bin", "code-server")
	if b, _ := os.ReadFile(curBin); string(b) != oldScript {
		t.Errorf("binary changed to %q", b)
	}
	assertNoIDELeftovers(t, ide)

	// A fresh install with a bad digest leaves no current and no release.
	w2 := newUpWorld(t)
	w2.tty = false
	srv2 := newFakeIDEServer(t)
	bad2 := srv2.addRelease("v4.151.0", codeServerTarball(t, "v4.151.0", "#!/bin/sh\n"))
	bad2.digest = "sha256:" + strings.Repeat("a", 64)
	w2.withIDE(srv2.installer())
	s = w2.start("ide", "install", "--yes")
	if s.wait() != 1 || !strings.Contains(s.out.String(), "SHA-256") {
		t.Errorf("fresh bad digest: %d\n%s", s.code, s.out)
	}
	if _, err := os.Lstat(filepath.Join(idEDir(w2), "current")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("current exists after bad digest: %v", err)
	}
	assertNoIDEReleases(t, idEDir(w2))
	assertNoIDELeftovers(t, idEDir(w2))
}

func TestIDEFailedUpgradeLeavesCurrentUntouched(t *testing.T) {
	w := newUpWorld(t)
	w.tty = false
	srv := newFakeIDEServer(t)
	oldScript := "#!/bin/sh\necho old\n"
	srv.addRelease("v4.150.0", codeServerTarball(t, "v4.150.0", oldScript))
	w.withIDE(srv.installer())
	if s := w.start("ide", "install", "--yes"); s.wait() != 0 {
		t.Fatalf("install old: %d\n%s", s.code, s.out)
	}
	ide := idEDir(w)
	oldTarget, oldRelease := ideCurrent(t, ide)
	oldVer := ideVersionAt(t, oldRelease)
	oldBin, err := os.ReadFile(filepath.Join(oldRelease, "bin", "code-server"))
	if err != nil {
		t.Fatal(err)
	}

	top := testArchiveTop(t, "v4.151.0")
	bad := makeTarGz(t, []tarFile{
		{name: top + "/bin/code-server", mode: 0o755, body: []byte("#!/bin/sh\necho new\n")},
		{name: top + "/a/", typeflag: tar.TypeDir, mode: 0o755},
		{name: top + "/a/b", typeflag: tar.TypeSymlink, linkname: ".."},
		{name: top + "/a/b/file", mode: 0o644, body: []byte("x")},
	})
	srv.addRelease("v4.151.0", bad)
	s := w.start("ide", "upgrade", "--yes")
	if s.wait() != 1 || !strings.Contains(s.out.String(), "could not install code-server") {
		t.Fatalf("bad upgrade: %d\n%s", s.code, s.out)
	}
	newTarget, newRelease := ideCurrent(t, ide)
	if newTarget != oldTarget || newRelease != oldRelease {
		t.Errorf("current changed on failed upgrade: %q -> %q", oldTarget, newTarget)
	}
	if got := ideVersionAt(t, newRelease); got != oldVer {
		t.Errorf("version changed on failed upgrade: %q", got)
	}
	if got, err := os.ReadFile(filepath.Join(newRelease, "bin", "code-server")); err != nil || string(got) != string(oldBin) {
		t.Errorf("binary changed on failed upgrade: %q %v", got, err)
	}
	releases, err := os.ReadDir(filepath.Join(ide, "releases"))
	if err != nil {
		t.Fatal(err)
	}
	if len(releases) != 1 || releases[0].Name() != filepath.Base(oldRelease) {
		t.Errorf("releases after failed upgrade: %v", releases)
	}
	assertNoIDELeftovers(t, ide)
}

func TestIDEMissingOrBadDigestFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		digest string
	}{
		{"missing", ""},
		{"not sha256", "md5:" + strings.Repeat("a", 64)},
		{"short", "sha256:" + strings.Repeat("a", 63)},
		{"not hex", "sha256:" + strings.Repeat("z", 64)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newUpWorld(t)
			w.tty = false
			srv := newFakeIDEServer(t)
			a := srv.addRelease("v4.151.0", codeServerTarball(t, "v4.151.0", "#!/bin/sh\n"))
			a.digest = tc.digest
			w.withIDE(srv.installer())
			s := w.start("ide", "install", "--yes")
			if s.wait() != 1 {
				t.Fatalf("install: %d\n%s", s.code, s.out)
			}
			if !strings.Contains(s.out.String(), "digest") {
				t.Errorf("error does not mention digest:\n%s", s.out)
			}
			if meta, assets := srv.counts(); meta != 1 || assets != 0 {
				t.Errorf("requests: meta %d assets %d", meta, assets)
			}
			if _, err := os.Lstat(filepath.Join(idEDir(w), "current")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("current exists: %v", err)
			}
			if _, err := os.Lstat(w.state); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("made state folder on fetch failure: %v", err)
			}
		})
	}
}

func TestIDEExtractArchive(t *testing.T) {
	staging := filepath.Join(t.TempDir(), "staging")
	if err := os.Mkdir(staging, 0o700); err != nil {
		t.Fatal(err)
	}
	top := testArchiveTop(t, "v4.151.0")
	script := "#!/bin/sh\necho hi\n"
	entries := []tarFile{
		{name: top + "/", typeflag: tar.TypeDir, mode: 0o777},
		{name: top + "/bin/", typeflag: tar.TypeDir, mode: 0o777},
		{name: top + "/lib/", typeflag: tar.TypeDir, mode: 0o755},
		{name: top + "/lib/real", mode: 0o777, body: []byte(script)},
		{name: top + "/bin/code-server", typeflag: tar.TypeSymlink, linkname: "../lib/real"},
		{name: top + "/lib/hard", typeflag: tar.TypeLink, linkname: top + "/lib/real"},
	}
	if err := extractCodeServerArchive(context.Background(), bytes.NewReader(makeTarGz(t, entries)), staging); err != nil {
		t.Fatal(err)
	}
	if err := verifyIDEBinary(staging); err != nil {
		t.Fatal(err)
	}
	checkMaskedTree(t, staging)
	link := filepath.Join(staging, "bin", "code-server")
	fi, err := os.Lstat(link)
	if err != nil || fi.Mode()&fs.ModeSymlink == 0 {
		t.Errorf("bin/code-server is not a symlink: %v %v", fi, err)
	}
	evalStaging, err := filepath.EvalSymlinks(staging)
	if err != nil {
		t.Fatal(err)
	}
	if resolved, err := filepath.EvalSymlinks(link); err != nil || resolved != filepath.Join(evalStaging, "lib", "real") {
		t.Errorf("symlink resolves to %q, %v", resolved, err)
	}
	if b, err := os.ReadFile(link); err != nil || string(b) != script {
		t.Errorf("script %q %v", b, err)
	}
	realInfo, _ := os.Stat(filepath.Join(staging, "lib", "real"))
	hardInfo, _ := os.Stat(filepath.Join(staging, "lib", "hard"))
	if realInfo == nil || hardInfo == nil || !os.SameFile(realInfo, hardInfo) {
		t.Error("hardlink is not linked to its source")
	}
	for _, p := range []string{"bin", "lib"} {
		fi, err := os.Stat(filepath.Join(staging, p))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o755 {
			t.Errorf("%s mode %04o, want 0755", p, fi.Mode().Perm())
		}
	}
	fi, err = os.Stat(filepath.Join(staging, "lib", "real"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o755 {
		t.Errorf("real mode %04o, want 0755", fi.Mode().Perm())
	}
}

func TestIDEExtractRejectsMaliciousArchives(t *testing.T) {
	top := testArchiveTop(t, "v4.151.0")
	valid := tarFile{name: top + "/bin/code-server", mode: 0o755, body: []byte("#!/bin/sh\n")}
	cases := []struct {
		name    string
		entries []tarFile
		outside string
	}{
		{
			"dotdot",
			[]tarFile{valid, {name: "../escape.txt", mode: 0o644, body: []byte("x")}},
			"escape.txt",
		},
		{
			"nested dotdot",
			[]tarFile{valid, {name: top + "/../../escape.txt", mode: 0o644, body: []byte("x")}},
			"escape.txt",
		},
		{
			"absolute",
			[]tarFile{valid, {name: filepath.Join("/tmp", "handline-ide-abs-escape.txt"), mode: 0o644, body: []byte("x")}},
			"",
		},
		{
			"symlink absolute",
			[]tarFile{valid, {name: top + "/link", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"}},
			"",
		},
		{
			"symlink escape",
			[]tarFile{valid, {name: top + "/link", typeflag: tar.TypeSymlink, linkname: "../../escape.txt"}},
			"escape.txt",
		},
		{
			"symlink deep escape",
			[]tarFile{valid, {name: top + "/bin/link", typeflag: tar.TypeSymlink, linkname: "../../escape.txt"}},
			"escape.txt",
		},
		{
			"hardlink escape",
			[]tarFile{valid, {name: top + "/link", typeflag: tar.TypeLink, linkname: "../../escape.txt"}},
			"escape.txt",
		},
		{
			"hardlink absolute",
			[]tarFile{valid, {name: top + "/link", typeflag: tar.TypeLink, linkname: "/etc/passwd"}},
			"",
		},
		{
			"hardlink other top",
			[]tarFile{
				{name: "other/src", mode: 0o644, body: []byte("x")},
				{name: top + "/link", typeflag: tar.TypeLink, linkname: "other/src"},
			},
			"",
		},
		{
			"two top folders",
			[]tarFile{valid, {name: "other/file", mode: 0o644, body: []byte("x")}},
			"",
		},
		{
			"no top folder",
			[]tarFile{{name: "code-server", mode: 0o755, body: []byte("#!/bin/sh\n")}},
			"",
		},
		{
			"fifo",
			[]tarFile{valid, {name: top + "/pipe", typeflag: tar.TypeFifo, mode: 0o600}},
			"",
		},
		{
			"chained symlink parent",
			[]tarFile{
				valid,
				{name: top + "/a/", typeflag: tar.TypeDir, mode: 0o755},
				{name: top + "/a/b", typeflag: tar.TypeSymlink, linkname: ".."},
				{name: top + "/a/b/escape", typeflag: tar.TypeSymlink, linkname: ".."},
			},
			"escape",
		},
		{
			"file through symlink parent",
			[]tarFile{
				valid,
				{name: top + "/a/", typeflag: tar.TypeDir, mode: 0o755},
				{name: top + "/a/b", typeflag: tar.TypeSymlink, linkname: ".."},
				{name: top + "/a/b/file", mode: 0o644, body: []byte("x")},
			},
			"",
		},
		{
			"directory through symlink parent",
			[]tarFile{
				valid,
				{name: top + "/a/", typeflag: tar.TypeDir, mode: 0o755},
				{name: top + "/a/b", typeflag: tar.TypeSymlink, linkname: ".."},
				{name: top + "/a/b/sub/", typeflag: tar.TypeDir, mode: 0o755},
			},
			"",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			staging := filepath.Join(base, "staging")
			if err := os.Mkdir(staging, 0o700); err != nil {
				t.Fatal(err)
			}
			body := makeTarGz(t, tc.entries)
			err := extractCodeServerArchive(context.Background(), bytes.NewReader(body), staging)
			if err == nil {
				t.Fatal("extraction succeeded")
			}
			if tc.outside != "" {
				p := filepath.Join(base, tc.outside)
				if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("created %s outside staging: %v", p, err)
				}
			}
		})
	}
}

func TestIDEInstallRejectsMaliciousArchive(t *testing.T) {
	for _, tc := range []struct {
		name    string
		entries func(top string) []tarFile
	}{
		{
			"dotdot",
			func(top string) []tarFile {
				return []tarFile{
					{name: top + "/bin/code-server", mode: 0o755, body: []byte("#!/bin/sh\n")},
					{name: "../escape.txt", mode: 0o644, body: []byte("x")},
				}
			},
		},
		{
			"symlink escape",
			func(top string) []tarFile {
				return []tarFile{
					{name: top + "/bin/code-server", mode: 0o755, body: []byte("#!/bin/sh\n")},
					{name: top + "/link", typeflag: tar.TypeSymlink, linkname: "../../victim.txt"},
				}
			},
		},
		{
			"hardlink escape",
			func(top string) []tarFile {
				return []tarFile{
					{name: top + "/bin/code-server", mode: 0o755, body: []byte("#!/bin/sh\n")},
					{name: top + "/link", typeflag: tar.TypeLink, linkname: "../../victim.txt"},
				}
			},
		},
		{
			"chained symlink parent",
			func(top string) []tarFile {
				return []tarFile{
					{name: top + "/bin/code-server", mode: 0o755, body: []byte("#!/bin/sh\n")},
					{name: top + "/a/", typeflag: tar.TypeDir, mode: 0o755},
					{name: top + "/a/b", typeflag: tar.TypeSymlink, linkname: ".."},
					{name: top + "/a/b/file", mode: 0o644, body: []byte("x")},
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newUpWorld(t)
			w.tty = false
			srv := newFakeIDEServer(t)
			top := testArchiveTop(t, "v4.151.0")
			body := makeTarGz(t, tc.entries(top))
			srv.addRelease("v4.151.0", body)
			w.withIDE(srv.installer())
			s := w.start("ide", "install", "--yes")
			if s.wait() != 1 || !strings.Contains(s.out.String(), "could not install code-server") {
				t.Fatalf("install: %d\n%s", s.code, s.out)
			}
			if _, err := os.Lstat(filepath.Join(idEDir(w), "current")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("current exists: %v", err)
			}
			assertNoIDEReleases(t, idEDir(w))
			for _, p := range []string{
				filepath.Join(idEDir(w), "escape.txt"),
				filepath.Join(w.home, "victim.txt"),
			} {
				if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("created %s: %v", p, err)
				}
			}
			assertNoIDELeftovers(t, idEDir(w))
		})
	}
}

func TestIDEStatusStates(t *testing.T) {
	t.Run("missing does not make home", func(t *testing.T) {
		w := newUpWorld(t)
		w.tty = false
		empty := filepath.Join(w.home, "empty-bin")
		if err := os.Mkdir(empty, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", empty)
		for _, args := range [][]string{{"ide"}, {"ide", "status"}} {
			s := w.start(args...)
			if s.wait() != 0 || !strings.Contains(s.out.String(), "not installed") || !strings.Contains(s.out.String(), "handline ide install") {
				t.Errorf("%v: %d\n%s", args, s.code, s.out)
			}
			if _, err := os.Lstat(w.state); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("%v made %s", args, w.state)
			}
		}
	})

	t.Run("path", func(t *testing.T) {
		w := newUpWorld(t)
		w.tty = false
		binDir := filepath.Join(w.home, "custom-bin")
		if err := os.Mkdir(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		fake := filepath.Join(binDir, "code-server")
		if err := os.WriteFile(fake, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir)
		s := w.start("ide", "status")
		if s.wait() != 0 || !strings.Contains(s.out.String(), "PATH") || !strings.Contains(s.out.String(), "~/custom-bin/code-server") {
			t.Errorf("status: %d\n%s", s.code, s.out)
		}
		if _, err := os.Lstat(w.state); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("status made %s", w.state)
		}
	})

	t.Run("managed", func(t *testing.T) {
		w := newUpWorld(t)
		w.tty = false
		openWorldHome(t, w)
		writeTestManagedIDE(t, idEDir(w), "v4.151.0-test", "v4.151.0", "#!/bin/sh\n")
		empty := filepath.Join(w.home, "empty-bin")
		os.Mkdir(empty, 0o755)
		t.Setenv("PATH", empty)
		s := w.start("ide", "status")
		if s.wait() != 0 || !strings.Contains(s.out.String(), "managed install") || !strings.Contains(s.out.String(), "~/.handline/ide") || !strings.Contains(s.out.String(), "version v4.151.0") {
			t.Errorf("status: %d\n%s", s.code, s.out)
		}
	})

	t.Run("configured", func(t *testing.T) {
		w := newUpWorld(t)
		w.tty = false
		h := openWorldHome(t, w)
		custom := filepath.Join(w.home, "custom-code-server")
		if err := os.WriteFile(custom, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := h.WriteConfig(state.Config{CodeServer: custom}); err != nil {
			t.Fatal(err)
		}
		s := w.start("ide", "status")
		if s.wait() != 0 || !strings.Contains(s.out.String(), "config.json") || !strings.Contains(s.out.String(), "~/custom-code-server") {
			t.Errorf("status: %d\n%s", s.code, s.out)
		}
	})
}

func TestCodeServerManagedSecurity(t *testing.T) {
	w := newUpWorld(t)
	w.tty = false
	h := openWorldHome(t, w)
	fakePath := filepath.Join(w.home, "path-code-server")
	if err := os.WriteFile(fakePath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	c, err := newCodeServer(h, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	c.lookPath = func(string) (string, error) { return fakePath, nil }
	if got, ok := c.find(); !ok || got != fakePath {
		t.Fatalf("PATH fallback = %q, %v", got, ok)
	}

	ide := idEDir(w)
	release := writeTestManagedIDE(t, ide, "v4.150.0-test", "v4.150.0", "#!/bin/sh\n")
	managed := filepath.Join(ide, "current", "bin", "code-server")
	releaseBin := filepath.Join(release, "bin", "code-server")

	// A world-writable ide folder is ignored.
	if err := os.Chmod(ide, 0o777); err != nil {
		t.Fatal(err)
	}
	if got, ok := c.find(); !ok || got != fakePath {
		t.Errorf("world-writable ide used: %q, %v", got, ok)
	}
	if err := os.Chmod(ide, 0o700); err != nil {
		t.Fatal(err)
	}
	if got, ok := c.find(); !ok || got != managed {
		t.Errorf("safe managed install = %q, %v", got, ok)
	}

	// A non-executable binary is ignored.
	if err := os.Chmod(managed, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, ok := c.find(); !ok || got != fakePath {
		t.Errorf("non-executable managed binary used: %q, %v", got, ok)
	}
	if err := os.Chmod(managed, 0o755); err != nil {
		t.Fatal(err)
	}

	// current must be a symlink; a plain folder is ignored.
	current := filepath.Join(ide, "current")
	if err := os.Remove(current); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(current, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(current, "bin", "code-server"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, ok := c.find(); !ok || got != fakePath {
		t.Errorf("non-symlink current used: %q, %v", got, ok)
	}
	if err := os.RemoveAll(current); err != nil {
		t.Fatal(err)
	}

	// current must resolve strictly inside ide/.
	outside := filepath.Join(w.home, "other-ide")
	if err := os.MkdirAll(filepath.Join(outside, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "bin", "code-server"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "other-ide"), current); err != nil {
		t.Fatal(err)
	}
	if got, ok := c.find(); !ok || got != fakePath {
		t.Errorf("current escaping ide used: %q, %v", got, ok)
	}
	if err := os.Remove(current); err != nil {
		t.Fatal(err)
	}

	// Re-link current to the real release, then point its binary outside.
	if err := os.Symlink(filepath.Join("releases", filepath.Base(release)), current); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(releaseBin); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "bin", "code-server"), releaseBin); err != nil {
		t.Fatal(err)
	}
	if got, ok := c.find(); !ok || got != fakePath {
		t.Errorf("binary escaping ide used: %q, %v", got, ok)
	}
	if err := os.Remove(releaseBin); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(releaseBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// An ide symlink is ignored.
	if err := os.RemoveAll(ide); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, ide); err != nil {
		t.Fatal(err)
	}
	if got, ok := c.find(); !ok || got != fakePath {
		t.Errorf("symlinked ide used: %q, %v", got, ok)
	}
}

func TestIDEInstallPrompt(t *testing.T) {
	t.Run("yes installs", func(t *testing.T) {
		w := newUpWorld(t)
		w.tty = true
		srv := newFakeIDEServer(t)
		srv.addRelease("v4.151.0", codeServerTarball(t, "v4.151.0", "#!/bin/sh\n"))
		w.withIDE(srv.installer())
		s := w.start("ide", "install")
		s.waitText("Install code-server v4.151.0 (")
		s.waitText("~/.handline/ide? [Y/n] ")
		if _, err := os.Lstat(w.state); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("prompt made %s", w.state)
		}
		s.typeLine("y")
		if s.wait() != 0 || !strings.Contains(s.out.String(), "Installed code-server v4.151.0.") {
			t.Fatalf("install: %d\n%s", s.code, s.out)
		}
		if _, err := os.Stat(filepath.Join(idEDir(w), "current", "bin", "code-server")); err != nil {
			t.Errorf("not installed: %v", err)
		}
		if _, assets := srv.counts(); assets != 1 {
			t.Errorf("assets %d", assets)
		}
	})

	t.Run("no cancels", func(t *testing.T) {
		w := newUpWorld(t)
		w.tty = true
		srv := newFakeIDEServer(t)
		srv.addRelease("v4.151.0", codeServerTarball(t, "v4.151.0", "#!/bin/sh\n"))
		w.withIDE(srv.installer())
		s := w.start("ide", "install")
		s.waitText("Install code-server v4.151.0 (")
		s.typeLine("n")
		if s.wait() != 0 {
			t.Fatalf("install declined: %d\n%s", s.code, s.out)
		}
		if _, assets := srv.counts(); assets != 0 {
			t.Errorf("downloaded after no: %d", assets)
		}
		if _, err := os.Lstat(w.state); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("no made %s", w.state)
		}
	})

	t.Run("ctrl-c", func(t *testing.T) {
		w := newUpWorld(t)
		w.tty = true
		srv := newFakeIDEServer(t)
		srv.addRelease("v4.151.0", codeServerTarball(t, "v4.151.0", "#!/bin/sh\n"))
		w.withIDE(srv.installer())
		s := w.start("ide", "install")
		s.waitText("Install code-server v4.151.0 (")
		w.ctrlC()
		if s.wait() != 130 {
			t.Fatalf("interrupted: %d\n%s", s.code, s.out)
		}
		if _, err := os.Lstat(w.state); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("interrupt made %s", w.state)
		}
	})
}

func TestUpOffersIDEDuringSetup(t *testing.T) {
	w := newUpWorld(t)
	w.tty = true
	w.clearTestPATH()
	srv := newFakeIDEServer(t)
	srv.addRelease("v4.151.0", codeServerTarball(t, "v4.151.0", "#!/bin/sh\n"))
	w.withIDE(srv.installer())
	s := w.start("up")
	s.waitText("Folders: ")
	s.typeLine("")
	s.waitText("code-server is not installed (needed for the VS Code IDE; Files and Terminal work without it).")
	s.waitText("Install code-server v4.151.0 (")
	s.waitText("~/.handline/ide? [Y/n] ")
	s.typeLine("y")
	s.waitText("Waiting for it to ask")
	w.ctrlC()
	if s.wait() != 0 {
		t.Fatalf("up: %d\n%s", s.code, s.out)
	}
	out := s.out.String()
	if !strings.Contains(out, "Installed code-server v4.151.0.") || !strings.Contains(out, "Service:    running") {
		t.Errorf("up said:\n%s", out)
	}
	_, release := ideCurrent(t, idEDir(w))
	if got := ideVersionAt(t, release); got != "v4.151.0\n" {
		t.Errorf("version file: %q", got)
	}
	if meta, assets := srv.counts(); meta < 1 || assets != 1 {
		t.Errorf("requests: meta %d assets %d", meta, assets)
	}
}

func TestUpDeclinesIDE(t *testing.T) {
	w := newUpWorld(t)
	w.tty = true
	w.clearTestPATH()
	srv := newFakeIDEServer(t)
	srv.addRelease("v4.151.0", codeServerTarball(t, "v4.151.0", "#!/bin/sh\n"))
	w.withIDE(srv.installer())
	s := w.start("up")
	s.waitText("Folders: ")
	s.typeLine("")
	s.waitText("Install code-server v4.151.0 (")
	s.typeLine("n")
	s.waitText("Waiting for it to ask")
	w.ctrlC()
	if s.wait() != 0 {
		t.Fatalf("up: %d\n%s", s.code, s.out)
	}
	if strings.Contains(s.out.String(), "Installed code-server") {
		t.Errorf("installed after no:\n%s", s.out)
	}
	if _, assets := srv.counts(); assets != 0 {
		t.Errorf("downloaded after no: %d", assets)
	}
	if _, err := os.Lstat(filepath.Join(idEDir(w), "current")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("current exists: %v", err)
	}
	assertNoIDEReleases(t, idEDir(w))
}

func TestUpIDEGetFetchFailureIsOnlyANote(t *testing.T) {
	w := newUpWorld(t)
	w.tty = true
	w.clearTestPATH()
	srv := newFakeIDEServer(t) // no release: metadata lookup fails
	w.withIDE(srv.installer())
	s := w.start("up")
	s.waitText("Folders: ")
	s.typeLine("")
	s.waitText("code-server is not installed; install it later with 'handline ide install'.")
	s.waitText("Waiting for it to ask")
	w.ctrlC()
	if s.wait() != 0 {
		t.Fatalf("up: %d\n%s", s.code, s.out)
	}
	if strings.Contains(s.out.String(), "[Y/n]") && strings.Contains(s.out.String(), "Install code-server") {
		t.Errorf("prompted after fetch failure:\n%s", s.out)
	}
}

func TestUpNeverFetchesIDEWhenNotInteractiveOrPresent(t *testing.T) {
	t.Run("yes", func(t *testing.T) {
		w := newUpWorld(t)
		w.tty = true
		w.clearTestPATH()
		srv := newFakeIDEServer(t)
		srv.addRelease("v4.151.0", codeServerTarball(t, "v4.151.0", "#!/bin/sh\n"))
		w.withIDE(srv.installer())
		s := w.start("up", "--yes")
		if s.wait() != 0 {
			t.Fatalf("up --yes: %d\n%s", s.code, s.out)
		}
		if meta, assets := srv.counts(); meta != 0 || assets != 0 {
			t.Errorf("talked to GitHub with --yes: meta %d assets %d", meta, assets)
		}
		if strings.Contains(s.out.String(), "Install code-server") || strings.Contains(s.out.String(), "install it later with") {
			t.Errorf("offered IDE with --yes:\n%s", s.out)
		}
	})

	t.Run("no tty", func(t *testing.T) {
		w := newUpWorld(t)
		w.tty = false
		w.clearTestPATH()
		srv := newFakeIDEServer(t)
		srv.addRelease("v4.151.0", codeServerTarball(t, "v4.151.0", "#!/bin/sh\n"))
		w.withIDE(srv.installer())
		s := w.start("up")
		if s.wait() != 0 {
			t.Fatalf("up: %d\n%s", s.code, s.out)
		}
		if meta, assets := srv.counts(); meta != 0 || assets != 0 {
			t.Errorf("talked to GitHub without a tty: meta %d assets %d", meta, assets)
		}
	})

	t.Run("already installed", func(t *testing.T) {
		w := newUpWorld(t)
		w.tty = true
		w.clearTestPATH()
		openWorldHome(t, w)
		writeTestManagedIDE(t, idEDir(w), "v4.151.0-test", "v4.151.0", "#!/bin/sh\n")
		srv := newFakeIDEServer(t)
		srv.addRelease("v4.151.0", codeServerTarball(t, "v4.151.0", "#!/bin/sh\n"))
		w.withIDE(srv.installer())
		s := w.start("up")
		s.waitText("Folders: ")
		s.typeLine("")
		s.waitText("Waiting for it to ask")
		w.ctrlC()
		if s.wait() != 0 {
			t.Fatalf("up: %d\n%s", s.code, s.out)
		}
		if meta, assets := srv.counts(); meta != 0 || assets != 0 {
			t.Errorf("talked to GitHub with code-server present: meta %d assets %d", meta, assets)
		}
		if strings.Contains(s.out.String(), "code-server is not installed") || strings.Contains(s.out.String(), "Install code-server") {
			t.Errorf("offered IDE already present:\n%s", s.out)
		}
	})
}

func TestIDEFetchValidation(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
		ok   bool
	}{
		{"4.151.0", "v4.151.0", true},
		{"v4.151.0", "v4.151.0", true},
		{"v4.151.0-rc.1", "v4.151.0-rc.1", true},
		{"", "", false},
		{"../escape", "", false},
		{"v4/5", "", false},
		{"v4..5", "", false},
		{"v4 5", "", false},
	} {
		got, err := normalizeIDETag(tc.in)
		if tc.ok && (err != nil || got != tc.want) {
			t.Errorf("normalizeIDETag(%q) = %q, %v", tc.in, got, err)
		}
		if !tc.ok && err == nil {
			t.Errorf("normalizeIDETag(%q) = %q, want error", tc.in, got)
		}
	}

	in := newIDEInstaller()
	in.goos, in.goarch = "windows", "amd64"
	if _, err := fetchRelease(context.Background(), in, ""); err == nil || !strings.Contains(err.Error(), "windows") {
		t.Errorf("unsupported OS: %v", err)
	}

	if err := checkSecureURL("http://example.com/x", false); err == nil {
		t.Error("http allowed without allowHTTP")
	}
	if err := checkSecureURL("http://example.com/x", true); err != nil {
		t.Errorf("http refused with allowHTTP: %v", err)
	}
	if err := checkSecureURL("https://example.com/x", false); err != nil {
		t.Errorf("https refused: %v", err)
	}
}

func TestIDEInstallCancelRemovesTempFiles(t *testing.T) {
	w := newUpWorld(t)
	h := openWorldHome(t, w)
	body := []byte("not really a tarball")
	sum := sha256.Sum256(body)
	started := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/releases/latest"):
			name, err := ideAssetName("v4.151.0", runtime.GOOS, runtime.GOARCH)
			if err != nil {
				t.Error(err)
				http.Error(rw, "bad", 500)
				return
			}
			_ = json.NewEncoder(rw).Encode(map[string]any{
				"tag_name": "v4.151.0",
				"assets": []map[string]any{{
					"name":                 name,
					"size":                 len(body),
					"digest":               "sha256:" + hex.EncodeToString(sum[:]),
					"browser_download_url": "http://" + r.Host + "/download",
				}},
			})
		case r.URL.Path == "/download":
			once.Do(func() { close(started) })
			<-r.Context().Done()
		default:
			http.NotFound(rw, r)
		}
	}))
	t.Cleanup(srv.Close)
	in := newIDEInstaller()
	in.apiBase = srv.URL
	in.allowHTTP = true
	rel, err := fetchRelease(context.Background(), in, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- installRelease(ctx, h, in, rel, io.Discard)
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("download did not start")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("install succeeded after cancel")
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("error %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("install did not stop after cancel")
	}
	assertNoIDELeftovers(t, idEDir(w))
	if _, err := os.Lstat(filepath.Join(idEDir(w), "current")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("current exists after cancel: %v", err)
	}
	assertNoIDEReleases(t, idEDir(w))
}

func TestIDEInstallLocked(t *testing.T) {
	w := newUpWorld(t)
	w.tty = false
	srv := newFakeIDEServer(t)
	srv.addRelease("v4.150.0", codeServerTarball(t, "v4.150.0", "#!/bin/sh\necho old\n"))
	w.withIDE(srv.installer())
	if s := w.start("ide", "install", "--yes"); s.wait() != 0 {
		t.Fatalf("install old: %d\n%s", s.code, s.out)
	}
	h := openWorldHome(t, w)
	ide := idEDir(w)
	oldTarget, oldRelease := ideCurrent(t, ide)
	oldVer := ideVersionAt(t, oldRelease)

	srv.addRelease("v4.151.0", codeServerTarball(t, "v4.151.0", "#!/bin/sh\necho new\n"))
	rel, err := fetchRelease(context.Background(), srv.installer(), "")
	if err != nil {
		t.Fatal(err)
	}
	unlock, ok, err := h.Lock(state.IDELock)
	if err != nil || !ok {
		t.Fatalf("lock: %v %v", ok, err)
	}
	err = installRelease(context.Background(), h, srv.installer(), rel, io.Discard)
	unlock()
	if err == nil || !strings.Contains(err.Error(), "already in progress") {
		t.Fatalf("installRelease with lock held = %v", err)
	}
	newTarget, newRelease := ideCurrent(t, ide)
	if newTarget != oldTarget || newRelease != oldRelease {
		t.Errorf("current changed while locked: %q -> %q", oldTarget, newTarget)
	}
	if got := ideVersionAt(t, newRelease); got != oldVer {
		t.Errorf("version changed while locked: %q", got)
	}
	if got := srv.downloadCount("v4.151.0"); got != 0 {
		t.Errorf("downloaded while locked: %d", got)
	}
	releases, err := os.ReadDir(filepath.Join(ide, "releases"))
	if err != nil {
		t.Fatal(err)
	}
	if len(releases) != 1 || releases[0].Name() != filepath.Base(oldRelease) {
		t.Errorf("releases after locked install: %v", releases)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestIDEHTTPClientSafety(t *testing.T) {
	in := newIDEInstaller()
	tr, ok := in.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("default client transport = %T, want *http.Transport", in.client.Transport)
	}
	if tr.DialContext == nil {
		t.Error("DialContext is nil")
	}
	if tr.TLSHandshakeTimeout != 15*time.Second {
		t.Errorf("TLSHandshakeTimeout = %v", tr.TLSHandshakeTimeout)
	}
	if tr.ResponseHeaderTimeout != 30*time.Second {
		t.Errorf("ResponseHeaderTimeout = %v", tr.ResponseHeaderTimeout)
	}
	if in.client.CheckRedirect == nil {
		t.Error("CheckRedirect is nil")
	}
	if in.client == http.DefaultClient {
		t.Error("newIDEInstaller uses http.DefaultClient")
	}
	req, err := http.NewRequest(http.MethodGet, "http://insecure.example.com/file", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := in.client.CheckRedirect(req, []*http.Request{{}}); err == nil {
		t.Error("default client allowed HTTP redirect")
	}
}

func TestIDERedirectDowngradeRefused(t *testing.T) {
	makeResp := func(req *http.Request, code int, location string) *http.Response {
		h := http.Header{}
		if location != "" {
			h.Set("Location", location)
		}
		return &http.Response{
			StatusCode: code,
			Status:     fmt.Sprintf("%d %s", code, http.StatusText(code)),
			Header:     h,
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    req,
		}
	}
	for _, tc := range []struct {
		name      string
		allowHTTP bool
		location  string
		wantErr   bool
	}{
		{"https to http downgrade", false, "http://insecure.example.com/file", true},
		{"https to https allowed", false, "https://cdn.example.com/file", false},
		{"http allowed when allowHTTP", true, "http://insecure.example.com/file", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests []string
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests = append(requests, req.URL.String())
				if len(requests) == 1 {
					return makeResp(req, http.StatusFound, tc.location), nil
				}
				return makeResp(req, http.StatusOK, ""), nil
			})
			custom := &http.Client{Transport: rt}
			in := newIDEInstaller()
			in.allowHTTP = tc.allowHTTP
			in.client = custom
			req, err := http.NewRequest(http.MethodGet, "https://secure.example.com/start", nil)
			if err != nil {
				t.Fatal(err)
			}
			res, err := in.httpClient().Do(req)
			if err == nil {
				io.Copy(io.Discard, res.Body)
				res.Body.Close()
			}
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "not https") {
					t.Fatalf("Do error = %v, want not https", err)
				}
				if len(requests) != 1 {
					t.Errorf("followed downgrade: %v", requests)
				}
			} else {
				if err != nil {
					t.Fatalf("Do: %v", err)
				}
				if len(requests) != 2 {
					t.Errorf("requests = %v", requests)
				}
			}
			if custom.CheckRedirect != nil {
				t.Error("test client was modified")
			}
			if http.DefaultClient.CheckRedirect != nil {
				t.Error("http.DefaultClient was modified")
			}
		})
	}
}

func TestUpOfferIDECancelReturns130(t *testing.T) {
	t.Run("during metadata fetch", func(t *testing.T) {
		w := newUpWorld(t)
		w.tty = true
		w.clearTestPATH()
		started := make(chan struct{})
		var once sync.Once
		srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/releases/latest") {
				once.Do(func() { close(started) })
				<-r.Context().Done()
				return
			}
			http.NotFound(rw, r)
		}))
		t.Cleanup(srv.Close)
		in := newIDEInstaller()
		in.apiBase = srv.URL
		in.allowHTTP = true
		w.withIDE(in)
		s := w.start("up")
		s.waitText("Folders: ")
		s.typeLine("")
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("metadata fetch did not start")
		}
		w.ctrlC()
		if code := s.wait(); code != 130 {
			t.Fatalf("up exit = %d, want 130\n%s", code, s.out)
		}
		out := s.out.String()
		if !strings.Contains(out, "Stopped. Nothing was installed.") {
			t.Errorf("no stopped message:\n%s", out)
		}
		if strings.Contains(out, "Waiting for it to ask") || strings.Contains(out, "Service:") {
			t.Errorf("continued after Ctrl-C:\n%s", out)
		}
		if a := w.svc.Actions(); a != "" {
			t.Errorf("services touched after Ctrl-C: %q", a)
		}
	})

	t.Run("during download", func(t *testing.T) {
		w := newUpWorld(t)
		w.tty = true
		w.clearTestPATH()
		body := []byte("not really a tarball")
		sum := sha256.Sum256(body)
		started := make(chan struct{})
		var once sync.Once
		srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/releases/latest"):
				name, err := ideAssetName("v4.151.0", runtime.GOOS, runtime.GOARCH)
				if err != nil {
					t.Error(err)
					http.Error(rw, "bad", 500)
					return
				}
				_ = json.NewEncoder(rw).Encode(map[string]any{
					"tag_name": "v4.151.0",
					"assets": []map[string]any{{
						"name":                 name,
						"size":                 len(body),
						"digest":               "sha256:" + hex.EncodeToString(sum[:]),
						"browser_download_url": "http://" + r.Host + "/download",
					}},
				})
			case r.URL.Path == "/download":
				once.Do(func() { close(started) })
				<-r.Context().Done()
			default:
				http.NotFound(rw, r)
			}
		}))
		t.Cleanup(srv.Close)
		in := newIDEInstaller()
		in.apiBase = srv.URL
		in.allowHTTP = true
		w.withIDE(in)
		s := w.start("up")
		s.waitText("Folders: ")
		s.typeLine("")
		s.waitText("Install code-server v4.151.0 (")
		s.typeLine("y")
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("download did not start")
		}
		w.ctrlC()
		if code := s.wait(); code != 130 {
			t.Fatalf("up exit = %d, want 130\n%s", code, s.out)
		}
		out := s.out.String()
		if !strings.Contains(out, "Stopped. Nothing was installed.") {
			t.Errorf("no stopped message:\n%s", out)
		}
		if strings.Contains(out, "Waiting for it to ask") || strings.Contains(out, "Service:") {
			t.Errorf("continued after Ctrl-C:\n%s", out)
		}
		if a := w.svc.Actions(); a != "" {
			t.Errorf("services touched after Ctrl-C: %q", a)
		}
		if _, err := os.Lstat(filepath.Join(idEDir(w), "current")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("current exists after Ctrl-C: %v", err)
		}
		assertNoIDELeftovers(t, idEDir(w))
		assertNoIDEReleases(t, idEDir(w))
	})
}

func TestUpMissingConfiguredCodeServerNotOffersIDE(t *testing.T) {
	w := newUpWorld(t)
	w.tty = true
	w.clearTestPATH()
	srv := newFakeIDEServer(t)
	srv.addRelease("v4.151.0", codeServerTarball(t, "v4.151.0", "#!/bin/sh\n"))
	w.withIDE(srv.installer())
	h := openWorldHome(t, w)
	missing := filepath.Join(w.home, "missing-code-server")
	if err := h.WriteConfig(state.Config{CodeServer: missing}); err != nil {
		t.Fatal(err)
	}
	s := w.start("up")
	s.waitText("Waiting for it to ask")
	out := s.out.String()
	if !strings.Contains(out, "config.json") || !strings.Contains(out, "codeServer") {
		t.Errorf("no config.json note:\n%s", out)
	}
	if strings.Contains(out, "Install code-server") || strings.Contains(out, "[Y/n]") {
		t.Errorf("offered managed install with codeServer set:\n%s", out)
	}
	if meta, assets := srv.counts(); meta != 0 || assets != 0 {
		t.Errorf("contacted GitHub: meta %d assets %d", meta, assets)
	}
	w.ctrlC()
	if code := s.wait(); code != 0 {
		t.Fatalf("up: %d\n%s", code, s.out)
	}
}

func TestIDEInstallNotesConfigCodeServerOverride(t *testing.T) {
	w := newUpWorld(t)
	w.tty = false
	h := openWorldHome(t, w)
	custom := filepath.Join(w.home, "custom-code-server")
	if err := os.WriteFile(custom, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := h.WriteConfig(state.Config{CodeServer: custom}); err != nil {
		t.Fatal(err)
	}
	srv := newFakeIDEServer(t)
	srv.addRelease("v4.151.0", codeServerTarball(t, "v4.151.0", "#!/bin/sh\n"))
	w.withIDE(srv.installer())
	s := w.start("ide", "install", "--yes")
	if s.wait() != 0 {
		t.Fatalf("install: %d\n%s", s.code, s.out)
	}
	out := s.out.String()
	if !strings.Contains(out, "config.json sets codeServer") || !strings.Contains(out, "~/.handline/ide") {
		t.Errorf("no override note:\n%s", out)
	}
}
