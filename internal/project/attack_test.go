package project

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/LuminaMinecraft/slipway/internal/bundle"
	"github.com/LuminaMinecraft/slipway/internal/release"
	"github.com/LuminaMinecraft/slipway/internal/store"
)

func TestBuildCommandsCannotSeeSecrets(t *testing.T) {
	t.Setenv("SLIPWAY_SIGNING_KEY", "the-key")
	dir := t.TempDir()
	p := &Project{App: "x", Registry: []string{"env > out"}}
	if err := p.PublishRegistry(context.Background(), dir, "1", "stable"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "out")); strings.Contains(string(b), "the-key") {
		t.Error("npm/cargo scripts can read the signing key")
	}
}

func TestPublishNeverMovesAChannelBack(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	st := store.Dir(filepath.Join(dir, "store"))
	text, _, _ := release.NewKey()
	key, _ := release.ParsePrivate(text)
	p := &Project{App: "web", Files: []bundle.File{{From: "f"}}}
	s, _ := p.Signer(key)
	os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644)
	ship := func(v string) error {
		if _, err := p.Pack(ctx, dir, v, "any", filepath.Join(dir, "out"), false); err != nil {
			t.Fatal(err)
		}
		return p.Publish(ctx, st, s, v, filepath.Join(dir, "out"), []string{"stable"})
	}
	for _, v := range []string{"1.9.0", "1.10.0"} {
		if err := ship(v); err != nil {
			t.Fatal(err)
		}
	}
	if err := ship("1.9.0"); err == nil {
		t.Error("re-running the old 1.9.0 CI job rolled every server back")
	}
	if err := ship("1.9.1"); err == nil {
		t.Error("a hotfix for an old line replaced 1.10.0")
	}
	if err := ship("1.10.0"); err != nil {
		t.Errorf("retrying the current version: %v", err)
	}
	if err := Promote(ctx, st, s, "web", "1.9.0", []string{"stable"}); err != nil {
		t.Errorf("deliberate promote: %v", err)
	}
}

// overlap lets a second publisher finish while the first is still uploading.
type overlap struct {
	store.Dir
	during func()
}

func (o overlap) Publish(ctx context.Context, app, version string, m []byte, files []string) error {
	err := o.Dir.Publish(ctx, app, version, m, files)
	o.during()
	return err
}

func TestOverlappingPublishes(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	st := store.Dir(filepath.Join(dir, "store"))
	text, _, _ := release.NewKey()
	key, _ := release.ParsePrivate(text)
	p := &Project{App: "web", Files: []bundle.File{{From: "f"}}}
	s, _ := p.Signer(key)
	os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644)
	for i := range 9 {
		if _, err := p.Pack(ctx, dir, fmt.Sprintf("%d.0.0", i+1), "any", dir, false); err != nil {
			t.Fatal(err)
		}
	}
	stable := []string{"stable"}
	err := p.Publish(ctx, overlap{st, func() {
		if err := p.Publish(ctx, st, s, "2.0.0", dir, stable); err != nil {
			t.Fatal(err)
		}
	}}, s, "1.0.0", dir, stable)
	if err == nil {
		t.Error("the slower, older publish was not refused")
	}
	var wg sync.WaitGroup
	for i := 3; i <= 9; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); p.Publish(ctx, st, s, fmt.Sprintf("%d.0.0", i), dir, stable) }()
	}
	wg.Wait()
	if _, now, err := readPointer(ctx, st, s, "web", "stable"); err != nil || now.Version != "9.0.0" {
		t.Errorf("after seven publishes at once the channel is on %+v (%v), want 9.0.0", now, err)
	}
}
