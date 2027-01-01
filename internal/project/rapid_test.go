package project

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/LuminaMinecraft/slipway/internal/bundle"
	"github.com/LuminaMinecraft/slipway/internal/release"
	"github.com/LuminaMinecraft/slipway/internal/store"
)

func TestRapid(t *testing.T) {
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
	for _, v := range []string{"buildA", "buildB"} {
		if err := ship(v); err != nil {
			t.Fatal(err)
		}
	}
	if err := ship("buildA"); err == nil {
		t.Error("re-running the old buildA CI job rolled every server back")

	}
}
