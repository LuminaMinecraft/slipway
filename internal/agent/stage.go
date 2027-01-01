package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/LuminaMinecraft/slipway/internal/bundle"
	"github.com/LuminaMinecraft/slipway/internal/release"
	"github.com/LuminaMinecraft/slipway/internal/store"
)

// staged is what an update check found.
type staged struct {
	want map[string]Installed        // verified versions that differ from the active ones
	seq  map[string]map[string]int64 // app -> channel -> newest pointer
	errs map[string]error
}

// stage checks every followed app and downloads what is new. It changes nothing that is running,
// and one unreachable or broken app does not hold back the others.
func (c *Config) stage(ctx context.Context, st *State, repair bool) staged {
	out := staged{map[string]Installed{}, map[string]map[string]int64{}, map[string]error{}}
	for _, f := range c.follows() {
		var broken error
		if a := st.app(f.App).Active; repair && a != nil && !c.intact(*a) {
			broken = c.reinstall(ctx, f, *a)
		}
		in, seq, err := c.stageOne(ctx, st, f)
		if err == nil && broken != nil {
			err = fmt.Errorf("the files of %s are damaged and could not be replaced: %w", st.app(f.App).Active.Version, broken)
		}
		if seq > 0 {
			out.seq[f.App] = map[string]int64{f.Channel: seq}
		}
		if err != nil {
			out.errs[f.App] = err
		} else if in != nil {
			out.want[f.App] = *in
		}
	}
	return out
}

// reinstall brings back the files of a release that is in use but damaged or deleted.
func (c *Config) reinstall(ctx context.Context, f *Follow, in Installed) error {
	m, _, err := c.fetchManifest(ctx, f, in.Version)
	if err != nil {
		return err
	}
	got, err := c.install(ctx, f, m)
	if err == nil && got.ID != in.ID {
		err = errors.New("the store now holds something else under this version")
	}
	return err
}

func (c *Config) fetchManifest(ctx context.Context, f *Follow, version string) (m release.Manifest, sum string, err error) {
	doc, err := c.stores[f.Store].Manifest(ctx, f.App, version)
	if err != nil {
		return m, "", fmt.Errorf("%s: %w", version, err)
	}
	sum, err = release.Open(release.KindManifest, doc, c.keys, &m)
	if err == nil && (m.App != f.App || m.Version != version) {
		err = fmt.Errorf("store returned the manifest of %s %s", m.App, m.Version)
	}
	return m, sum, err
}

func (c *Config) stageOne(ctx context.Context, st *State, f *Follow) (*Installed, int64, error) {
	s, app := c.stores[f.Store], st.app(f.App)
	version, sum := f.Pin, ""
	var seq int64
	if version == "" {
		doc, err := s.Pointer(ctx, f.App, f.Channel)
		if errors.Is(err, store.ErrNotFound) && !c.hasToken {
			err = fmt.Errorf("%w (nothing published yet? a private repository also needs SLIPWAY_TOKEN)", err)
		}
		if err != nil {
			return nil, 0, fmt.Errorf("channel %s: %w", f.Channel, err)
		}
		var p release.Pointer
		if _, err := release.Open(release.KindPointer, doc, c.keys, &p); err != nil {
			return nil, 0, err
		}
		if p.App != f.App || p.Channel != f.Channel {
			return nil, 0, fmt.Errorf("store returned the pointer of %s/%s", p.App, p.Channel)
		}
		if p.Seq < app.Seq[f.Channel] {
			return nil, 0, fmt.Errorf("channel %s went back in time; refusing a replayed pointer", f.Channel)
		}
		version, sum, seq = p.Version, p.Manifest, p.Seq
	}
	if app.Active != nil && app.Active.Version == version {
		return nil, seq, nil
	}
	if why, bad := app.Bad[version]; bad {
		return nil, seq, fmt.Errorf("%s is blocked: %s", version, why)
	}
	if t := st.Trial; t != nil {
		if in, ok := t.Set[f.App]; ok && in.Version == version && c.intact(in) {
			return &in, seq, nil // already downloaded
		}
	}
	m, got, err := c.fetchManifest(ctx, f, version)
	if err != nil {
		return nil, seq, err
	}
	if sum != "" && got != sum {
		return nil, seq, fmt.Errorf("manifest of %s does not match its channel", version)
	}
	if isService := c.Service == f; isService != (m.Run != nil) {
		if isService {
			return nil, seq, fmt.Errorf("%s has no run section, so it cannot be a service", version)
		}
		return nil, seq, fmt.Errorf("%s is a service, not a plugin", version)
	}
	in, err := c.install(ctx, f, m)
	if err == nil && c.Service != f {
		err = c.checkConflicts(*in, f.To)
	}
	return in, seq, err
}

// install downloads, verifies and unpacks a release. Nothing is unpacked before its hash
// matches the signed manifest, and the final directory appears in one step.
func (c *Config) install(ctx context.Context, f *Follow, m release.Manifest) (*Installed, error) {
	a, err := m.For(release.HostTarget())
	if err != nil {
		return nil, err
	}
	in := &Installed{App: m.App, Version: m.Version, ID: m.Version + "-" + a.SHA256[:12]}
	if c.intact(*in) {
		return in, nil
	}
	if err := os.RemoveAll(c.home(*in)); err != nil { // damaged leftovers, if any
		return nil, err
	}
	parent := filepath.Dir(c.home(*in))
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp(parent, ".new-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	if err := os.Chmod(tmp, 0o755); err != nil {
		return nil, err
	}
	body, err := c.stores[f.Store].Artifact(ctx, m.App, m.Version, a.File)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	archive, err := os.Create(filepath.Join(tmp, "archive"))
	if err != nil {
		return nil, err
	}
	defer archive.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(archive, h), io.LimitReader(body, a.Size+1))
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", a.File, err)
	}
	if n != a.Size || hex.EncodeToString(h.Sum(nil)) != a.SHA256 {
		return nil, fmt.Errorf("%s does not match its signed hash", a.File)
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	files := filepath.Join(tmp, "files")
	if err := os.Mkdir(files, 0o755); err != nil {
		return nil, err
	}
	if err := bundle.Unpack(archive, files, a.Unpacked); err != nil {
		return nil, fmt.Errorf("unpack %s: %w", a.File, err)
	}
	if err := errors.Join(os.Remove(archive.Name()), writeJSON(filepath.Join(tmp, "release.json"), m)); err != nil {
		return nil, err
	}
	// Without this, a power cut could leave an installed release with empty files.
	if err := flushTree(tmp); err != nil {
		return nil, err
	}
	return in, rename(tmp, c.home(*in))
}

// prune deletes releases that are neither running, on trial, nor the way back.
func (c *Config) prune(st *State, inUse ...map[string]Installed) {
	keep := map[string]bool{}
	for _, a := range st.Apps {
		for _, i := range []*Installed{a.Active, a.Previous} {
			if i != nil {
				keep[c.home(*i)] = true
			}
		}
	}
	copies := map[string]bool{}
	note := func(k *Kept) {
		if k != nil {
			for _, f := range k.Files {
				copies[c.keptPath(f.Sum)] = true
			}
		}
	}
	note(st.Settings)
	if st.Trial != nil {
		inUse = append(inUse, st.Trial.Set)
		note(st.Trial.Settings)
	}
	if st.Doubt != nil {
		for _, i := range st.Doubt.Undo {
			keep[c.home(i)] = true
		}
	}
	old, _ := filepath.Glob(c.keptPath("*"))
	for _, path := range old {
		if !copies[path] {
			os.Remove(path)
		}
	}
	for _, set := range inUse {
		for _, i := range set {
			keep[c.home(i)] = true
		}
	}
	dirs, _ := filepath.Glob(filepath.Join(c.Dir, "releases", "*", "*"))
	hidden, _ := filepath.Glob(filepath.Join(c.Dir, "releases", "*", ".new-*"))
	for _, d := range append(dirs, hidden...) {
		if !keep[d] && strings.HasPrefix(d, c.Dir) {
			os.RemoveAll(d)
		}
	}
}
