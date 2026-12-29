package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/handline-sh/handline/internal/state"
)

const (
	// ideFetchTimeout bounds the release lookup offered during `handline up`.
	ideFetchTimeout = 10 * time.Second
	// ideMetadataTimeout bounds a standalone `handline ide install/upgrade`
	// release lookup.
	ideMetadataTimeout = 30 * time.Second
	// ideDialTimeout, ideTLSHandshakeTimeout, ideResponseHeaderTimeout and
	// ideDownloadStallTimeout keep a broken or stalled connection from
	// holding a lookup or download forever.
	ideDialTimeout           = 15 * time.Second
	ideTLSHandshakeTimeout   = 15 * time.Second
	ideResponseHeaderTimeout = 30 * time.Second
	ideDownloadStallTimeout  = 30 * time.Second
	// Most code-server tarballs are around 200 MB; the limits protect
	// against a malformed or hostile archive.
	maxIDEDownload = int64(2) << 30
	maxIDEBytes    = int64(2) << 30
	maxIDEEntries  = 100000
	maxIDEMetadata = 4 << 20
)

// ideInstaller fetches code-server release metadata and tarballs from
// GitHub Releases, verifies their SHA-256, and installs them under
// HANDLINE_HOME/ide. Its fields are overridable for tests.
type ideInstaller struct {
	repo      string // owner/name on GitHub
	goos      string
	goarch    string
	apiBase   string // e.g. https://api.github.com
	client    *http.Client
	allowHTTP bool // tests only: permit http:// URLs
}

func newIDEInstaller() *ideInstaller {
	in := &ideInstaller{
		repo:    "coder/code-server",
		goos:    runtime.GOOS,
		goarch:  runtime.GOARCH,
		apiBase: "https://api.github.com",
	}
	in.client = in.newHTTPClient()
	return in
}

func (in *ideInstaller) repoName() string {
	if in.repo == "" {
		return "coder/code-server"
	}
	return in.repo
}

func (in *ideInstaller) apiBaseURL() string {
	if in.apiBase == "" {
		return "https://api.github.com"
	}
	return strings.TrimRight(in.apiBase, "/")
}

// newHTTPClient is a dedicated client with connection and response-header
// timeouts and a redirect guard that refuses redirects leaving HTTPS.
func (in *ideInstaller) newHTTPClient() *http.Client {
	dialer := &net.Dialer{Timeout: ideDialTimeout, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   ideTLSHandshakeTimeout,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: ideResponseHeaderTimeout,
	}
	return &http.Client{Transport: tr, CheckRedirect: in.checkRedirect}
}

func (in *ideInstaller) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return checkSecureURL(req.URL.String(), in.allowHTTP)
}

// httpClient returns a client that enforces the HTTPS redirect rule even
// when a test supplied a client of its own, without modifying that client
// (or http.DefaultClient).
func (in *ideInstaller) httpClient() *http.Client {
	if in.client == nil {
		return in.newHTTPClient()
	}
	base := in.client
	prev := base.CheckRedirect
	return &http.Client{
		Transport: base.Transport,
		Jar:       base.Jar,
		Timeout:   base.Timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if err := in.checkRedirect(req, via); err != nil {
				return err
			}
			if prev != nil {
				return prev(req, via)
			}
			return nil
		},
	}
}

// ideRelease is the release asset chosen for this computer.
type ideRelease struct {
	Tag    string // normalized, with a leading v
	Size   int64
	Digest string // sha256:<64 hex>
	URL    string // browser_download_url
	Asset  string
}

type githubRelease struct {
	TagName string `json:"tag_name"`
	Assets  []struct {
		Name               string `json:"name"`
		Size               int64  `json:"size"`
		Digest             string `json:"digest"`
		BrowserDownloadURL string `json:"browser_download_url"`
	} `json:"assets"`
}

// normalizeIDETag makes a release tag have a leading v and checks that it
// is safe to put into a URL and a file name.
func normalizeIDETag(tag string) (string, error) {
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return "", errors.New("code-server version is empty")
	}
	if !strings.HasPrefix(tag, "v") {
		tag = "v" + tag
	}
	if strings.Contains(tag, "..") {
		return "", fmt.Errorf("invalid code-server version %q", tag)
	}
	for _, r := range tag {
		switch {
		case r >= '0' && r <= '9', r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z':
		case r == '.', r == '_', r == '-':
		default:
			return "", fmt.Errorf("invalid code-server version %q", tag)
		}
	}
	return tag, nil
}

func idePlatform(goos, goarch string) (string, string, error) {
	if goos == "" {
		goos = runtime.GOOS
	}
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	osName := map[string]string{"darwin": "macos", "linux": "linux"}[goos]
	if osName == "" {
		return "", "", fmt.Errorf("code-server has no standalone build for %s", goos)
	}
	archName := map[string]string{"arm64": "arm64", "amd64": "amd64"}[goarch]
	if archName == "" {
		return "", "", fmt.Errorf("code-server has no standalone build for %s/%s", goos, goarch)
	}
	return osName, archName, nil
}

func ideAssetName(tag, goos, goarch string) (string, error) {
	tag, err := normalizeIDETag(tag)
	if err != nil {
		return "", err
	}
	osName, archName, err := idePlatform(goos, goarch)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("code-server-%s-%s-%s.tar.gz", strings.TrimPrefix(tag, "v"), osName, archName), nil
}

func parseSHA256Digest(s string) ([]byte, error) {
	rest, ok := strings.CutPrefix(s, "sha256:")
	if !ok {
		return nil, errors.New("release does not publish a SHA-256 digest (sha256:<hex>)")
	}
	if len(rest) != 64 {
		return nil, errors.New("release SHA-256 digest is not 64 hex digits")
	}
	sum, err := hex.DecodeString(rest)
	if err != nil {
		return nil, errors.New("release SHA-256 digest is not hex")
	}
	return sum, nil
}

func checkSecureURL(raw string, allowHTTP bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid URL %q", raw)
	}
	if u.Scheme == "https" || (allowHTTP && u.Scheme == "http") {
		return nil
	}
	return fmt.Errorf("refusing URL %q: not https", raw)
}

// fetchRelease asks GitHub for the latest coder/code-server release, or for
// one tag when tag is not empty.
func fetchRelease(ctx context.Context, in *ideInstaller, tag string) (ideRelease, error) {
	if in == nil {
		in = newIDEInstaller()
	}
	requested := ""
	if strings.TrimSpace(tag) != "" {
		var err error
		requested, err = normalizeIDETag(tag)
		if err != nil {
			return ideRelease{}, err
		}
	}
	// Check the platform before making any request.
	if _, _, err := idePlatform(in.goos, in.goarch); err != nil {
		return ideRelease{}, err
	}
	base := in.apiBaseURL()
	if err := checkSecureURL(base, in.allowHTTP); err != nil {
		return ideRelease{}, err
	}
	apiURL := base + "/repos/" + in.repoName() + "/releases/latest"
	if requested != "" {
		apiURL = base + "/repos/" + in.repoName() + "/releases/tags/" + url.PathEscape(requested)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return ideRelease{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "handline/"+version())
	res, err := in.httpClient().Do(req)
	if err != nil {
		return ideRelease{}, fmt.Errorf("could not fetch code-server release: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4<<10))
		return ideRelease{}, fmt.Errorf("GitHub answered %s for the code-server release", res.Status)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, maxIDEMetadata+1))
	if err != nil {
		return ideRelease{}, fmt.Errorf("could not read code-server release: %w", err)
	}
	if len(b) > maxIDEMetadata {
		return ideRelease{}, errors.New("GitHub's code-server release answer is too large")
	}
	var body githubRelease
	if err := json.Unmarshal(b, &body); err != nil {
		return ideRelease{}, fmt.Errorf("could not read code-server release: %w", err)
	}
	tag, err = normalizeIDETag(body.TagName)
	if err != nil {
		return ideRelease{}, fmt.Errorf("GitHub's code-server release has an invalid tag: %w", err)
	}
	if requested != "" && tag != requested {
		return ideRelease{}, fmt.Errorf("GitHub returned %s for requested version %s", tag, requested)
	}
	assetName, err := ideAssetName(tag, in.goos, in.goarch)
	if err != nil {
		return ideRelease{}, err
	}
	for _, a := range body.Assets {
		if a.Name != assetName {
			continue
		}
		if a.Size < 0 {
			return ideRelease{}, fmt.Errorf("release asset %s has an invalid size", assetName)
		}
		if err := checkSecureURL(a.BrowserDownloadURL, in.allowHTTP); err != nil {
			return ideRelease{}, err
		}
		if _, err := parseSHA256Digest(a.Digest); err != nil {
			return ideRelease{}, fmt.Errorf("release asset %s: %w", assetName, err)
		}
		return ideRelease{
			Tag:    tag,
			Size:   a.Size,
			Digest: a.Digest,
			URL:    a.BrowserDownloadURL,
			Asset:  assetName,
		}, nil
	}
	return ideRelease{}, fmt.Errorf("code-server %s has no asset %s", tag, assetName)
}

// humanSize formats bytes for the prompts.
func humanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.0f MB", float64(n)/(1<<20))
	case n < 0:
		return "0 KB"
	default:
		return fmt.Sprintf("%d KB", (n+1023)/1024)
	}
}

// installRelease downloads, verifies, extracts and atomically installs
// rel into HANDLINE_HOME/ide. The binary and its .version live together in
// a release folder, and current is replaced with one rename(2) of a
// relative symlink, so readers never see a missing or half-switched install.
func installRelease(ctx context.Context, h *state.Home, in *ideInstaller, rel ideRelease, progress io.Writer) error {
	if h == nil || h.Missing() {
		return errors.New("the handline state folder is missing")
	}
	unlock, ok, err := h.Lock(state.IDELock)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("another code-server install is already in progress")
	}
	defer unlock()
	if in == nil {
		in = newIDEInstaller()
	}
	tag, err := normalizeIDETag(rel.Tag)
	if err != nil {
		return err
	}
	wantSum, err := parseSHA256Digest(rel.Digest)
	if err != nil {
		return err
	}
	if err := checkSecureURL(rel.URL, in.allowHTTP); err != nil {
		return err
	}
	ideDir, err := h.EnsureDir(state.IDEDir)
	if err != nil {
		return err
	}

	if progress != nil {
		fmt.Fprintf(progress, text.IDEDownloading, tag, humanSize(rel.Size))
	}
	tmp, err := os.CreateTemp(ideDir, ".download-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	defer tmp.Close()

	dlCtx, dlCancel := context.WithCancel(ctx)
	defer dlCancel()
	req, err := http.NewRequestWithContext(dlCtx, http.MethodGet, rel.URL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "handline/"+version())
	res, err := in.httpClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("could not download code-server: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("downloading code-server: GitHub answered %s", res.Status)
	}
	var stalled atomic.Bool
	stallTimer := time.AfterFunc(ideDownloadStallTimeout, func() {
		stalled.Store(true)
		dlCancel()
	})
	defer stallTimer.Stop()
	body := &stallTimerReader{r: res.Body, timer: stallTimer, timeout: ideDownloadStallTimeout}
	hsh := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, hsh), io.LimitReader(body, maxIDEDownload+1))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if stalled.Load() {
			return errors.New("code-server download stalled")
		}
		return fmt.Errorf("could not download code-server: %w", err)
	}
	if stalled.Load() {
		return errors.New("code-server download stalled")
	}
	if n > maxIDEDownload {
		return errors.New("code-server download is too large")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if progress != nil {
		fmt.Fprint(progress, text.IDEVerifying)
	}
	if subtle.ConstantTimeCompare(hsh.Sum(nil), wantSum) != 1 {
		return errors.New("code-server download failed SHA-256 verification")
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if progress != nil {
		fmt.Fprint(progress, text.IDEExtracting)
	}
	releasesDir, err := h.EnsureDir(filepath.Join(state.IDEDir, "releases"))
	if err != nil {
		return err
	}
	staging, err := os.MkdirTemp(releasesDir, tag+"-*")
	if err != nil {
		return err
	}
	if err := os.Chmod(staging, 0o700); err != nil {
		_ = os.RemoveAll(staging)
		return err
	}
	keepStaging := false
	defer func() {
		if !keepStaging {
			_ = os.RemoveAll(staging)
		}
	}()
	if err := extractCodeServerArchive(ctx, tmp, staging); err != nil {
		return err
	}
	if err := verifyIDEBinary(staging); err != nil {
		return err
	}
	verPath := filepath.Join(staging, ".version")
	if err := os.WriteFile(verPath, []byte(tag+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(verPath, 0o600); err != nil {
		return err
	}

	current := filepath.Join(ideDir, "current")
	legacyOld := ""
	if fi, err := os.Lstat(current); err == nil {
		if fi.Mode()&fs.ModeSymlink == 0 {
			// A pre-symlink install had current as a folder; move it out of
			// the way so the symlink can replace it.
			legacyOld = filepath.Join(ideDir, ".old-"+randomHex())
			if err := os.Rename(current, legacyOld); err != nil {
				return fmt.Errorf("could not replace the installed code-server: %w", err)
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	relTarget := filepath.Join("releases", filepath.Base(staging))
	tmpLink := filepath.Join(ideDir, ".current-"+randomHex())
	if err := os.Symlink(relTarget, tmpLink); err != nil {
		if legacyOld != "" {
			_ = os.Rename(legacyOld, current)
		}
		return fmt.Errorf("could not switch to the new code-server: %w", err)
	}
	if err := os.Rename(tmpLink, current); err != nil {
		_ = os.Remove(tmpLink)
		if legacyOld != "" {
			_ = os.Rename(legacyOld, current)
		}
		return fmt.Errorf("could not switch to the new code-server: %w", err)
	}
	keepStaging = true
	if legacyOld != "" {
		_ = os.RemoveAll(legacyOld)
	}
	active := filepath.Base(staging)
	if entries, err := os.ReadDir(releasesDir); err == nil {
		for _, e := range entries {
			if e.Name() == active {
				continue
			}
			_ = os.RemoveAll(filepath.Join(releasesDir, e.Name()))
		}
	}
	if progress != nil {
		fmt.Fprintf(progress, text.IDEInstalled, tag)
	}
	return nil
}

// stallTimerReader resets a timer as bytes arrive, so a download that stops
// sending data is cancelled instead of waiting forever.
type stallTimerReader struct {
	r       io.Reader
	timer   *time.Timer
	timeout time.Duration
}

func (r *stallTimerReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.timer.Reset(r.timeout)
	}
	return n, err
}

func randomHex() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func verifyIDEBinary(staging string) error {
	evalStaging, err := filepath.EvalSymlinks(staging)
	if err != nil {
		return err
	}
	bin := filepath.Join(staging, "bin", "code-server")
	resolved, err := filepath.EvalSymlinks(bin)
	if err != nil {
		return errors.New("the code-server archive has no bin/code-server")
	}
	if !within(resolved, evalStaging) {
		return errors.New("bin/code-server points outside the code-server archive")
	}
	fi, err := os.Stat(resolved)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode()&0o111 == 0 {
		return errors.New("bin/code-server in the code-server archive is not an executable file")
	}
	return nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// extractCodeServerArchive unpacks a standalone coder/code-server tarball
// into staging, stripping its single top-level folder. It only creates
// directories, regular files, and links that stay inside staging.
func extractCodeServerArchive(ctx context.Context, r io.Reader, staging string) error {
	zr, err := gzip.NewReader(&ctxReader{ctx: ctx, r: r})
	if err != nil {
		return fmt.Errorf("code-server archive is not gzip: %w", err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	top := ""
	var total int64
	entries := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("could not read code-server archive: %w", err)
		}
		if hdr.Typeflag == tar.TypeXHeader || hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		entries++
		if entries > maxIDEEntries {
			return errors.New("code-server archive has too many entries")
		}
		if hdr.Name == "" {
			return errors.New("code-server archive has an entry with no name")
		}
		if strings.HasPrefix(hdr.Name, "/") || filepath.IsAbs(hdr.Name) || strings.ContainsRune(hdr.Name, 0) {
			return fmt.Errorf("code-server archive has an absolute path %q", hdr.Name)
		}
		for _, part := range strings.Split(hdr.Name, "/") {
			if part == ".." {
				return fmt.Errorf("code-server archive path %q escapes its folder", hdr.Name)
			}
		}
		clean := path.Clean(hdr.Name)
		if clean == "." {
			continue
		}
		parts := strings.Split(clean, "/")
		if top == "" {
			top = parts[0]
		} else if parts[0] != top {
			return fmt.Errorf("code-server archive has more than one top-level folder (%q and %q)", top, parts[0])
		}
		if len(parts) == 1 {
			// The top-level folder itself is the staging root.
			if hdr.Typeflag != tar.TypeDir {
				return fmt.Errorf("code-server archive entry %q is not inside a top-level folder", hdr.Name)
			}
			continue
		}
		rel := strings.Join(parts[1:], "/")
		target := filepath.Join(staging, filepath.FromSlash(rel))
		if target == staging || !within(target, staging) {
			return fmt.Errorf("code-server archive entry %q escapes its folder", hdr.Name)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			mode := (os.FileMode(hdr.Mode)&0o777 | 0o700) &^ 0o022
			if err := mkdirInStaging(staging, target, mode); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if hdr.Size < 0 {
				return fmt.Errorf("code-server archive entry %q has an invalid size", hdr.Name)
			}
			total += hdr.Size
			if total > maxIDEBytes {
				return errors.New("code-server archive is too large")
			}
			mode := os.FileMode(hdr.Mode) & 0o777 &^ 0o022
			if err := writeFileInStaging(staging, target, tr, hdr.Size, mode); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := extractSymlink(staging, rel, target, hdr.Linkname); err != nil {
				return err
			}
		case tar.TypeLink:
			if err := extractHardlink(staging, top, target, hdr.Linkname); err != nil {
				return err
			}
		default:
			return fmt.Errorf("code-server archive entry %q has an unsupported type", hdr.Name)
		}
	}
	if top == "" {
		return errors.New("code-server archive is empty")
	}
	return nil
}

// checkStagingParents walks every parent component from staging down to
// filepath.Dir(target). It refuses a parent that is a symlink or not a
// folder, so a link made by an earlier archive entry cannot send a later
// one outside staging. With create set, missing parents are made 0700.
func checkStagingParents(staging, target string, create bool) error {
	sfi, err := os.Lstat(staging)
	if err != nil {
		return err
	}
	if sfi.Mode()&fs.ModeSymlink != 0 || !sfi.IsDir() {
		return errors.New("code-server staging folder is not a folder")
	}
	parent := filepath.Dir(target)
	if !within(parent, staging) {
		return errors.New("code-server archive path escapes its folder")
	}
	rel, err := filepath.Rel(staging, parent)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return errors.New("code-server archive path escapes its folder")
	}
	if rel == "." {
		return nil
	}
	cur := staging
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." || part == ".." {
			return errors.New("code-server archive path escapes its folder")
		}
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) && create {
			if err := os.Mkdir(cur, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
			fi, err = os.Lstat(cur)
		}
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("code-server archive parent %q is a symlink", cur)
		}
		if !fi.IsDir() {
			return fmt.Errorf("code-server archive parent %q is not a folder", cur)
		}
	}
	return nil
}

func mkdirParent(staging, target string) error {
	return checkStagingParents(staging, target, true)
}

func mkdirInStaging(staging, target string, mode os.FileMode) error {
	if err := mkdirParent(staging, target); err != nil {
		return err
	}
	fi, err := os.Lstat(target)
	if err == nil {
		if fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
			return fmt.Errorf("code-server archive entry %q conflicts with an earlier entry", target)
		}
		return os.Chmod(target, mode)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Mkdir(target, 0o700); err != nil {
		return err
	}
	return os.Chmod(target, mode)
}

func writeFileInStaging(staging, target string, r io.Reader, size int64, mode os.FileMode) error {
	if err := mkdirParent(staging, target); err != nil {
		return err
	}
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return err
	}
	n, err := io.Copy(f, io.LimitReader(r, size))
	if err == nil && n != size {
		err = io.ErrUnexpectedEOF
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func extractSymlink(staging, rel, target, linkname string) error {
	if linkname == "" || strings.ContainsRune(linkname, 0) {
		return fmt.Errorf("code-server archive symlink %q has an invalid target", rel)
	}
	if strings.HasPrefix(linkname, "/") || filepath.IsAbs(linkname) || path.IsAbs(linkname) {
		return fmt.Errorf("code-server archive symlink %q points outside its folder", rel)
	}
	resolved := path.Clean(path.Join(path.Dir(rel), linkname))
	if resolved == ".." || strings.HasPrefix(resolved, "../") {
		return fmt.Errorf("code-server archive symlink %q points outside its folder", rel)
	}
	if err := mkdirParent(staging, target); err != nil {
		return err
	}
	return os.Symlink(linkname, target)
}

func extractHardlink(staging, top, target, linkname string) error {
	if linkname == "" || strings.ContainsRune(linkname, 0) {
		return fmt.Errorf("code-server archive hardlink %q has an invalid target", linkname)
	}
	if strings.HasPrefix(linkname, "/") || filepath.IsAbs(linkname) || path.IsAbs(linkname) {
		return fmt.Errorf("code-server archive hardlink %q points outside its folder", linkname)
	}
	for _, part := range strings.Split(linkname, "/") {
		if part == ".." {
			return fmt.Errorf("code-server archive hardlink %q points outside its folder", linkname)
		}
	}
	clean := path.Clean(linkname)
	parts := strings.Split(clean, "/")
	if len(parts) < 2 || parts[0] != top {
		return fmt.Errorf("code-server archive hardlink %q points outside its folder", linkname)
	}
	source := filepath.Join(staging, filepath.FromSlash(strings.Join(parts[1:], "/")))
	if source == staging || !within(source, staging) {
		return fmt.Errorf("code-server archive hardlink %q points outside its folder", linkname)
	}
	if err := checkStagingParents(staging, source, false); err != nil {
		return err
	}
	fi, err := os.Lstat(source)
	if err != nil || !fi.Mode().IsRegular() {
		return fmt.Errorf("code-server archive hardlink %q has no regular file to link", linkname)
	}
	if err := mkdirParent(staging, target); err != nil {
		return err
	}
	return os.Link(source, target)
}

// --- the handline ide command ------------------------------------------------

func (c *cli) ideCmd(args []string) int {
	switch {
	case len(args) == 0:
		return c.ideStatus()
	case len(args) == 1 && args[0] == "status":
		return c.ideStatus()
	case len(args) >= 1 && args[0] == "install":
		return c.ideInstallCmd(args[1:], false)
	case len(args) >= 1 && args[0] == "upgrade":
		return c.ideInstallCmd(args[1:], true)
	}
	fmt.Fprintf(c.err, text.BadArgs, "ide", "want: ide [status], ide install [--version <tag>] [--yes], ide upgrade [--yes]")
	return 2
}

func (c *cli) ideStatus() int {
	cfg, err := c.h.ReadConfig()
	if err != nil {
		fmt.Fprintf(c.err, text.BadConfig, err)
		return 1
	}
	if cfg.CodeServer != "" {
		fi, err := os.Stat(cfg.CodeServer)
		if err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			fmt.Fprintf(c.out, text.IDEStatusConfig, c.tilde(cfg.CodeServer))
			return 0
		}
		fmt.Fprintf(c.out, text.IDEStatusConfigMissing, c.tilde(cfg.CodeServer))
		return 0
	}
	if bin, ok := managedCodeServer(c.h); ok {
		dir := c.tilde(c.h.Path(state.IDEDir))
		if ver, ok := installedIDEVersion(c.h); ok {
			fmt.Fprintf(c.out, text.IDEStatusVersion, c.tilde(bin), dir, ver)
		} else {
			fmt.Fprintf(c.out, text.IDEStatusManaged, c.tilde(bin), dir)
		}
		return 0
	}
	if p, err := exec.LookPath("code-server"); err == nil && filepath.IsAbs(p) {
		fmt.Fprintf(c.out, text.IDEStatusPath, c.tilde(p))
		return 0
	}
	fmt.Fprint(c.out, text.IDEStatusMissing)
	return 0
}

type ideFlags struct {
	yes     bool
	version string
	hasVer  bool
}

func parseIDEFlags(args []string, allowVersion bool) (ideFlags, bool) {
	var f ideFlags
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--yes" || a == "-y":
			f.yes = true
		case allowVersion && a == "--version":
			if i+1 >= len(args) {
				return f, false
			}
			i++
			f.version = args[i]
			f.hasVer = true
		case allowVersion && strings.HasPrefix(a, "--version="):
			f.version = strings.TrimPrefix(a, "--version=")
			f.hasVer = true
		default:
			return f, false
		}
	}
	return f, true
}

func (c *cli) currentIDEInstaller() *ideInstaller {
	if c.sys != nil && c.sys.ide != nil {
		if inst := c.sys.ide(); inst != nil {
			return inst
		}
	}
	return newIDEInstaller()
}

func (c *cli) ideInstallCmd(args []string, upgrade bool) int {
	f, ok := parseIDEFlags(args, !upgrade)
	want := "want: ide install [--version <tag>] [--yes]"
	if upgrade {
		want = "want: ide upgrade [--yes]"
	}
	if !ok || (f.hasVer && strings.TrimSpace(f.version) == "") {
		fmt.Fprintf(c.err, text.BadArgs, "ide", want)
		return 2
	}
	ctx, cancel := c.sys.interrupt()
	defer cancel()
	inst := c.currentIDEInstaller()
	tag := ""
	if f.hasVer {
		tag = f.version
	}
	fetchCtx, fetchCancel := context.WithTimeout(ctx, ideMetadataTimeout)
	rel, err := fetchRelease(fetchCtx, inst, tag)
	fetchCancel()
	if err != nil {
		fmt.Fprintf(c.err, text.IDEInstallFailed, err)
		return 1
	}
	if cur, ok := installedIDEVersion(c.h); ok && cur == rel.Tag {
		fmt.Fprintf(c.out, text.IDEAlreadyInstalled, rel.Tag)
		return 0
	}
	if c.sys.tty && !f.yes {
		dir := c.tilde(c.h.Path(state.IDEDir))
		yes, err := c.console().yesNo(ctx, fmt.Sprintf(text.IDEInstallAsk, rel.Tag, humanSize(rel.Size), dir), true)
		switch {
		case errors.Is(err, errInterrupted), errors.Is(err, context.Canceled):
			fmt.Fprint(c.out, text.NothingChanged)
			return 130
		case err != nil, !yes:
			fmt.Fprint(c.out, text.NothingChanged)
			return 0
		}
	}
	looked := c.h
	if !c.makeHome() {
		return 1
	}
	if c.h != looked {
		defer c.h.Close()
	}
	if err := installRelease(ctx, c.h, inst, rel, c.out); err != nil {
		fmt.Fprintf(c.err, text.IDEInstallFailed, err)
		return 1
	}
	c.ideInstalledNotice()
	return 0
}

func (c *cli) ideInstalledNotice() {
	if cfg, err := c.h.ReadConfig(); err == nil && cfg.CodeServer != "" {
		fmt.Fprintf(c.out, text.IDEConfigOverride, c.tilde(cfg.CodeServer))
	}
	var st statusJSON
	if err := c.control().call(http.MethodGet, "/v1/status", nil, &st); err != nil {
		return
	}
	switch st.IDE {
	case ideReady, ideStarting:
		fmt.Fprint(c.out, text.IDEInUse)
	case ideIdle, ideMissing, ideFailed:
		fmt.Fprint(c.out, text.IDENextOpen)
	}
}

func installedIDEVersion(h *state.Home) (string, bool) {
	_, release, ok := managedIDECurrent(h)
	if !ok {
		return "", false
	}
	f, err := os.OpenFile(filepath.Join(release, ".version"), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !ownedByMe(fi) || fi.Mode().Perm()&0o022 != 0 {
		return "", false
	}
	b, err := io.ReadAll(io.LimitReader(f, 257))
	if err != nil || len(b) > 256 {
		return "", false
	}
	v := strings.TrimSpace(string(b))
	if v == "" {
		return "", false
	}
	return v, true
}

// offerIDE is the interactive install offered by `handline up` when
// code-server is missing. Failures here never stop up: files and terminals
// work without the IDE.
func (c *cli) offerIDE(ctx context.Context) int {
	if c.sys == nil || c.sys.ide == nil {
		fmt.Fprint(c.out, text.UpIDEMissing)
		return 0
	}
	inst := c.sys.ide()
	if inst == nil {
		fmt.Fprint(c.out, text.UpIDEMissing)
		return 0
	}
	fctx, cancel := context.WithTimeout(ctx, ideFetchTimeout)
	rel, err := fetchRelease(fctx, inst, "")
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			fmt.Fprint(c.out, text.UpStopped)
			return 130
		}
		fmt.Fprint(c.out, text.UpIDEMissing)
		return 0
	}
	dir := c.tilde(c.h.Path(state.IDEDir))
	prompt := fmt.Sprintf(text.UpIDEInstallAsk, rel.Tag, humanSize(rel.Size), dir)
	yes, err := c.console().yesNo(ctx, prompt, true)
	switch {
	case errors.Is(err, errInterrupted), errors.Is(err, context.Canceled):
		fmt.Fprint(c.out, text.UpStopped)
		return 130
	case err != nil:
		return 0
	case !yes:
		return 0
	}
	if err := installRelease(ctx, c.h, inst, rel, c.out); err != nil {
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			fmt.Fprint(c.out, text.UpStopped)
			return 130
		}
		fmt.Fprintf(c.err, text.IDEInstallFailed, err)
	}
	return 0
}
