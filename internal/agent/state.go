package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/LuminaMinecraft/slipway/internal/release"
)

// Installed is a verified release on disk.
type Installed struct {
	App     string `json:"app"`
	Version string `json:"version"`
	ID      string `json:"id"` // directory name: version plus content hash
}

// AppState is what is known about one app. Active is always a version that passed its checks.
type AppState struct {
	Active   *Installed        `json:"active,omitempty"`
	Previous *Installed        `json:"previous,omitempty"`
	Bad      map[string]string `json:"bad,omitempty"`     // version -> why it is blocked
	Seq      map[string]int64  `json:"seq,omitempty"`     // channel -> newest pointer seen
	Chances  map[string]int    `json:"chances,omitempty"` // version -> how often Doubt let it try again
}

// Trial is an update that has been verified but not proven to work. Attempts is saved before
// each start, so a release that takes the whole machine down is still caught.
type Trial struct {
	Set      map[string]Installed `json:"set"`
	Attempts int                  `json:"attempts"`
	Force    bool                 `json:"force,omitempty"`    // requested by a person: do not wait
	Solo     bool                 `json:"solo,omitempty"`     // retried after a failed batch: do not wait either
	Settings *Kept                `json:"settings,omitempty"` // while it runs: how the settings were before
}

// Probation watches a new version after its checks passed. Some releases start fine and fall
// over once real work arrives.
type Probation struct {
	Apps    []string  `json:"apps"`
	Since   time.Time `json:"since"`
	Crashes int       `json:"crashes"`
}

const (
	probationTime    = 10 * time.Minute
	probationCrashes = 3
)

type State struct {
	Apps      map[string]*AppState `json:"apps"`
	Trial     *Trial               `json:"trial,omitempty"`
	Probation *Probation           `json:"probation,omitempty"`
	Doubt     *Doubt               `json:"doubt,omitempty"`
	Settings  *Kept                `json:"settings,omitempty"` // from before the last update
	Solo      map[string]string    `json:"solo,omitempty"`     // app -> version still to be tried alone after a batch failed
}

func (s *State) app(name string) *AppState {
	a := s.Apps[name]
	if a == nil {
		a = &AppState{}
		s.Apps[name] = a
	}
	if a.Bad == nil {
		a.Bad = map[string]string{}
	}
	if a.Seq == nil {
		a.Seq = map[string]int64{}
	}
	if a.Chances == nil {
		a.Chances = map[string]int{}
	}
	return a
}

func statePath(dir string) string { return filepath.Join(dir, "state.json") }

func backupPath(dir string) string { return filepath.Join(dir, "state.backup.json") }

// LoadState reads state.json, or its backup if that is damaged or gone. Neither is a new server.
func LoadState(dir string) (*State, error) {
	s, err := readState(statePath(dir))
	if err == nil || errors.Is(err, os.ErrPermission) {
		return s, err
	}
	backup, berr := readState(backupPath(dir))
	if berr == nil {
		return backup, nil
	}
	if errors.Is(err, os.ErrNotExist) && errors.Is(berr, os.ErrNotExist) {
		return &State{Apps: map[string]*AppState{}}, nil
	}
	return s, err
}

func readState(path string) (*State, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	s := &State{}
	if err := json.Unmarshal(b, s); err != nil {
		return nil, fmt.Errorf("%s is damaged: %w", path, err)
	}
	if s.Apps == nil {
		return nil, fmt.Errorf("%s is damaged: it lists no apps", path)
	}
	for name, a := range s.Apps {
		if a == nil {
			return nil, fmt.Errorf("%s is damaged: nothing is known about %s", path, name)
		}
	}
	return s, nil
}

func (s *State) save(dir string) error {
	return errors.Join(writeJSON(statePath(dir), s), writeJSON(backupPath(dir), s))
}

// writeJSON replaces a file so that a crash or power cut leaves the old or the new version.
func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	// Readable for the service's user even if root ran the command.
	if err := errors.Join(err, f.Chmod(0o644), f.Sync(), f.Close()); err != nil {
		return err
	}
	return rename(tmp, path)
}

// rename also makes the new directory entry survive a power cut.
func rename(from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(to))
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// clone lets the update check work in the background without sharing memory.
func (s *State) clone() *State {
	b, _ := json.Marshal(s)
	c := &State{}
	_ = json.Unmarshal(b, c)
	if c.Apps == nil {
		c.Apps = map[string]*AppState{}
	}
	return c
}

var ErrLocked = errors.New("another slipway is already running here")

// lock makes sure one process owns the directory. The kernel releases it if we die.
func lock(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	// Wait a moment before giving up. A process that is just being started briefly holds copies
	// of all locks, so one can outlive its owner by an instant.
	for end := time.Now().Add(time.Second); ; time.Sleep(20 * time.Millisecond) {
		f, err := tryLock(dir, os.O_CREATE)
		if !errors.Is(err, ErrLocked) || time.Now().After(end) {
			return f, err
		}
	}
}

// inUse reports whether a slipway is running, without creating anything.
func inUse(dir string) bool {
	f, err := tryLock(dir, 0)
	if err == nil {
		f.Close()
	}
	return errors.Is(err, ErrLocked)
}

// tryLock opens the file read-only, so it does not matter which user created it.
func tryLock(dir string, flags int) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_RDONLY|flags, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, ErrLocked
	}
	return f, nil
}

func (c *Config) home(i Installed) string {
	return filepath.Join(c.Dir, "releases", i.App, i.ID)
}

func (c *Config) files(i Installed) string { return filepath.Join(c.home(i), "files") }

// intact reports whether an installed release can still be used.
func (c *Config) intact(i Installed) bool {
	m, err := c.manifest(i)
	info, statErr := os.Stat(c.files(i))
	return err == nil && statErr == nil && info.IsDir() && m.App == i.App && m.Version == i.Version
}

func (c *Config) manifest(i Installed) (m release.Manifest, err error) {
	b, err := os.ReadFile(filepath.Join(c.home(i), "release.json"))
	if err != nil {
		return m, err
	}
	return m, json.Unmarshal(b, &m)
}
