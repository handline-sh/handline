package state

import (
	"errors"
	"log"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
)

// MaxWaiting is how many nodes the waiting list keeps; the oldest goes.
const MaxWaiting = 32

// maxName bounds a node's name as shown.
const maxName = 64

// Waiting is a node of the user's that asked without approval.
type Waiting struct {
	ID    string    `json:"id"`
	Name  string    `json:"name"`
	First time.Time `json:"first"`
	Last  time.Time `json:"last"`
}

// Devices is the approved list in devices.json and the waiting list in
// memory. It is what the gate asks. devices.json is read again when it
// changes, so an edit by hand counts too; one that cannot be read approves
// nobody.
type Devices struct {
	h      *Home
	logger *log.Logger
	now    func() time.Time

	mu       sync.Mutex
	stamp    fileStamp
	approved map[string]Device
	err      error
	waiting  []Waiting
}

type fileStamp struct {
	ok          bool
	dev, ino    uint64
	size, mtime int64
	ctime       int64
}

func (h *Home) stampOf(name string) fileStamp {
	if h.Missing() {
		return fileStamp{}
	}
	fi, err := h.root.Lstat(name)
	if err != nil {
		return fileStamp{}
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fileStamp{}
	}
	return fileStamp{true, uint64(st.Dev), uint64(st.Ino), fi.Size(), fi.ModTime().UnixNano(), ctimeOf(st)}
}

// NewDevices reads devices.json.
func NewDevices(h *Home, logger *log.Logger) *Devices {
	d := &Devices{h: h, logger: logger, now: time.Now}
	d.mu.Lock()
	d.reloadLocked(true)
	d.mu.Unlock()
	return d
}

// reloadLocked reads devices.json again if it changed.
func (d *Devices) reloadLocked(force bool) {
	st := d.h.stampOf(DevicesFile)
	if !force && st == d.stamp && d.approved != nil {
		return
	}
	d.stamp = st
	list, err := d.h.ReadDevices()
	d.approved = map[string]Device{}
	if err != nil {
		if d.err == nil || d.err.Error() != err.Error() {
			// The reason, never a name: what devices.json says is the
			// user's business.
			d.logger.Printf("devices.json cannot be read, so no device is approved")
		}
		d.err = err
		return
	}
	d.err = nil
	for _, dv := range list {
		d.approved[dv.ID] = dv
	}
}

// Approved is the gate's question.
func (d *Devices) Approved(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reloadLocked(false)
	if d.err != nil {
		return false
	}
	_, ok := d.approved[id]
	return ok
}

// Waiting notes a node that asked without approval, and gives the name it
// is listed under ("" if it is not listed).
func (d *Devices) Waiting(id, name string) string {
	if !ValidNodeID(id) {
		return ""
	}
	name = CleanName(name)
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.waiting {
		if d.waiting[i].ID == id {
			d.waiting[i].Last = now
			d.waiting[i].Name = name
			return name
		}
	}
	if len(d.waiting) >= MaxWaiting {
		oldest := 0
		for i, w := range d.waiting {
			if w.Last.Before(d.waiting[oldest].Last) {
				oldest = i
			}
		}
		d.waiting = append(d.waiting[:oldest], d.waiting[oldest+1:]...)
	}
	d.waiting = append(d.waiting, Waiting{ID: id, Name: name, First: now, Last: now})
	return name
}

// List gives the approved devices and the waiting ones, oldest first, and
// why devices.json cannot be read, if it cannot.
func (d *Devices) List() ([]Device, []Waiting, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reloadLocked(false)
	approved := make([]Device, 0, len(d.approved))
	for _, dv := range d.approved {
		approved = append(approved, dv)
	}
	sort.Slice(approved, func(i, j int) bool { return approved[i].Approved.Before(approved[j].Approved) })
	var waiting []Waiting
	for _, w := range d.waiting {
		if _, ok := d.approved[w.ID]; !ok {
			waiting = append(waiting, w)
		}
	}
	sort.Slice(waiting, func(i, j int) bool { return waiting[i].First.Before(waiting[j].First) })
	return approved, waiting, d.err
}

// Errors of Allow and Remove.
var (
	ErrNoMatch   = errors.New("no device matches")
	ErrAmbiguous = errors.New("more than one device matches")
	ErrApproved  = errors.New("already approved")
)

// Allow approves a waiting node, named by its ID or its name, and writes
// devices.json. It refuses to write over a devices.json it cannot read.
func (d *Devices) Allow(who string) (Device, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reloadLocked(true)
	if d.err != nil {
		return Device{}, d.err
	}
	if dv, err := match(who, d.approvedList(), func(dv Device) (string, string) { return dv.ID, dv.Name }); err == nil {
		return dv, ErrApproved
	}
	w, err := match(who, d.waiting, func(w Waiting) (string, string) { return w.ID, w.Name })
	if err != nil {
		return Device{}, err
	}
	dv := Device{ID: w.ID, Name: w.Name, Approved: d.now().UTC().Truncate(time.Second)}
	list := append(d.approvedList(), dv)
	if err := d.h.WriteDevices(list); err != nil {
		return Device{}, err
	}
	d.reloadLocked(true)
	for i := range d.waiting {
		if d.waiting[i].ID == w.ID {
			d.waiting = append(d.waiting[:i], d.waiting[i+1:]...)
			break
		}
	}
	return dv, nil
}

// Remove takes an approved node off the list, by ID or name, and writes
// devices.json. Ending what it has open is the caller's.
func (d *Devices) Remove(who string) (Device, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reloadLocked(true)
	if d.err != nil {
		return Device{}, d.err
	}
	dv, err := match(who, d.approvedList(), func(dv Device) (string, string) { return dv.ID, dv.Name })
	if err != nil {
		return Device{}, err
	}
	var keep []Device
	for _, o := range d.approvedList() {
		if o.ID != dv.ID {
			keep = append(keep, o)
		}
	}
	if err := d.h.WriteDevices(keep); err != nil {
		return Device{}, err
	}
	d.reloadLocked(true)
	return dv, nil
}

func (d *Devices) approvedList() []Device {
	out := make([]Device, 0, len(d.approved))
	for _, dv := range d.approved {
		out = append(out, dv)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Approved.Before(out[j].Approved) })
	return out
}

// match finds the one entry whose ID is who (any case), else whose name
// is who (any case).
func match[T any](who string, list []T, key func(T) (id, name string)) (T, error) {
	var zero T
	who = strings.TrimSpace(who)
	if who == "" {
		return zero, ErrNoMatch
	}
	for _, e := range list {
		if id, _ := key(e); strings.EqualFold(id, who) {
			return e, nil
		}
	}
	var found []T
	for _, e := range list {
		// As shown: a name edited into devices.json by hand may hold what
		// CleanName takes out.
		if _, name := key(e); strings.EqualFold(CleanName(name), who) {
			found = append(found, e)
		}
	}
	switch len(found) {
	case 0:
		return zero, ErrNoMatch
	case 1:
		return found[0], nil
	}
	return zero, ErrAmbiguous
}

// CleanName makes a node's name safe to show in a terminal: valid UTF-8,
// without control or formatting characters (which could move the cursor
// or turn text around), and not too long.
func CleanName(s string) string {
	s = strings.ToValidUTF8(s, "")
	var b strings.Builder
	n := 0
	for _, c := range s {
		if unicode.IsControl(c) || unicode.Is(unicode.Cf, c) || c == unicode.ReplacementChar {
			continue
		}
		if n == maxName {
			break
		}
		b.WriteRune(c)
		n++
	}
	return strings.TrimSpace(b.String())
}
