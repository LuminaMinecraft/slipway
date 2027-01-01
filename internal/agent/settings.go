package agent

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
)

// Kept remembers the settings files as they were before an update. A new version may convert
// them to a form that the version before cannot read.
type Kept struct {
	From  string              `json:"from"` // what was in use then, as describe writes it
	Files map[string]KeptFile `json:"files"`
}

type KeptFile struct {
	Sum  string      `json:"sum"` // also the name of the copy
	Mode fs.FileMode `json:"mode"`
	// After is the sum once the new version was ready. A file that has changed since then was
	// edited by somebody, and stays.
	After string `json:"after,omitempty"`
}

func (c *Config) keptPath(sum string) string { return filepath.Join(c.Dir, "settings", sum) }

// settingsOf lists the settings files of the program in any of these sets.
func (c *Config) settingsOf(sets ...map[string]Installed) []string {
	all := map[string]bool{}
	add := func(paths []string) {
		for _, p := range paths {
			all[filepath.Clean(p)] = true
		}
	}
	if c.Service == nil {
		add(c.Run.Settings)
	} else {
		for _, set := range sets {
			if m, err := c.manifest(set[c.Service.App]); err == nil && m.Run != nil {
				add(m.Run.Settings)
			}
		}
	}
	return slices.Sorted(maps.Keys(all))
}

// keepSettings copies the settings files before set is started. A file that cannot be copied is
// no reason to hold back an update, only to say so.
func (a *agent) keepSettings(set map[string]Installed) *Kept {
	k := &Kept{From: describe(a.active()), Files: map[string]KeptFile{}}
	paths := a.cfg.settingsOf(a.active(), set)
	if len(paths) == 0 {
		return nil
	}
	root, err := os.OpenRoot(a.cfg.Data)
	if err != nil {
		a.log.Printf("cannot keep a copy of the settings: %v", err)
		return nil
	}
	defer root.Close()
	for _, path := range paths {
		f, err := a.cfg.keepFile(root, path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			a.log.Printf("cannot keep a copy of %s: %v", path, err)
			continue
		}
		k.Files[path] = f
	}
	return k
}

func (c *Config) keepFile(root *os.Root, path string) (k KeptFile, err error) {
	info, err := root.Lstat(path)
	if err != nil {
		return k, err
	}
	if !info.Mode().IsRegular() {
		return k, errors.New("it is not a regular file")
	}
	f, err := root.Open(path)
	if err != nil {
		return k, err
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		return k, err
	}
	sum := sha256.Sum256(b)
	k = KeptFile{Sum: hex.EncodeToString(sum[:]), Mode: info.Mode().Perm()}
	to := c.keptPath(k.Sum)
	if _, err := c.keptFile(k.Sum); err == nil {
		return k, nil
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return k, err
	}
	// Settings can hold passwords.
	if err := os.WriteFile(to+".tmp", b, 0o600); err != nil {
		return k, err
	}
	return k, errors.Join(flush([]string{to + ".tmp"}), rename(to+".tmp", to))
}

// keptFile reads a copy back, and refuses one that is damaged.
func (c *Config) keptFile(sum string) ([]byte, error) {
	b, err := os.ReadFile(c.keptPath(sum))
	if err != nil {
		return nil, err
	}
	if got := sha256.Sum256(b); hex.EncodeToString(got[:]) != sum {
		return nil, errors.New("the copy is damaged")
	}
	return b, nil
}

// settle notes what a version that works made of the settings.
func (c *Config) settle(k *Kept) {
	if k == nil {
		return
	}
	for path, f := range k.Files {
		f.After, _, _ = sumFile(os.DirFS(c.Data), path)
		k.Files[path] = f
	}
}

// undoSettings ends a trial that did not work out.
func (a *agent) undoSettings(t *Trial) {
	if t != nil && t.Settings != nil {
		a.putBack(t.Settings, true)
		t.Settings = nil
	}
}

// settingsFor puts the settings back if set is what was in use before the last update.
func (a *agent) settingsFor(set map[string]Installed) {
	if k := a.st.Settings; k != nil && k.From == describe(set) {
		a.putBack(k, false)
	}
}

// putBack restores settings files. All of them right after a failed trial, otherwise only those
// that nobody has edited since the update. What is replaced stays beside them.
func (a *agent) putBack(k *Kept, all bool) {
	root, err := os.OpenRoot(a.cfg.Data)
	if err != nil {
		a.log.Printf("cannot put the settings back: %v", err)
		return
	}
	defer root.Close()
	for _, path := range slices.Sorted(maps.Keys(k.Files)) {
		f := k.Files[path]
		now, _, err := sumFile(root.FS(), path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			now = "unreadable"
		}
		if now == f.Sum {
			continue
		}
		old, err := a.cfg.keptFile(f.Sum)
		if err == nil && !all && now != f.After {
			var beside string
			if beside, err = setBeside(root, path, old, f.Sum, f.Mode); err == nil {
				a.log.Printf("%s was changed since the update and stays as it is; from before the update there is %s", path, beside)
				a.notify("%s was changed since the update and stays as it is; from before the update there is %s", path, beside)
				continue
			}
		}
		beside := ""
		if err == nil && now != "" {
			// A copy first: at no moment may the file be missing, or the app writes a new one.
			var b []byte
			if b, err = readIn(root, path); err == nil {
				beside, err = setBeside(root, path, b, now, f.Mode)
			}
		}
		if err == nil {
			err = writeIn(root, path, old, f.Mode)
		}
		if err != nil {
			a.log.Printf("cannot put back %s: %v", path, err)
			a.notify("cannot put back %s: %v", path, err)
			continue
		}
		if beside != "" {
			beside = "; what it was last is " + beside
		}
		a.log.Printf("%s is again as it was before the update%s", path, beside)
	}
}

// setBeside writes b next to path, unless the same is already there.
func setBeside(root *os.Root, path string, b []byte, sum string, mode fs.FileMode) (string, error) {
	last := path + ".slipway-old"
	if now, _, err := sumFile(root.FS(), last); err == nil && now == sum {
		return last, nil
	}
	to := spare(root, path, ".slipway-old")
	return to, writeIn(root, to, b, mode)
}

func readIn(root *os.Root, path string) ([]byte, error) {
	f, err := root.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// writeIn replaces a file in one step.
func writeIn(root *os.Root, path string, b []byte, mode fs.FileMode) error {
	if err := root.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(path), fmt.Sprintf(".slipway-%016x", rand.Uint64()))
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, bytes.NewReader(b))
	if err = errors.Join(err, f.Chmod(mode), f.Sync(), f.Close()); err == nil {
		err = root.Rename(tmp, path)
	}
	if err != nil {
		root.Remove(tmp)
	}
	return err
}
