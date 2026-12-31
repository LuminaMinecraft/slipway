package project

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LuminaMinecraft/slipway/internal/bundle"
	"github.com/LuminaMinecraft/slipway/internal/release"
	"github.com/LuminaMinecraft/slipway/internal/store"
)

func TestPublishLifecycle(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	st := store.Dir(filepath.Join(dir, "store"))
	oldText, oldPub, _ := release.NewKey()
	newText, _, _ := release.NewKey()
	oldKey, _ := release.ParsePrivate(oldText)
	newKey, _ := release.ParsePrivate(newText)
	p := &Project{App: "web", Files: []bundle.File{{From: "f"}}}
	pack := func(v, body, out string) {
		t.Helper()
		os.WriteFile(filepath.Join(dir, "f"), []byte(body), 0o644)
		for _, target := range []string{"linux/amd64", "linux/arm64"} {
			if _, err := p.Pack(ctx, dir, v, target, filepath.Join(dir, out), false); err != nil {
				t.Fatal(err)
			}
		}
	}
	signer, _ := p.Signer(oldKey)
	pack("1", "one", "a")
	for range 2 { // a retry after a partial failure must succeed
		if err := p.Publish(ctx, st, signer, "1", filepath.Join(dir, "a"), []string{"rc"}); err != nil {
			t.Fatal(err)
		}
	}
	m, _, err := openManifest(ctx, st, signer, "web", "1")
	if err != nil || len(m.Artifacts) != 2 {
		t.Fatalf("both platforms should be in one release: %+v %v", m, err)
	}
	pack("1", "changed", "b")
	if err := p.Publish(ctx, st, signer, "1", filepath.Join(dir, "b"), []string{"rc"}); err == nil || !strings.Contains(err.Error(), "different contents") {
		t.Errorf("a published version was changed: %v", err)
	}
	if err := Promote(ctx, st, signer, "web", "1", []string{"stable"}); err != nil {
		t.Fatal(err)
	}

	pack("2", "two", "c")
	rotated, _ := p.Signer(newKey)
	if err := p.Publish(ctx, st, rotated, "2", filepath.Join(dir, "c"), []string{"stable"}); err == nil {
		t.Error("an unknown key replaced an existing channel without oldKeys")
	}
	p.OldKeys = []string{oldPub}
	rotated, _ = p.Signer(newKey)
	if err := p.Publish(ctx, st, rotated, "2", filepath.Join(dir, "c"), []string{"stable"}); err != nil {
		t.Errorf("key rotation: %v", err)
	}
}

func TestLibraryRegistry(t *testing.T) {
	dir := t.TempDir()
	p := &Project{App: "lib", Registry: []string{`echo "$VERSION $CHANNEL" > out`}}
	if err := p.PublishRegistry(context.Background(), dir, "1.2.0-rc.1", release.ChannelFor("1.2.0-rc.1")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "out")); string(b) != "1.2.0-rc.1 rc\n" {
		t.Errorf("got %q", b)
	}
	p.Registry = []string{"exit 7"}
	if err := p.PublishRegistry(context.Background(), dir, "1", "stable"); err == nil {
		t.Error("a failed registry upload was reported as success")
	}
}

func TestInitDetects(t *testing.T) {
	for file, want := range map[string]string{
		"go.mod": "go", "Cargo.toml": "rust", "package.json": "node", "pyproject.toml": "python",
		"pom.xml": "java", "CMakeLists.txt": "c/c++ (cmake)", "Makefile": "make", "main.zig": "custom",
	} {
		for _, kind := range []string{KindService, KindPlugin, KindLibrary} {
			dir := t.TempDir()
			os.WriteFile(filepath.Join(dir, file), []byte("{}"), 0o644)
			stack, err := Init(dir, "app", kind)
			if err != nil || stack != want {
				t.Errorf("%s as %s: %q %v", file, kind, stack, err)
				continue
			}
			p, err := Load(dir)
			if err != nil || (p.Run != nil) != (kind == KindService) {
				t.Errorf("%s as %s does not load back: %+v %v", file, kind, p, err)
			}
			if _, err := Init(dir, "app", kind); err == nil {
				t.Error("init replaced an existing file")
			}
		}
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "build.gradle.kts"), []byte(`plugins { kotlin("jvm") }`), 0o644)
	os.MkdirAll(filepath.Join(dir, "src/main/kotlin"), 0o755)
	if stack, _ := Detect(dir, "app"); stack != "kotlin" {
		t.Errorf("kotlin detected as %q", stack)
	}
}
