package agent

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
)

// ownedFile records which release put a file into the data directory. slipway only ever
// replaces or removes files it placed there itself.
type ownedFile struct {
	App string `json:"app"`
	ID  string `json:"id"`
	Sum string `json:"sum,omitempty"` // of the file as released, to notice changes made here
	// Pending is the sum of the file that was being put in place. If slipway dies in between,
	// this tells its own half-finished work from a change made by somebody else.
	Pending string `json:"pending,omitempty"`
}

func (o ownedFile) same(b ownedFile) bool { return o.App == b.App && o.ID == b.ID }

func (c *Config) ownedPath() string { return filepath.Join(c.Dir, "plugins.json") }

func (c *Config) loadOwned() (map[string]ownedFile, error) {
	for _, path := range []string{c.ownedPath(), c.ownedPath() + ".backup"} {
		b, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out := map[string]ownedFile{}
		if json.Unmarshal(b, &out) == nil && out != nil {
			return out, nil
		}
	}
	// Nothing usable. Files that match a release are still recognised by their contents.
	return map[string]ownedFile{}, nil
}

func (c *Config) saveOwned(owned map[string]ownedFile) error {
	return errors.Join(writeJSON(c.ownedPath(), owned), writeJSON(c.ownedPath()+".backup", owned))
}

// foreign reports whether path exists in the data directory without being ours. A file with the
// very contents we would write is no conflict, whoever put it there.
func foreign(root fs.FS, path, src string) bool {
	now, _, err := sumFile(root, path)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	released, _, err2 := sumFile(os.DirFS(filepath.Dir(src)), filepath.Base(src))
	return err != nil || err2 != nil || now != released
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

// conflictError means the server needs tidying up. The release is not to blame.
type conflictError struct{ path string }

func (e *conflictError) Error() string {
	return e.path + " already exists and was not put there by this app; move it away first"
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
	for path, src := range files {
		if o, ours := owned[path]; (!ours || o.App != in.App) && foreign(os.DirFS(c.Data), path, src) {
			return &conflictError{filepath.Join(c.Data, path)}
		}
	}
	return nil
}

// syncPlugins makes the data directory match set. It runs only while the host program is
// stopped. Files of the previous version go away, so Shop-1.jar never stays beside Shop-2.jar.
func (c *Config) syncPlugins(set map[string]Installed, note func(string, ...any)) error {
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

	for path, o := range owned {
		now, _, err := sumFile(root.FS(), path)
		if o.Pending != "" && err == nil && now == o.Pending {
			o.Sum = o.Pending
		}
		if o.Pending = ""; o.Sum == "" && o.ID != "" {
			o.Sum = c.releasedSum(o, path) // lists written by older versions have no sums
		}
		owned[path] = o
	}

	next, src := map[string]ownedFile{}, map[string]string{}
	for _, p := range c.Plugins {
		in, ok := set[p.App]
		if !ok {
			continue
		}
		if !c.intact(in) { // its files in the data directory are still good
			found := false
			for path, o := range owned {
				if o.same(ownedFile{App: p.App, ID: in.ID}) {
					next[path], found = o, true
				}
			}
			if !found {
				return fmt.Errorf("the files of %s %s are missing", p.App, in.Version)
			}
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
			// Again, right before writing: the release may have been downloaded hours ago.
			if _, ours := owned[path]; !ours && foreign(root.FS(), path, from) {
				return &conflictError{filepath.Join(c.Data, path)}
			}
			sum, _, err := sumFile(os.DirFS(filepath.Dir(from)), filepath.Base(from))
			if err != nil {
				return err
			}
			next[path], src[path] = ownedFile{App: p.App, ID: in.ID, Sum: sum}, from
		}
	}
	// Claim everything first, so a crash halfway never leaves a file nobody owns.
	all := map[string]ownedFile{}
	for path, o := range owned {
		all[path] = ownedFile{App: o.App, Sum: o.Sum}
		if next[path].same(o) {
			all[path] = o
		}
	}
	for path, o := range next {
		claim := all[path]
		if claim.App = o.App; !claim.same(o) {
			claim.Pending = o.Sum
		}
		all[path] = claim
	}
	if err := c.saveOwned(all); err != nil {
		return err
	}
	for path := range all {
		if _, ok := next[path]; ok {
			continue
		}
		var err error
		now, _, herr := sumFile(root.FS(), path)
		if errors.Is(herr, os.ErrNotExist) {
			continue
		}
		if herr != nil || now != all[path].Sum {
			// Changed here, unreadable, or not known to be ours for certain.
			aside := spare(root, path, ".slipway-old")
			note("%s was changed on this server and is no longer part of a release; it is now %s", path, aside)
			err = root.Rename(path, aside)
		} else {
			err = root.Remove(path)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	for path, o := range next {
		if src[path] == "" {
			continue
		}
		now, text, err := sumFile(root.FS(), path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			now, text = "unreadable", false // put it aside like any other changed file
		}
		if err == nil && all[path].same(o) {
			next[path] = all[path]
			continue
		}
		released := o.Sum
		// Three versions meet here: the one released before, the one on this server, and the new
		// one. Changes made on the server are never thrown away.
		before, to := all[path].Sum, path
		switch {
		case now == released:
			continue
		case now == "" || now == before: // missing, or not changed here
		case released == before: // changed here, but not by the new release
			continue
		case text: // such as a config file: the server's version stays in use
			to = spare(root, path, ".slipway-new")
			if offered, _, err := sumFile(root.FS(), path+".slipway-new"); err == nil && offered == released {
				continue // already offered
			}
			note("%s was changed on this server and stays as it is; the new version is %s", path, to)
		default: // such as a jar: an old one would break the update
			aside := spare(root, path, ".slipway-old")
			note("%s was changed on this server and is replaced; the old one is %s", path, aside)
			if err := root.Rename(path, aside); err != nil {
				return err
			}
		}
		if err := place(root, src[path], to); err != nil {
			return err
		}
	}
	// The files must be on disk before the list says they are.
	var written []string
	folders := map[string]bool{}
	for path := range next {
		if src[path] == "" {
			continue
		}
		full := filepath.Join(c.Data, path)
		if _, err := os.Stat(full); err == nil {
			written = append(written, full)
		}
		folders[filepath.Dir(full)] = true
	}
	for dir := range folders {
		written = append(written, dir)
	}
	if err := flush(written); err != nil {
		return err
	}
	return c.saveOwned(next)
}

// spare returns path with suffix, or with a number behind it if that exists: nothing that was put
// aside is ever overwritten.
func spare(root *os.Root, path, suffix string) string {
	dir, base := filepath.Split(path)
	if len(base) > 200 { // file systems allow 255 bytes
		base = strings.ToValidUTF8(base[:200], "")
	}
	name := dir + base + suffix
	try := name
	for n := 2; n < 10000; n++ {
		if _, err := root.Lstat(try); err != nil { // free, or beyond help: then renaming reports it
			return try
		}
		try = fmt.Sprintf("%s.%d", name, n)
	}
	return try
}

// releasedSum looks up what a file was like in the release that put it there.
func (c *Config) releasedSum(o ownedFile, path string) string {
	for _, p := range c.Plugins {
		if rel, err := filepath.Rel(p.To, path); p.App == o.App && err == nil && filepath.IsLocal(rel) {
			sum, _, _ := sumFile(os.DirFS(c.files(Installed{App: o.App, ID: o.ID})), rel)
			return sum
		}
	}
	return ""
}

// sumFile hashes a file and tells whether it looks like text.
func sumFile(fsys fs.FS, path string) (sum string, text bool, err error) {
	f, err := fsys.Open(filepath.ToSlash(path))
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	head := make([]byte, 8000)
	n, err := io.ReadFull(f, head)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return "", false, err
	}
	h := sha256.New()
	h.Write(head[:n])
	_, err = io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), !bytes.Contains(head[:n], []byte{0}), err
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
	tmp := filepath.Join(filepath.Dir(dst), fmt.Sprintf(".slipway-%016x", rand.Uint64()))
	out, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err = errors.Join(err, out.Close()); err == nil {
		err = root.Rename(tmp, dst)
	}
	if err != nil {
		root.Remove(tmp)
	}
	return err
}
