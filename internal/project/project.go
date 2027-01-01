// Package project is the build side: slipway.json, packing and publishing.
package project

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/LuminaMinecraft/slipway/internal/bundle"
	"github.com/LuminaMinecraft/slipway/internal/release"
	"github.com/LuminaMinecraft/slipway/internal/store"
)

const FileName = "slipway.json"

// Project is slipway.json.
type Project struct {
	App    string        `json:"app"`
	Store  string        `json:"store,omitempty"`
	Target string        `json:"target,omitempty"` // "any" for portable apps; default is this machine
	Build  []string      `json:"build,omitempty"`  // shell commands, run in order
	Files  []bundle.File `json:"files,omitempty"`
	Run    *release.Run  `json:"run,omitempty"` // leave out for plugins and libraries
	// Registry commands publish a library to npm, crates.io, PyPI, Maven and so on.
	Registry []string `json:"registry,omitempty"`
	// OldKeys are public keys used before the current signing key. They are only needed while
	// rotating, to read what is already in the store.
	OldKeys []string `json:"oldKeys,omitempty"`

	hint string // what Init could not work out
}

// Signer signs new documents and knows which keys to accept when reading existing ones.
type Signer struct {
	key     ed25519.PrivateKey
	trusted []ed25519.PublicKey
}

func (p *Project) Signer(key ed25519.PrivateKey) (Signer, error) {
	s := Signer{key, []ed25519.PublicKey{key.Public().(ed25519.PublicKey)}}
	for _, k := range p.OldKeys {
		pub, err := release.ParsePublic(k)
		if err != nil {
			return s, fmt.Errorf("oldKeys: %w", err)
		}
		s.trusted = append(s.trusted, pub)
	}
	return s, nil
}

func Load(dir string) (*Project, error) {
	b, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		return nil, err
	}
	var p Project
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("%s: %w", FileName, err)
	}
	return &p, p.validate()
}

func (p *Project) validate() error {
	err := release.CheckApp(p.App)
	if p.Run != nil {
		err = errors.Join(err, p.Run.Validate())
	}
	if len(p.Files) == 0 && len(p.Registry) == 0 {
		err = errors.Join(err, errors.New("set files, registry or both"))
	}
	if err != nil {
		return fmt.Errorf("%s: %w", FileName, err)
	}
	return nil
}

// shell runs the project's own commands.
func shell(ctx context.Context, dir string, env, lines []string) error {
	// slipway's secrets are not for build tools: any npm or cargo dependency could read them.
	var full []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "SLIPWAY_") {
			full = append(full, kv)
		}
	}
	env = append(full, env...)
	for _, line := range lines {
		fmt.Fprintln(os.Stderr, "$", line)
		c := exec.CommandContext(ctx, "sh", "-c", line)
		c.Dir, c.Env, c.Stdout, c.Stderr = dir, env, os.Stderr, os.Stderr
		if err := c.Run(); err != nil {
			return fmt.Errorf("command %q: %w", line, err)
		}
	}
	return nil
}

// PublishRegistry hands a library to its language's own registry.
func (p *Project) PublishRegistry(ctx context.Context, dir, version, channel string) error {
	if err := errors.Join(release.CheckVersion(version), release.CheckChannel(channel)); err != nil {
		return err
	}
	if len(p.Registry) == 0 {
		return nil
	}
	// npm and others upload the whole folder unless told otherwise.
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "node_modules") {
			return filepath.SkipDir
		}
		if d.Type().IsRegular() && release.IsPrivateKeyFile(path) {
			return fmt.Errorf("%s is your private signing key and could be uploaded; move it out of the project", path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return shell(ctx, dir, []string{"VERSION=" + version, "CHANNEL=" + channel}, p.Registry)
}

// piece is written next to each archive so that archives built on different machines can be
// published together as one version.
type piece struct {
	App      string           `json:"app"`
	Version  string           `json:"version"`
	Commit   string           `json:"commit,omitempty"`
	Run      *release.Run     `json:"run,omitempty"`
	Artifact release.Artifact `json:"artifact"`
}

// Pack builds the project for one target and writes the archive into out.
func (p *Project) Pack(ctx context.Context, dir, version, target, out string, build bool) (string, error) {
	if err := release.CheckVersion(version); err != nil {
		return "", err
	}
	if len(p.Files) == 0 {
		return "", errors.New("nothing to pack: files is empty")
	}
	if target == "" {
		target = p.Target
	}
	if target == "" {
		target = release.HostTarget()
	}
	goos, arch, _ := strings.Cut(target, "/")
	if build {
		env := []string{"VERSION=" + version}
		if target != release.AnyTarget {
			env = append(env, "TARGET_OS="+goos, "TARGET_ARCH="+arch, "GOOS="+goos, "GOARCH="+arch)
		}
		if err := shell(ctx, dir, env, p.Build); err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return "", err
	}
	name := strings.NewReplacer("/", "-", "+", "_").Replace(p.App+"-"+version+"-"+target) + ".tar.gz"
	path := filepath.Join(out, name)
	f, err := os.Create(path)
	if err != nil {
		return "", err
	}
	leftOut := 0
	unpacked, err := bundle.Pack(f, dir, p.Files, func(path string) {
		if leftOut++; leftOut <= 10 {
			fmt.Fprintf(os.Stderr, "note: %s may hold secrets and is left out; to ship it anyway, name it in files\n", path)
		}
	})
	if leftOut > 10 {
		fmt.Fprintf(os.Stderr, "note: and %d more files like these\n", leftOut-10)
	}
	if err := errors.Join(err, f.Close()); err != nil {
		os.Remove(path)
		return "", err
	}
	sum, size, err := hashFile(path)
	if err != nil {
		return "", err
	}
	pc := piece{App: p.App, Version: version, Commit: commit(dir), Run: p.Run, Artifact: release.Artifact{
		Target: target, File: name, SHA256: sum, Size: size, Unpacked: unpacked,
	}}
	b, err := json.MarshalIndent(pc, "", "  ")
	if err != nil {
		return "", err
	}
	return path, os.WriteFile(path+".json", b, 0o644)
}

func commit(dir string) string {
	c := exec.Command("git", "rev-parse", "HEAD")
	c.Dir = dir
	b, err := c.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), n, err
}

// Publish signs and uploads every archive of version found in from, then moves the channels.
// Running it again after a failure is safe: identical, already published files are accepted.
func (p *Project) Publish(ctx context.Context, s store.Store, key Signer, version, from string, channels []string) error {
	found, err := filepath.Glob(filepath.Join(from, "*.tar.gz.json"))
	if err != nil {
		return err
	}
	m := release.Manifest{Schema: release.Schema, App: p.App, Version: version, Created: time.Now().UTC()}
	var files []string
	for _, path := range found {
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var pc piece
		if err := json.Unmarshal(b, &pc); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if pc.App != p.App || pc.Version != version {
			continue
		}
		archive := strings.TrimSuffix(path, ".json")
		sum, size, err := hashFile(archive)
		if err != nil {
			return err
		}
		if sum != pc.Artifact.SHA256 || size != pc.Artifact.Size || filepath.Base(archive) != pc.Artifact.File {
			return fmt.Errorf("%s changed after it was packed", archive)
		}
		if len(files) > 0 && (!reflect.DeepEqual(m.Run, pc.Run) || m.Commit != pc.Commit) {
			return fmt.Errorf("%s was packed from a different commit or configuration", archive)
		}
		m.Run, m.Commit = pc.Run, pc.Commit
		m.Artifacts = append(m.Artifacts, pc.Artifact)
		files = append(files, archive)
	}
	if len(files) == 0 {
		return fmt.Errorf("no packed archives of %s %s in %s; run slipway pack first", p.App, version, from)
	}
	for _, c := range channels { // before uploading anything; move checks again
		_, now, err := readPointer(ctx, s, key, p.App, c)
		if err != nil {
			return err
		}
		if err := mayMove(ctx, s, key, now, p.App, version); err != nil {
			return err
		}
	}
	doc, err := release.Seal(release.KindManifest, m, key.key)
	if err != nil {
		return err
	}
	err = s.Publish(ctx, p.App, version, doc, files)
	if errors.Is(err, store.ErrExists) {
		old, _, oerr := openManifest(ctx, s, key, p.App, version)
		if oerr != nil {
			return oerr
		}
		if !reflect.DeepEqual(old.Artifacts, m.Artifacts) || !reflect.DeepEqual(old.Run, m.Run) {
			return fmt.Errorf("%s %s is already published with different contents; use a new version", p.App, version)
		}
		err = nil
	}
	if err != nil {
		return err
	}
	return move(ctx, s, key, p.App, version, channels, true)
}

// readPointer returns a channel's current pointer, or nil if the channel does not exist yet.
func readPointer(ctx context.Context, s store.Reader, key Signer, app, channel string) ([]byte, *release.Pointer, error) {
	doc, err := s.Pointer(ctx, app, channel)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("channel %s: %w", channel, err)
	}
	var p release.Pointer
	if _, err := release.Open(release.KindPointer, doc, key.trusted, &p); err != nil {
		return nil, nil, fmt.Errorf("channel %s: %w", channel, err)
	}
	return doc, &p, nil
}

// mayMove refuses a publish that would take a channel backwards, such as re-running an old CI
// job or tagging a hotfix for an old line. Going back is what Promote is for.
func mayMove(ctx context.Context, s store.Reader, key Signer, now *release.Pointer, app, version string) error {
	if now == nil || now.Version == version {
		return nil
	}
	order, known := release.Compare(version, now.Version)
	if !known { // not semver: an existing version that is older than the current one is a re-run
		mine, _, err := openManifest(ctx, s, key, app, version)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		current, _, err2 := openManifest(ctx, s, key, app, now.Version)
		if err := errors.Join(err, err2); err != nil {
			return err
		}
		if order = mine.Created.Compare(current.Created); order == 0 {
			order = -1 // cannot tell, so a person has to
		}
	}
	if order < 0 {
		return fmt.Errorf("%s is on %s, which is newer than %s; to go back on purpose, use slipway promote, or publish to another channel", now.Channel, now.Version, version)
	}
	return nil
}

func openManifest(ctx context.Context, s store.Reader, key Signer, app, version string) (m release.Manifest, sum string, err error) {
	doc, err := s.Manifest(ctx, app, version)
	if err != nil {
		return m, "", fmt.Errorf("%s %s: %w", app, version, err)
	}
	sum, err = release.Open(release.KindManifest, doc, key.trusted, &m)
	if err == nil && (m.App != app || m.Version != version) {
		err = fmt.Errorf("store returned %s %s instead of %s %s", m.App, m.Version, app, version)
	}
	return m, sum, err
}

// Promote points channels at a published version. The files are not rebuilt or re-uploaded.
// Promoting an older version is how a whole fleet is rolled back.
func Promote(ctx context.Context, s store.Store, key Signer, app, version string, channels []string) error {
	return move(ctx, s, key, app, version, channels, false)
}

func move(ctx context.Context, s store.Store, key Signer, app, version string, channels []string, forwardOnly bool) error {
	for _, c := range channels {
		if err := release.CheckChannel(c); err != nil {
			return err
		}
	}
	_, sum, err := openManifest(ctx, s, key, app, version)
	if err != nil {
		return err
	}
	for _, c := range channels {
		for attempt := 0; ; attempt++ {
			err := moveOne(ctx, s, key, app, version, sum, c, forwardOnly)
			if err == nil {
				break
			}
			if !errors.Is(err, store.ErrConflict) || attempt == 5 {
				return fmt.Errorf("channel %s: %w", c, err)
			}
			time.Sleep(time.Duration(attempt+1) * 200 * time.Millisecond)
		}
	}
	return nil
}

func moveOne(ctx context.Context, s store.Store, key Signer, app, version, sum, channel string, forwardOnly bool) error {
	old, now, err := readPointer(ctx, s, key, app, channel)
	if err != nil {
		return err
	}
	// Counting up from the pointer just read is what lets the store notice a second publisher.
	// A new channel starts at the time instead, in case the store was wiped: servers remember
	// the highest number they have seen.
	seq := time.Now().Truncate(time.Minute).UnixMilli()
	if now != nil {
		seq = now.Seq + 1
	}
	if forwardOnly {
		if err := mayMove(ctx, s, key, now, app, version); err != nil {
			return err
		}
	}
	doc, err := release.Seal(release.KindPointer, release.Pointer{
		Schema: release.Schema, App: app, Channel: channel, Version: version, Manifest: sum, Seq: seq,
	}, key.key)
	if err != nil {
		return err
	}
	return s.SetPointer(ctx, app, channel, old, seq, doc)
}
