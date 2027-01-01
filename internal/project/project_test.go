package project

import (
	"context"
	"os"
	"os/exec"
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
			os.WriteFile(filepath.Join(dir, file), []byte(map[string]string{"Cargo.toml": "[package]\nname = \"x\""}[file]), 0o644)
			if file == "go.mod" {
				os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main"), 0o644)
			}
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

func TestInitFindsTheRealEntryPoint(t *testing.T) {
	for name, c := range map[string]struct {
		files        map[string]string
		build, start string
	}{
		"built node app":  {map[string]string{"package.json": `{"main":"index.js","scripts":{"build":"tsc","start":"node --enable-source-maps dist/server.js"}}`}, "npm run build", "node dist/server.js"},
		"python package":  {map[string]string{"pyproject.toml": "", "src/web/__main__.py": ""}, "pip install --target dist/lib .", "python3 -m web"},
		"go workspace":    {map[string]string{"go.work": "", "apps/api/go.mod": "", "apps/api/cmd/api/main.go": "package main"}, "./apps/api/cmd/api", "./app"},
		"rust workspace":  {map[string]string{"Cargo.toml": "[workspace]", "crates/lib/Cargo.toml": "[package]\nname=\"lib\"", "crates/srv/Cargo.toml": "[package]\nname = \"srv\"", "crates/srv/src/main.rs": ""}, "-p srv", "./app"},
		"two go programs": {map[string]string{"go.mod": "", "cmd/app/main.go": "package main", "cmd/tool/main.go": "package main"}, "./cmd/app", "./app"},
		"npm workspace":   {map[string]string{"package.json": `{"private":true,"workspaces":["apps/*","libs/*"]}`, "package-lock.json": "", "apps/api/package.json": `{"name":"api","scripts":{"start":"node src/index.js"}}`, "libs/util/package.json": `{"name":"util"}`}, "npm ci", "node apps/api/src/index.js"},
		"renamed crate":   {map[string]string{"Cargo.toml": "[package]\nname = \"widget\"\n\n[[bin]]\nname = \"runner\"\npath = \"src/main.rs\"\n"}, "cargo build", "./app"},
	} {
		dir := t.TempDir()
		for f, body := range c.files {
			os.MkdirAll(filepath.Dir(filepath.Join(dir, f)), 0o755)
			os.WriteFile(filepath.Join(dir, f), []byte(body), 0o644)
		}
		_, p := Detect(dir, "app")
		if !strings.Contains(strings.Join(p.Build, "\n"), c.build) || strings.Join(p.Run.Command, " ") != c.start {
			t.Errorf("%s: build %q, start %q", name, p.Build, p.Run.Command)
		}
	}
}

func TestSigningKeyIsNeverShipped(t *testing.T) {
	dir := t.TempDir()
	key, _, _ := release.NewKey()
	os.WriteFile(filepath.Join(dir, "k.txt"), []byte(key+"\n"), 0o600)
	p := &Project{App: "x", Files: []bundle.File{{From: "k.txt"}}, Registry: []string{"touch published"}}
	if _, err := p.Pack(context.Background(), dir, "1", "any", filepath.Join(dir, "out"), false); err == nil {
		t.Error("the signing key was packed")
	}
	if err := p.PublishRegistry(context.Background(), dir, "1", "stable"); err == nil {
		t.Error("a folder with the signing key was published")
	}
	if _, err := os.Stat(filepath.Join(dir, "published")); err == nil {
		t.Error("the registry command ran anyway")
	}
}

func TestInitFindsBuiltPrograms(t *testing.T) {
	for want, files := range map[string]map[string]string{
		"target/release/runner": {"Cargo.toml": "[package]\nname = \"widget\"\n[[bin]]\nname = \"runner\"\npath = \"src/main.rs\"\n[dependencies]\nname = \"no\""},
		"build/actual":          {"CMakeLists.txt": "project(p C)\nadd_executable(actual main.c)"},
		"build/p":               {"CMakeLists.txt": "project(p C)\nadd_executable(${PROJECT_NAME} main.c)"},
		"build/src/server":      {"CMakeLists.txt": "add_subdirectory(src)", "src/CMakeLists.txt": "add_executable(server\n  main.cpp)"},
	} {
		dir := t.TempDir()
		for f, body := range files {
			os.MkdirAll(filepath.Dir(filepath.Join(dir, f)), 0o755)
			os.WriteFile(filepath.Join(dir, f), []byte(body), 0o644)
		}
		if _, p := Detect(dir, "app"); p.Files[0].From != want {
			t.Errorf("found %s, want %s", p.Files[0].From, want)
		}
	}
}

func TestInitLibraryWithoutProgram(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/x"), 0o644)
	os.WriteFile(filepath.Join(dir, "x.go"), []byte("package x"), 0o644)
	stack, err := Init(dir, "x", KindLibrary)
	p, lerr := Load(dir)
	if err != nil || lerr != nil || stack != "go" || len(p.Files) != 0 || len(p.Registry) != 1 {
		t.Errorf("%q %+v %v %v", stack, p, err, lerr)
	}
}

func TestPythonVersionStamp(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("needs python3")
	}
	for in, want := range map[string]string{
		"[build-system]\nversion = \"9\"\n[project]\nname = \"a\"\n  version = \"1\"\n[tool.x]\nversion = \"8\"\n": "[build-system]\nversion = \"9\"\n[project]\nname = \"a\"\n  version = \"2.0.0\"\n[tool.x]\nversion = \"8\"\n",
		"[project]\ndynamic = [\"version\"]\n[tool.x]\nversion = \"8\"\n":                                          "[project]\ndynamic = [\"version\"]\n[tool.x]\nversion = \"8\"\n",
	} {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte(in), 0o644)
		p := &Project{App: "x", Registry: registries["python"][:1]}
		if err := p.PublishRegistry(context.Background(), dir, "2.0.0", "stable"); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(filepath.Join(dir, "pyproject.toml")); string(got) != want {
			t.Errorf("got:\n%s\nwant:\n%s", got, want)
		}
		if files, _ := os.ReadDir(dir); len(files) != 1 {
			t.Errorf("left files behind: %v", files)
		}
	}
}
