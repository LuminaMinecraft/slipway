// Package bundle turns build output into a reproducible .tar.gz and unpacks it safely.
package bundle

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/LuminaMinecraft/slipway/internal/release"
)

// File copies From (a path or glob inside the project) to To inside the release.
//   - To empty: keep the same path.
//   - To ending in "/", or a glob with several matches: place matches inside that directory.
//   - From a directory: its contents land at To.
type File struct {
	From string `json:"from"`
	To   string `json:"to,omitempty"`
}

type entry struct{ src, dst string }

// Pack writes the archive and returns the total size of its contents. The same input always
// produces the same bytes: no timestamps, owners or directory order leak in.
//
// Files that usually hold secrets, and .git, are left out unless they are named exactly in
// files. note is told about each.
func Pack(w io.Writer, root string, files []File, note func(string)) (int64, error) {
	entries, err := collect(root, files, note)
	if err != nil {
		return 0, err
	}
	gz, _ := gzip.NewWriterLevel(w, gzip.BestCompression)
	tw := tar.NewWriter(gz)
	var total int64
	for _, e := range entries {
		n, err := add(tw, e)
		if err != nil {
			return 0, fmt.Errorf("pack %s: %w", e.dst, err)
		}
		total += n
	}
	return total, errors.Join(tw.Close(), gz.Close())
}

var secretNames = map[string]bool{
	".env": true, ".npmrc": true, ".netrc": true, ".pypirc": true, ".git-credentials": true,
	"id_rsa": true, "id_ecdsa": true, "id_ed25519": true,
}

var pemKey = regexp.MustCompile(`-----BEGIN ([A-Z0-9]+ )*PRIVATE KEY-----`)

// secret judges a file by its name, and by whether it starts like a private key.
func secret(root, path string) bool {
	path = filepath.ToSlash(path)
	if strings.Contains("/"+path, "/node_modules/") {
		return false // published by others, so it holds none of your secrets
	}
	name := path[strings.LastIndex(path, "/")+1:]
	if kind, ok := strings.CutPrefix(name, ".env."); ok {
		return kind != "example" && kind != "sample" && kind != "template"
	}
	if secretNames[name] {
		return true
	}
	f, err := os.Open(filepath.Join(root, path))
	if err != nil {
		return false // reported when it is packed
	}
	defer f.Close()
	head := make([]byte, 4096)
	n, _ := io.ReadFull(f, head)
	return pemKey.Match(head[:n])
}

func collect(root string, files []File, note func(string)) ([]entry, error) {
	byDst := map[string]string{}
	put := func(src, dst string) error {
		dst = path.Clean(filepath.ToSlash(dst))
		if !filepath.IsLocal(dst) || dst == "." {
			return fmt.Errorf("%q is outside the release", dst)
		}
		if old, ok := byDst[dst]; ok && old != src {
			return fmt.Errorf("%s and %s would both be packed as %s", old, src, dst)
		}
		byDst[dst] = src
		return nil
	}
	for _, f := range files {
		if !filepath.IsLocal(f.From) {
			return nil, fmt.Errorf("files: %q must be inside the project", f.From)
		}
		matches, err := filepath.Glob(filepath.Join(root, f.From))
		if err != nil {
			return nil, fmt.Errorf("files: %q: %w", f.From, err)
		}
		if len(matches) == 0 {
			return nil, fmt.Errorf("files: nothing matches %q (did the build run?)", f.From)
		}
		for _, src := range matches {
			if rel, _ := filepath.Rel(root, src); rel != filepath.Clean(f.From) && (secret(root, rel) || rel == ".git") {
				note(rel)
				continue
			}
			dst := f.To
			if dst == "" {
				if dst, err = filepath.Rel(root, src); err != nil {
					return nil, err
				}
			} else if strings.HasSuffix(dst, "/") && dst != "./" || len(matches) > 1 {
				dst = path.Join(dst, filepath.Base(src))
			}
			info, err := os.Stat(src)
			if err != nil {
				return nil, err
			}
			if !info.IsDir() {
				if real, err := filepath.EvalSymlinks(src); err == nil {
					src = real
				}
				if err := put(src, dst); err != nil {
					return nil, err
				}
				continue
			}
			err = filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.Name() == ".git" && p != src {
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				if d.IsDir() {
					return nil
				}
				if inProject, _ := filepath.Rel(root, p); secret(root, inProject) {
					note(inProject)
					return nil
				}
				rel, err := filepath.Rel(src, p)
				if err != nil {
					return err
				}
				return put(p, path.Join(dst, filepath.ToSlash(rel)))
			})
			if err != nil {
				return nil, err
			}
		}
	}
	if len(byDst) == 0 {
		return nil, errors.New("files: the release would be empty")
	}
	out := make([]entry, 0, len(byDst))
	for dst, src := range byDst {
		out = append(out, entry{src, dst})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].dst < out[j].dst })
	return out, nil
}

func add(tw *tar.Writer, e entry) (int64, error) {
	info, err := os.Lstat(e.src)
	if err != nil {
		return 0, err
	}
	h := &tar.Header{Name: e.dst, Mode: 0o644, ModTime: time.Unix(0, 0), Format: tar.FormatPAX}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		link, err := os.Readlink(e.src)
		if err != nil {
			return 0, err
		}
		if err := checkLink(e.dst, link); err != nil {
			return 0, err
		}
		h.Typeflag, h.Linkname = tar.TypeSymlink, link
		return 0, tw.WriteHeader(h)
	case !info.Mode().IsRegular():
		return 0, errors.New("not a regular file")
	}
	if info.Mode()&0o111 != 0 {
		h.Mode = 0o755
	}
	if release.IsPrivateKeyFile(e.src) {
		return 0, errors.New("this is your private signing key; keep it outside the project")
	}
	h.Typeflag, h.Size = tar.TypeReg, info.Size()
	if err := tw.WriteHeader(h); err != nil {
		return 0, err
	}
	f, err := os.Open(e.src)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return io.Copy(tw, f)
}

func checkLink(name, target string) error {
	if filepath.IsAbs(target) || !filepath.IsLocal(path.Join(path.Dir(name), target)) {
		return fmt.Errorf("symlink %s -> %s leaves the release", name, target)
	}
	return nil
}

// Unpack extracts into dest, which must exist. os.Root makes escaping dest impossible even
// through symlinks, and limit bounds the extracted size.
func Unpack(r io.Reader, dest string, limit int64) error {
	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := path.Clean(h.Name)
		if !filepath.IsLocal(name) {
			return fmt.Errorf("archive entry %q leaves the release", h.Name)
		}
		if dir := path.Dir(name); dir != "." {
			if err := root.MkdirAll(dir, 0o755); err != nil {
				return err
			}
		}
		switch h.Typeflag {
		case tar.TypeReg:
			if limit -= h.Size; limit < 0 {
				return errors.New("archive is larger than its manifest says")
			}
			f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, fs.FileMode(h.Mode&0o755))
			if err != nil {
				return err
			}
			_, err = io.Copy(f, tr)
			if err := errors.Join(err, f.Close()); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := checkLink(name, h.Linkname); err != nil {
				return err
			}
			if err := root.Symlink(h.Linkname, name); err != nil {
				return err
			}
		default:
			return fmt.Errorf("archive entry %q has an unsupported type", h.Name)
		}
	}
}
