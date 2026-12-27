package files

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// rootEntry is one folder the service may read.
type rootEntry struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Path string `json:"path"`
}

// roots reads the roots file again whenever it changes. Without the file
// it serves the one default folder.
type roots struct {
	file        string
	defaultRoot string
	home        string
	logger      *log.Logger
	// folders, when set, gives the folders instead of the file. Log
	// lines then name no folder: handline logs no file names.
	folders func() []string
	// recheck is the least time between two looks at the file.
	recheck time.Duration
	now     func() time.Time

	mu        sync.Mutex
	loaded    bool
	checked   time.Time
	stamp     fileStamp
	entries   []rootEntry
	available map[string]string // id -> "" when readable, else why not
}

type fileStamp struct {
	exists bool
	size   int64
	mtime  int64
	ino    uint64
}

func newRoots(file, defaultRoot string, logger *log.Logger) *roots {
	home, _ := os.UserHomeDir()
	return &roots{
		file:        file,
		defaultRoot: defaultRoot,
		home:        home,
		logger:      logger,
		recheck:     time.Second,
		now:         time.Now,
		available:   map[string]string{},
	}
}

func stampOf(name string) fileStamp {
	if name == "" {
		return fileStamp{}
	}
	fi, err := os.Stat(name)
	if err != nil {
		return fileStamp{}
	}
	st := fileStamp{exists: true, size: fi.Size(), mtime: fi.ModTime().UnixNano()}
	if sys, ok := fi.Sys().(*syscall.Stat_t); ok {
		st.ino = uint64(sys.Ino)
	}
	return st
}

// list returns the configured roots, readable or not, reading the file
// again if it changed.
func (r *roots) list() []rootEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.folders != nil {
		return r.fromFolders()
	}
	now := r.now()
	if r.loaded && now.Sub(r.checked) < r.recheck {
		return r.entries
	}
	r.checked = now
	st := stampOf(r.file)
	if r.loaded && st == r.stamp {
		return r.entries
	}
	r.stamp = st
	r.loaded = true
	if !st.exists {
		r.entries = nil
		if r.defaultRoot != "" {
			if p, err := r.expand(r.defaultRoot); err != nil {
				r.logger.Printf("default root %q: %v", r.defaultRoot, err)
			} else {
				r.entries = assignIDs([]rootEntry{{Name: baseName(p), Path: p}})
			}
		}
		return r.entries
	}
	data, err := os.ReadFile(r.file)
	if err != nil {
		r.logger.Printf("roots file %s: %v", r.file, err)
		r.entries = nil
		return r.entries
	}
	r.entries = assignIDs(r.parse(data))
	r.logger.Printf("roots file read: %d roots", len(r.entries))
	return r.entries
}

// fromFolders gives the roots for the folders the caller has now. The
// entries are made again only when the folders change, so ids stay.
func (r *roots) fromFolders() []rootEntry {
	paths := r.folders()
	var keep []rootEntry
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			continue
		}
		keep = append(keep, rootEntry{Name: baseName(filepath.Clean(p)), Path: filepath.Clean(p)})
	}
	if r.loaded && len(keep) == len(r.entries) {
		same := true
		for i := range keep {
			if keep[i].Path != r.entries[i].Path {
				same = false
				break
			}
		}
		if same {
			return r.entries
		}
	}
	r.loaded = true
	r.entries = pathIDs(keep)
	return r.entries
}

// lookup finds a configured root by id.
func (r *roots) lookup(id string) (rootEntry, bool) {
	for _, e := range r.list() {
		if e.ID == id {
			return e, true
		}
	}
	return rootEntry{}, false
}

// noteAvailability logs when a root becomes readable or stops being so.
func (r *roots) noteAvailability(e rootEntry, why string) {
	r.mu.Lock()
	prev, seen := r.available[e.ID]
	r.available[e.ID] = why
	r.mu.Unlock()
	if seen && prev == why {
		return
	}
	if r.folders != nil {
		// Neither the folder nor the reason, which may quote its path.
		if why != "" {
			r.logger.Printf("a folder is not readable")
		} else if seen {
			r.logger.Printf("a folder is readable again")
		}
		return
	}
	if why != "" {
		r.logger.Printf("root %q (%s) skipped: %s", e.Name, e.Path, why)
	} else if seen {
		r.logger.Printf("root %q (%s) is readable again", e.Name, e.Path)
	}
}

// parse reads lines of `name = /abs/path` or `/abs/path`. `~` stands for
// the home folder. Blank lines and lines starting with # are skipped, and
// so is anything else that does not make sense, with a log line.
func (r *roots) parse(data []byte) []rootEntry {
	var out []rootEntry
	seen := map[rootEntry]bool{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 4096), 64<<10)
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !utf8.ValidString(line) {
			r.logger.Printf("roots file line %d: not UTF-8, skipped", n)
			continue
		}
		var name, p string
		if strings.HasPrefix(line, "/") || strings.HasPrefix(line, "~") {
			p = line
		} else if k, v, ok := strings.Cut(line, "="); ok {
			name, p = strings.TrimSpace(k), strings.TrimSpace(v)
		} else {
			r.logger.Printf("roots file line %d: want `name = /path` or `/path`, skipped", n)
			continue
		}
		abs, err := r.expand(p)
		if err != nil {
			r.logger.Printf("roots file line %d: %v, skipped", n, err)
			continue
		}
		if name == "" {
			name = baseName(abs)
		}
		e := rootEntry{Name: name, Path: abs}
		if seen[e] {
			r.logger.Printf("roots file line %d: repeats an earlier line, skipped", n)
			continue
		}
		seen[e] = true
		out = append(out, e)
	}
	if err := sc.Err(); err != nil {
		r.logger.Printf("roots file: %v", err)
	}
	return out
}

func (r *roots) expand(p string) (string, error) {
	switch {
	case p == "~":
		p = r.home
	case strings.HasPrefix(p, "~/"):
		p = filepath.Join(r.home, p[2:])
	case strings.HasPrefix(p, "~"):
		return "", fmt.Errorf("%q: only ~ and ~/ are understood", p)
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("%q is not an absolute path", p)
	}
	return filepath.Clean(p), nil
}

func baseName(p string) string {
	b := filepath.Base(p)
	if b == "/" || b == "." {
		return p
	}
	return b
}

// assignIDs gives each root of tn-files' roots file an id made from its
// name. The first root with a given id keeps it; later ones with the same
// id get a suffix from their path. Kept as it is because drafts in the app
// are saved under these ids; handline uses pathIDs.
func assignIDs(entries []rootEntry) []rootEntry {
	taken := map[string]bool{}
	out := make([]rootEntry, 0, len(entries))
	for _, e := range entries {
		base := slug(e.Name)
		id := base
		if taken[id] {
			id = base + "-" + pathHash(e.Path, 4)
		}
		for i := 2; taken[id]; i++ {
			id = fmt.Sprintf("%s-%d", base, i)
		}
		taken[id] = true
		e.ID = id
		out = append(out, e)
	}
	return out
}

// pathIDs gives each root an id made from its name and its own path
// alone, for handline's folders. The app keeps unsaved drafts and places by
// root id, so an id must never pass to another folder: with assignIDs,
// removing the first of two folders named alike would give the second
// the plain name, and a draft of the first could show up in it. 64 bits
// of the hash, so that two paths sharing an id does not happen by chance;
// the counter only keeps the ids of one answer distinct whatever happens.
func pathIDs(entries []rootEntry) []rootEntry {
	taken := map[string]bool{}
	out := make([]rootEntry, 0, len(entries))
	for _, e := range entries {
		base := slug(e.Name) + "-" + pathHash(e.Path, 8)
		id := base
		for i := 2; taken[id]; i++ {
			id = fmt.Sprintf("%s-%d", base, i)
		}
		taken[id] = true
		e.ID = id
		out = append(out, e)
	}
	return out
}

// pathHash is the first n bytes of a hash of the path, in hex.
func pathHash(p string, n int) string {
	sum := sha256.Sum256([]byte(p))
	return hex.EncodeToString(sum[:n])
}

// slug keeps letters, digits, '.', '_' and '-', lowercased, and turns runs
// of anything else into one '-'.
func slug(name string) string {
	var b strings.Builder
	dash := false
	n := 0
	for _, c := range strings.ToLower(name) {
		if n >= 64 {
			break
		}
		if unicode.IsLetter(c) || unicode.IsDigit(c) || c == '.' || c == '_' || c == '-' {
			b.WriteRune(c)
			dash = false
			n++
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
			n++
		}
	}
	s := strings.Trim(b.String(), "-.")
	if s == "" {
		return "root"
	}
	return s
}
