package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// ownedFile records which release put a file into the data directory. slipway only ever
// replaces or removes files it placed there itself.
type ownedFile struct {
	App string `json:"app"`
	ID  string `json:"id"`
}

func (c *Config) ownedPath() string { return filepath.Join(c.Dir, "plugins.json") }

func (c *Config) loadOwned() (map[string]ownedFile, error) {
	out := map[string]ownedFile{}
	b, err := os.ReadFile(c.ownedPath())
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	return out, json.Unmarshal(b, &out)
}

// pluginFiles maps data-directory paths to the files of one release.
func (c *Config) pluginFiles(in Installed, to string) (map[string]string, error) {
	out, base := map[string]string{}, c.files(in)
	return out, filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s: plugins may only contain regular files", d.Name())
		}
		rel, err := filepath.Rel(base, p)
		out[filepath.Join(to, rel)] = p
		return err
	})
}

func (c *Config) checkConflicts(in Installed, to string) error {
	owned, err := c.loadOwned()
	if err != nil {
		return err
	}
	files, err := c.pluginFiles(in, to)
	if err != nil {
		return err
	}
	for path := range files {
		o, ours := owned[path]
		if _, err := os.Lstat(filepath.Join(c.Data, path)); err == nil && (!ours || o.App != in.App) {
			return fmt.Errorf("%s already exists and was not put there by this app; move it away first", filepath.Join(c.Data, path))
		}
	}
	return nil
}

// syncPlugins makes the data directory match set. It runs only while the host program is
// stopped. Files of the previous version go away, so Shop-1.jar never stays beside Shop-2.jar.
func (c *Config) syncPlugins(set map[string]Installed) error {
	if len(c.Plugins) == 0 {
		return nil
	}
	owned, err := c.loadOwned()
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(c.Data)
	if err != nil {
		return err
	}
	defer root.Close()

	next, src := map[string]ownedFile{}, map[string]string{}
	for _, p := range c.Plugins {
		in, ok := set[p.App]
		if !ok {
			continue
		}
		files, err := c.pluginFiles(in, p.To)
		if err != nil {
			return err
		}
		for path, from := range files {
			if other, dup := next[path]; dup {
				return fmt.Errorf("%s and %s both contain %s", other.App, p.App, path)
			}
			next[path], src[path] = ownedFile{p.App, in.ID}, from
		}
	}
	// Claim everything first, so a crash halfway never leaves a file nobody owns.
	all := map[string]ownedFile{}
	for path, o := range owned {
		all[path] = ownedFile{App: o.App}
		if next[path] == o {
			all[path] = o
		}
	}
	for path, o := range next {
		if _, ok := all[path]; !ok {
			all[path] = ownedFile{App: o.App}
		}
	}
	if err := writeJSON(c.ownedPath(), all); err != nil {
		return err
	}
	for path := range all {
		if _, ok := next[path]; !ok {
			if err := root.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	for path, o := range next {
		if _, err := root.Lstat(path); err == nil && all[path] == o {
			continue
		}
		if err := place(root, src[path], path); err != nil {
			return err
		}
	}
	return writeJSON(c.ownedPath(), next)
}

func place(root *os.Root, src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := root.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := dst + ".slipway-tmp"
	out, err := root.Create(tmp)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err := errors.Join(err, out.Close()); err != nil {
		return err
	}
	return root.Rename(tmp, dst)
}
