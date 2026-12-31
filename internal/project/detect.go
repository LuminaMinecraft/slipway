package project

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/LuminaMinecraft/slipway/internal/bundle"
	"github.com/LuminaMinecraft/slipway/internal/release"
)

// Detect writes a starting point for the stack found in dir. Presets are only suggestions that
// end up as plain text in slipway.json: nothing else in slipway knows about languages.
func Detect(dir, app string) (stack string, p Project) {
	if app == "" {
		abs, _ := filepath.Abs(dir)
		app = strings.Trim(regexp.MustCompile(`[^a-z0-9._-]+`).ReplaceAllString(strings.ToLower(filepath.Base(abs)), "-"), "-._")
	}
	p.App, p.Run = app, &release.Run{}
	p.Run.Ready = release.Ready{TCP: "127.0.0.1:${PORT}", Timeout: release.Duration(60 * time.Second), Hold: release.Duration(5 * time.Second)}
	has := func(names ...string) bool {
		for _, n := range names {
			if m, _ := filepath.Glob(filepath.Join(dir, n)); len(m) > 0 {
				return true
			}
		}
		return false
	}
	read := func(name string) string { b, _ := os.ReadFile(filepath.Join(dir, name)); return string(b) }
	binary := func(from string, build ...string) {
		p.Build, p.Files, p.Run.Command = build, []bundle.File{{From: from, To: app}}, []string{"./" + app}
	}

	switch {
	case has("go.mod"):
		pkg := "."
		if !has("main.go") {
			if m, _ := filepath.Glob(filepath.Join(dir, "cmd", "*", "main.go")); len(m) == 1 {
				pkg = "./cmd/" + filepath.Base(filepath.Dir(m[0]))
			}
		}
		binary("dist/"+app, "CGO_ENABLED=0 go build -trimpath -o dist/"+app+" "+pkg)
		return "go", p

	case has("Cargo.toml"):
		name := app
		if m := regexp.MustCompile(`(?m)^\s*name\s*=\s*"([^"]+)"`).FindStringSubmatch(read("Cargo.toml")); m != nil {
			name = m[1]
		}
		binary("target/release/"+name, "cargo build --release --locked")
		return "rust", p

	case has("package.json"):
		var pkg struct {
			Main    string            `json:"main"`
			Module  string            `json:"module"`
			Scripts map[string]string `json:"scripts"`
			Deps    map[string]string `json:"dependencies"`
		}
		_ = json.Unmarshal([]byte(read("package.json")), &pkg)
		entry := pkg.Main
		if entry == "" {
			entry = pkg.Module
		}
		if has("bun.lock", "bun.lockb", "bunfig.toml") {
			if entry == "" {
				entry = "index.ts"
			}
			binary("dist/"+app, "bun install --frozen-lockfile", "bun build --compile --outfile dist/"+app+" "+entry)
			return "bun", p
		}
		if entry == "" {
			entry = "index.js"
		}
		p.Target = release.AnyTarget
		switch {
		case has("pnpm-lock.yaml"):
			p.Build = []string{"pnpm install --frozen-lockfile --config.node-linker=hoisted"}
		case has("yarn.lock"):
			p.Build = []string{"yarn install --frozen-lockfile"}
		case has("package-lock.json"):
			p.Build = []string{"npm ci"}
		}
		if pkg.Scripts["build"] != "" {
			p.Build = append(p.Build, "npm run build")
		}
		p.Files = []bundle.File{{From: "package.json"}}
		if len(pkg.Deps) > 0 {
			if has("package-lock.json") {
				p.Build = append(p.Build, "npm prune --omit=dev")
			}
			p.Files = append(p.Files, bundle.File{From: "node_modules"})
		}
		entry = filepath.ToSlash(filepath.Clean(entry))
		if top, _, nested := strings.Cut(entry, "/"); nested {
			p.Files = append(p.Files, bundle.File{From: top})
		} else {
			p.Files = append(p.Files, bundle.File{From: entry})
		}
		p.Run.Command = []string{"node", entry}
		return "node", p

	case has("pyproject.toml", "requirements.txt"):
		p.Target = release.AnyTarget
		p.Build = []string{"rm -rf dist/lib && mkdir -p dist/lib"}
		if has("requirements.txt") {
			p.Build = append(p.Build, "python3 -m pip install --target dist/lib -r requirements.txt")
			p.Run.Command = []string{"python3", "main.py"}
			p.Files = []bundle.File{{From: "*.py"}}
		} else {
			p.Build = append(p.Build, "python3 -m pip install --target dist/lib .")
			p.Run.Command = []string{"python3", "-m", strings.ReplaceAll(app, "-", "_")}
		}
		p.Build = append(p.Build, "touch dist/lib/.keep")
		p.Files = append(p.Files, bundle.File{From: "dist/lib", To: "lib"})
		p.Run.Env = map[string]string{"PYTHONPATH": "${RELEASE_DIR}/lib", "PYTHONUNBUFFERED": "1"}
		return "python", p

	case has("build.gradle", "build.gradle.kts", "pom.xml"):
		stack, from := "java", "build/libs/"+app+".jar"
		if strings.Contains(read("build.gradle.kts")+read("build.gradle"), "kotlin") && has("src/main/kotlin") {
			stack = "kotlin"
		}
		p.Target, p.Build = release.AnyTarget, []string{"./gradlew build"}
		if has("pom.xml") {
			p.Build, from = []string{"mvn -B package"}, "target/"+app+".jar"
		}
		p.Files, p.Run.Command = []bundle.File{{From: from, To: app + ".jar"}}, []string{"java", "-jar", app + ".jar"}
		return stack, p

	case has("CMakeLists.txt"):
		binary("build/"+app, "cmake -B build -DCMAKE_BUILD_TYPE=Release", "cmake --build build --parallel")
		return "c/c++ (cmake)", p

	case has("Makefile", "makefile"):
		binary(app, "make")
		return "make", p
	}
	binary("dist/"+app, "echo 'replace this with your build command' && exit 1")
	return "custom", p
}

// registry commands per stack. CHANNEL and VERSION are set when they run.
var registries = map[string][]string{
	"node": {
		`npm version "$VERSION" --no-git-tag-version --allow-same-version`,
		`npm publish --tag "$([ "$CHANNEL" = stable ] && echo latest || echo "$CHANNEL")"`,
	},
	"rust":   {"cargo publish --locked"},
	"python": {"rm -rf dist && python3 -m build", "python3 -m twine upload --non-interactive dist/*"},
	"java":   {`./gradlew publish -Pversion="$VERSION"`},
	"go":     {`git ls-remote --exit-code origin "refs/tags/v$VERSION"  # a pushed tag is the release`},
}

// Kinds of project that Init can write.
const (
	KindService = "service"
	KindPlugin  = "plugin"
	KindLibrary = "library"
)

// Init writes slipway.json and refuses to replace one.
func Init(dir, app, kind string) (string, error) {
	stack, p := Detect(dir, app)
	switch kind {
	case KindService:
	case KindPlugin:
		p.Run = nil
	case KindLibrary:
		cmds := registries[map[string]string{"bun": "node", "kotlin": "java"}[stack]]
		if cmds == nil {
			cmds = registries[stack]
		}
		if cmds != nil { // C and C++ have no common registry, so they ship as an archive instead
			p = Project{App: p.App, Registry: cmds}
		}
		p.Run = nil
	default:
		return "", errors.New("kind must be service, plugin or library")
	}
	if err := p.validate(); err != nil {
		return "", err
	}
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return "", err
	}
	f, err := os.OpenFile(filepath.Join(dir, FileName), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return "", err
	}
	_, err = f.Write(append(b, '\n'))
	return stack, errors.Join(err, f.Close())
}
