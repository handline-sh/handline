package state

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// maxFile bounds what is read of config.json and devices.json.
const maxFile = 1 << 20

// ReadFile reads a file of the folder: a regular file of this user's that
// no one else may write, not a link. Missing is fs.ErrNotExist.
func (h *Home) ReadFile(name string) ([]byte, error) {
	if h.Missing() {
		return nil, &fs.PathError{Op: "open", Path: h.Path(name), Err: fs.ErrNotExist}
	}
	f, err := h.root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	switch {
	case !fi.Mode().IsRegular():
		return nil, &UnsafeError{h.Path(name), "is not a regular file"}
	case !ownedByMe(fi):
		return nil, &UnsafeError{h.Path(name), "belongs to another user"}
	case fi.Mode().Perm()&0o022 != 0:
		return nil, &UnsafeError{h.Path(name), fmt.Sprintf("may be changed by other users (mode %04o)", fi.Mode().Perm())}
	}
	b, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxFile {
		return nil, &UnsafeError{h.Path(name), "is too large"}
	}
	return b, nil
}

// WriteFile replaces a file of the folder in one step: the content goes to
// a new file (mode 0600) beside it, is flushed, and is renamed over the
// old one. A reader sees the old file or the new one, never half of it.
func (h *Home) WriteFile(name string, data []byte) error {
	tmp, err := h.writeTemp(name, data)
	if err != nil {
		return err
	}
	if err := h.root.Rename(tmp, name); err != nil {
		_ = h.root.Remove(tmp)
		return err
	}
	h.syncDir()
	return nil
}

// WriteExecutable replaces an executable file of the folder in one step,
// as WriteFile does, with mode 0700 so that a script written there can run.
func (h *Home) WriteExecutable(name string, data []byte) error {
	tmp, err := h.writeTemp(name, data)
	if err != nil {
		return err
	}
	if err := h.root.Chmod(tmp, 0o700); err != nil {
		_ = h.root.Remove(tmp)
		return err
	}
	if err := h.root.Rename(tmp, name); err != nil {
		_ = h.root.Remove(tmp)
		return err
	}
	h.syncDir()
	return nil
}

// CreateFile is WriteFile for a file that must not be there yet: the new
// file is linked in under the name, which fails when the name exists, so
// one that appeared meanwhile is kept, and a reader still never sees half
// of it. That is fs.ErrExist.
func (h *Home) CreateFile(name string, data []byte) error {
	tmp, err := h.writeTemp(name, data)
	if err != nil {
		return err
	}
	defer h.root.Remove(tmp)
	if err := h.root.Link(tmp, name); err != nil {
		return err
	}
	h.syncDir()
	return nil
}

// writeTemp writes data, flushed, to a new 0600 file beside name.
func (h *Home) writeTemp(name string, data []byte) (string, error) {
	if h.Missing() {
		return "", &fs.PathError{Op: "create", Path: h.Path(name), Err: fs.ErrNotExist}
	}
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	tmp := filepath.Join(filepath.Dir(name), "."+filepath.Base(name)+".tmp-"+hex.EncodeToString(rnd[:]))
	f, err := h.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return "", err
	}
	err = f.Chmod(0o600)
	if err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = h.root.Remove(tmp)
		return "", err
	}
	return tmp, nil
}

func (h *Home) syncDir() {
	if d, err := h.root.Open("."); err == nil {
		_ = d.Sync()
		d.Close()
	}
}

// Config is config.json. Every field may be left out.
type Config struct {
	// Folders the app may read and write. Left out: the home folder. An
	// empty list: none.
	Folders []string `json:"folders,omitzero"`
	// Port on the tailnet address; DefaultPort when left out.
	Port int `json:"port,omitempty"`
	// CodeServer is code-server's path; left out, it is looked for on PATH.
	CodeServer string `json:"codeServer,omitempty"`
}

// DefaultPort is where handline serve listens unless config.json says.
const DefaultPort = 8790

// ListenPort is the port to listen on.
func (c Config) ListenPort() int {
	if c.Port == 0 {
		return DefaultPort
	}
	return c.Port
}

// FolderList is the folders the app may use: the home folder unless
// config.json lists them.
func (c Config) FolderList(home string) []string {
	if c.Folders == nil {
		if home == "" {
			return []string{}
		}
		return []string{home}
	}
	return c.Folders
}

// ConfigError is a config.json that cannot be used.
type ConfigError struct{ Why string }

func (e *ConfigError) Error() string { return ConfigFile + ": " + e.Why }

// ReadConfig reads config.json; a missing one is the defaults.
func (h *Home) ReadConfig() (Config, error) {
	b, err := h.ReadFile(ConfigFile)
	if errors.Is(err, fs.ErrNotExist) {
		return Config{}, nil
	}
	if err != nil {
		return Config{}, err
	}
	var c Config
	if err := strictJSON(b, &c); err != nil {
		return Config{}, &ConfigError{err.Error()}
	}
	if err := c.check(); err != nil {
		return Config{}, err
	}
	return c, nil
}

func (c Config) check() error {
	if c.Port < 0 || c.Port > 65535 {
		return &ConfigError{fmt.Sprintf("port %d is not a port", c.Port)}
	}
	for _, f := range c.Folders {
		if !filepath.IsAbs(f) || filepath.Clean(f) != f {
			return &ConfigError{fmt.Sprintf("folder %q is not a clean absolute path", f)}
		}
	}
	if c.CodeServer != "" && !filepath.IsAbs(c.CodeServer) {
		return &ConfigError{"codeServer must be an absolute path"}
	}
	return nil
}

// WriteConfig replaces config.json.
func (h *Home) WriteConfig(c Config) error {
	if err := c.check(); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return h.WriteFile(ConfigFile, append(b, '\n'))
}

// CreateConfig writes config.json only if there is none: a choice made
// meanwhile, by another handline up or handline folders, stands. That is
// fs.ErrExist.
func (h *Home) CreateConfig(c Config) error {
	if err := c.check(); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return h.CreateFile(ConfigFile, append(b, '\n'))
}

// Device is an approved node.
type Device struct {
	// ID is the node's Tailscale stable node ID.
	ID string `json:"id"`
	// Name is what Tailscale called it when it was approved.
	Name     string    `json:"name"`
	Approved time.Time `json:"approved"`
}

type devicesFile struct {
	Version int      `json:"version"`
	Devices []Device `json:"devices"`
}

// DevicesError is a devices.json that cannot be used. Nobody is approved
// then.
type DevicesError struct{ Why string }

func (e *DevicesError) Error() string { return DevicesFile + ": " + e.Why }

// ReadDevices reads devices.json; a missing one approves nobody.
func (h *Home) ReadDevices() ([]Device, error) {
	b, err := h.ReadFile(DevicesFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, &DevicesError{err.Error()}
	}
	var f devicesFile
	if err := strictJSON(b, &f); err != nil {
		return nil, &DevicesError{err.Error()}
	}
	if f.Version != 1 {
		return nil, &DevicesError{fmt.Sprintf("version %d is not one this handline knows", f.Version)}
	}
	seen := map[string]bool{}
	for _, d := range f.Devices {
		if !ValidNodeID(d.ID) {
			return nil, &DevicesError{"an entry has no valid id"}
		}
		if seen[d.ID] {
			return nil, &DevicesError{"an id is listed twice"}
		}
		seen[d.ID] = true
	}
	return f.Devices, nil
}

// WriteDevices replaces devices.json.
func (h *Home) WriteDevices(ds []Device) error {
	if ds == nil {
		ds = []Device{}
	}
	b, err := json.MarshalIndent(devicesFile{Version: 1, Devices: ds}, "", "  ")
	if err != nil {
		return err
	}
	return h.WriteFile(DevicesFile, append(b, '\n'))
}

// strictJSON decodes exactly one JSON value with known fields only.
func strictJSON(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if d.More() {
		return errors.New("more than one JSON value")
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("text after the JSON value")
	}
	return nil
}

// ValidNodeID accepts what a Tailscale stable node ID looks like: letters
// and digits, as the label under localhost needs.
func ValidNodeID(id string) bool {
	if id == "" || len(id) > 63 {
		return false
	}
	for _, c := range id {
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9') {
			return false
		}
	}
	return true
}

// OpenLog opens a log file in the logs folder for appending, 0600.
func (h *Home) OpenLog(name string) (*os.File, error) {
	f, err := h.root.OpenFile(filepath.Join(LogsDir, name), os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !ownedByMe(fi) {
		f.Close()
		return nil, &UnsafeError{h.Path(filepath.Join(LogsDir, name)), "is not a log file of this user's"}
	}
	return f, nil
}
