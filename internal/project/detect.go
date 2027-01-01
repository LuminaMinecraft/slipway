package project

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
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
	read := func(name string) string { return slurp(filepath.Join(dir, name)) }
	binary := func(from string, build ...string) {
		p.Build, p.Files, p.Run.Command = build, []bundle.File{{From: from, To: app}}, []string{"./" + app}
	}

	switch {
	case has("go.mod", "go.work"):
		pkg := pick(findDirs(dir, func(d string) bool { return isGoMain(d) }), app)
		if pkg == "" {
			p.hint = "found no Go program to build; set build, files and run.command"
			pkg = "."
		}
		if pkg != "." {
			pkg = "./" + pkg
		}
		binary("dist/"+app, "CGO_ENABLED=0 go build -trimpath -o dist/"+app+" "+pkg)
		return "go", p

	case has("Cargo.toml"):
		crate := "."
		if !strings.Contains(read("Cargo.toml"), "[package]") {
			crate = pick(findDirs(dir, func(d string) bool {
				_, err := os.Stat(filepath.Join(d, "src", "main.rs"))
				return err == nil && strings.Contains(slurp(filepath.Join(d, "Cargo.toml")), "[package]")
			}), app)
			if crate == "" {
				p.hint, crate = "found no Rust program to build; set build, files and run.command", "."
			}
		}
		name, build := app, "cargo build --release --locked"
		_, pkg, _ := strings.Cut(read(filepath.Join(crate, "Cargo.toml")), "[package]")
		if m := regexp.MustCompile(`(?m)^\s*name\s*=\s*"([^"]+)"`).FindStringSubmatch(pkg); m != nil {
			name = m[1]
		}
		if crate != "." {
			build += " -p " + name
		}
		if bins := rustBins(read(filepath.Join(crate, "Cargo.toml"))); len(bins) > 0 {
			if b := pick(bins, app); b != "" {
				name = b
			} else if !contains(bins, name) {
				p.hint = "this crate builds several programs (" + strings.Join(bins, ", ") + "); choose one in files and run.command"
			}
		}
		binary("target/release/"+name, build)
		return "rust", p

	case has("package.json"):
		var pkg struct {
			Main    string            `json:"main"`
			Module  string            `json:"module"`
			Scripts map[string]string `json:"scripts"`
			Deps    map[string]string `json:"dependencies"`
			Spaces  json.RawMessage   `json:"workspaces"`
		}
		_ = json.Unmarshal([]byte(read("package.json")), &pkg)
		// In a workspace without a program of its own, the program is one of the members.
		var members []string
		member := ""
		if pkg.Spaces != nil || has("pnpm-workspace.yaml") {
			members = findDirs(dir, func(d string) bool {
				_, err := os.Stat(filepath.Join(d, "package.json"))
				return err == nil && d != dir
			})
			if pkg.Main == "" && pkg.Module == "" && !startRe.MatchString(pkg.Scripts["start"]) {
				member = pick(findDirs(dir, func(d string) bool {
					raw := slurp(filepath.Join(d, "package.json"))
					var m struct {
						Scripts map[string]string `json:"scripts"`
					}
					_ = json.Unmarshal([]byte(raw), &m)
					return d != dir && startRe.MatchString(m.Scripts["start"])
				}), app)
				if member != "" {
					all := pkg.Scripts["build"]
					pkg.Scripts = nil
					_ = json.Unmarshal([]byte(read(filepath.Join(member, "package.json"))), &pkg)
					memberBuild := pkg.Scripts["build"] != ""
					delete(pkg.Scripts, "build")
					if all != "" {
						pkg.Scripts["build"] = all
					} else if memberBuild {
						pkg.Scripts["build:member"] = "yes"
					}
				}
			}
		}
		// "start" is what people really run; "main" is often left over from npm init.
		entry := ""
		if m := startRe.FindStringSubmatch(pkg.Scripts["start"]); m != nil {
			entry = m[1]
		}
		if entry == "" {
			entry = pkg.Main
		}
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
		} else if pkg.Scripts["build:member"] != "" {
			p.Build = append(p.Build, "(cd "+member+" && npm run build)")
		}
		p.Files = []bundle.File{{From: "package.json"}}
		if len(pkg.Deps) > 0 || len(members) > 0 {
			if has("package-lock.json") {
				p.Build = append(p.Build, "npm prune --omit=dev")
			}
			p.Files = append(p.Files, bundle.File{From: "node_modules"})
		}
		entry = filepath.ToSlash(filepath.Clean(entry))
		if len(members) > 0 {
			// Members use each other through links in node_modules, so all of them must come along.
			tops := map[string]bool{}
			for _, m := range members {
				if top, _, _ := strings.Cut(m, "/"); !tops[top] {
					tops[top] = true
					p.Files = append(p.Files, bundle.File{From: top})
				}
			}
			entry = path.Join(member, entry)
			if top, _, _ := strings.Cut(entry, "/"); !tops[top] {
				p.Files = append(p.Files, bundle.File{From: top})
			}
		} else if top, _, nested := strings.Cut(entry, "/"); nested {
			p.Files = append(p.Files, bundle.File{From: top})
		} else {
			p.Files = append(p.Files, bundle.File{From: entry})
		}
		p.Run.Command = []string{"node", entry}
		if _, err := os.Stat(filepath.Join(dir, entry)); err != nil && len(p.Build) == 0 {
			p.hint = "found no program to start; set files and run.command"
		}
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
			module := pick(findDirs(dir, func(d string) bool {
				_, err := os.Stat(filepath.Join(d, "__main__.py"))
				return err == nil
			}), strings.ReplaceAll(app, "-", "_"))
			if module = filepath.Base(module); module == "." {
				module = strings.ReplaceAll(app, "-", "_")
			}
			p.Run.Command = []string{"python3", "-m", module}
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
		out := "build/" + app
		if found := cmakePrograms(dir); len(found) > 0 {
			if b := pick(found, app); b != "" {
				out = "build/" + b
			} else if !contains(found, app) {
				p.hint = "CMake builds several programs (" + strings.Join(found, ", ") + "); choose one in files and run.command"
			}
		}
		binary(out, "cmake -B build -DCMAKE_BUILD_TYPE=Release", "cmake --build build --parallel")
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
	"rust": {
		// Cargo publishes the version in Cargo.toml, whatever the tag says.
		"[ -e Cargo.lock ] || cargo generate-lockfile", // many libraries do not commit it
		`case "$(cargo pkgid)" in *[#@]"$VERSION") ;; *) echo "set version = \"$VERSION\" in Cargo.toml and Cargo.lock first"; exit 1 ;; esac`,
		"cargo publish --locked",
	},
	"python": {
		`python3 -c "import os, re; s = open('pyproject.toml').read(); open('pyproject.toml', 'w').write(re.sub(r'(?ms)^(\s*\[project\](?:(?!^\s*\[).)*?^\s*version\s*=\s*)[^\n]*', lambda m: m[1] + chr(34) + os.environ['VERSION'] + chr(34), s, count=1))"`,
		`python3 -m build --outdir "dist/$VERSION"`,
		// The version may also come from elsewhere, so look at what was really built.
		`python3 -c "import glob, os, sys; from packaging.version import Version as V; v = os.environ['VERSION']; built = {V(n.split('-')[1] if n.endswith('.whl') else n[:-7].rsplit('-', 1)[1]) for n in map(os.path.basename, glob.glob('dist/' + v + '/*'))}; built == {V(v)} or sys.exit('the package has version ' + ', '.join(map(str, built)) + '; set it to ' + v)"`,
		`python3 -m twine upload --non-interactive "dist/$VERSION"/*`,
	},
	"maven": {`mvn -B versions:set -DnewVersion="$VERSION" -DgenerateBackupPoms=false`, "mvn -B deploy"},
	"java":  {`./gradlew publish -Pversion="$VERSION"`},
	"go":    {`git ls-remote --exit-code origin "refs/tags/v$VERSION"  # a pushed tag is the release`},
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
		if _, err := os.Stat(filepath.Join(dir, "pom.xml")); err == nil && stack == "java" {
			cmds = registries["maven"]
		}
		if cmds != nil { // C and C++ have no common registry, so they ship as an archive instead
			p = Project{App: p.App, Registry: cmds}
		}
		p.Run = nil
	default:
		return "", errors.New("kind must be service, plugin or library")
	}
	if p.hint != "" && len(p.Files) > 0 {
		fmt.Fprintln(os.Stderr, "note:", p.hint)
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

// startRe finds the script in a plain start command such as "node dist/server.js".
var startRe = regexp.MustCompile(`^(?:node|bun|bun run)\s+(?:--\S+\s+)*([\w./-]+\.[cm]?[jt]sx?)\s*$`)

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

var (
	binRe     = regexp.MustCompile(`(?m)^\s*\[\[bin\]\]\s*$`)
	tomlName  = regexp.MustCompile(`(?m)^\s*name\s*=\s*"([^"]+)"`)
	cmakeExe  = regexp.MustCompile(`(?im)^\s*add_executable\s*\(\s*([\w.+-]+|\$\{PROJECT_NAME\})\s+(\w*)`)
	cmakeName = regexp.MustCompile(`(?im)^\s*project\s*\(\s*([\w.+-]+)`)
)

// rustBins lists the programs that a Cargo.toml names itself.
func rustBins(toml string) (out []string) {
	for i, part := range binRe.Split(toml, -1) {
		part, _, _ = strings.Cut(part, "\n[")
		if m := tomlName.FindStringSubmatch(part); i > 0 && m != nil {
			out = append(out, m[1])
		}
	}
	return out
}

// cmakePrograms lists where CMake puts its programs, relative to the build folder.
func cmakePrograms(root string) (out []string) {
	project := ""
	if m := cmakeName.FindStringSubmatch(slurp(filepath.Join(root, "CMakeLists.txt"))); m != nil {
		project = m[1]
	}
	for _, d := range findDirs(root, func(d string) bool { _, err := os.Stat(filepath.Join(d, "CMakeLists.txt")); return err == nil }) {
		for _, m := range cmakeExe.FindAllStringSubmatch(slurp(filepath.Join(root, d, "CMakeLists.txt")), -1) {
			name := strings.ReplaceAll(m[1], "${PROJECT_NAME}", project)
			if m[2] != "IMPORTED" && m[2] != "ALIAS" && name != "" {
				out = append(out, path.Join(d, name))
			}
		}
	}
	return out
}

func slurp(path string) string { b, _ := os.ReadFile(path); return string(b) }

// findDirs lists folders, a few levels deep and relative to root, for which ok is true.
func findDirs(root string, ok func(string) bool) (out []string) {
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		name := d.Name()
		if rel != "." && (strings.HasPrefix(name, ".") || strings.Count(rel, string(filepath.Separator)) > 4 ||
			name == "node_modules" || name == "vendor" || name == "testdata" || name == "target" || name == "dist" || name == "build") {
			return filepath.SkipDir
		}
		if ok(p) {
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	return out
}

// pick chooses the obvious candidate: the root, the only one, or the one named like the app.
func pick(dirs []string, app string) string {
	for _, d := range dirs {
		if d == "." || len(dirs) == 1 {
			return d
		}
	}
	for _, d := range dirs {
		if filepath.Base(d) == app {
			return d
		}
	}
	return ""
}

var goMainRe = regexp.MustCompile(`(?m)^package main\b`)

func isGoMain(dir string) bool {
	files, _ := filepath.Glob(filepath.Join(dir, "*.go"))
	for _, f := range files {
		if !strings.HasSuffix(f, "_test.go") && goMainRe.MatchString(slurp(f)) {
			return true
		}
	}
	return false
}
