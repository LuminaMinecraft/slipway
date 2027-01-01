#!/usr/bin/env bash
# Publish generated library projects to throwaway registries on localhost.
# Usage: e2e/registry.sh npm|pypi|cargo|gradle|maven|go
set -euo pipefail
lang=${1:-}
case $lang in npm|pypi|cargo|gradle|maven|go) ;; *) echo 'usage: registry.sh npm|pypi|cargo|gradle|maven|go' >&2; exit 2 ;; esac
root=$(cd "$(dirname "$0")/.." && pwd)
workspace=${TOOLS:-${TMPDIR:-/tmp}/slipway-registry-tools}
slipway=${SLIPWAY:-$root/slipway}
work=$(mktemp -d "${TMPDIR:-/tmp}/slipway-registry-$lang.XXXXXX")
pid=''
cleanup() { [ -z "$pid" ] || { kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; }; rm -rf "$work"; }
trap cleanup EXIT
fail() { echo "FAIL $lang: $*" >&2; [ ! -f "$work/log" ] || tail -30 "$work/log" >&2; exit 1; }
localhost_only() {
  case "$1" in http://localhost:*|http://127.0.0.1:*|http://\[::1\]:*|https://localhost:*|https://127.0.0.1:*|https://\[::1\]:*|file:///*) return 0 ;; *) fail "refusing publish: registry address is not local: $1" ;; esac
}
ready() { local url=$1; for _ in $(seq 100); do curl -fsS "$url" >/dev/null 2>&1 && return 0; sleep .1; done; fail "registry did not start at $url"; }
mkdir -p "$work/app"; cd "$work/app"
export SLIPWAY_SIGNING_KEY_FILE="$work/signing.key"
"$slipway" keygen -out "$work/signing.key" >"$work/pub" || fail 'keygen failed'

case $lang in
  npm)
    addr=http://127.0.0.1:4873
    localhost_only "$addr"
    [ -x "$workspace/.home/verdaccio/node_modules/.bin/verdaccio" ] || { mkdir -p "$workspace/.home/verdaccio"; npm install --silent --prefix "$workspace/.home/verdaccio" verdaccio@5.33.0 >"$work/log" 2>&1 || fail 'could not install Verdaccio'; }
    cat >"$work/config.yaml" <<EOF
storage: $work/storage
auth:
  htpasswd:
    file: $work/htpasswd
    max_users: 10
uplinks: {}
packages:
  '**':
    access: \$all
    publish: \$authenticated
    proxy: null
listen: 127.0.0.1:4873
EOF
    "$workspace/.home/verdaccio/node_modules/.bin/verdaccio" --config "$work/config.yaml" >"$work/log" 2>&1 & pid=$!
    ready "$addr/-/ping"
    user=$(curl -fsS -X PUT "$addr/-/user/org.couchdb.user:slipway-test" -H 'Content-Type: application/json' --data '{"name":"slipway-test","password":"not-a-real-secret","email":"test@example.invalid","type":"user","roles":[]}' ) || fail 'could not create throwaway Verdaccio user'
    token=$(node -e 'let s="";process.stdin.on("data",d=>s+=d).on("end",()=>{let x=JSON.parse(s);if(!x.token)process.exit(1);process.stdout.write(x.token)})' <<<"$user") || fail 'Verdaccio did not return an auth token'
    export npm_config_registry=$addr
    npm config set "//127.0.0.1:4873/:_authToken=$token"
    npm init -y >/dev/null 2>&1
    npm pkg set name=@slipway-test/library version=0.0.1
    cat >index.js <<'EOF'
module.exports = 'library value';
EOF
    ;;
  pypi)
    addr=http://127.0.0.1:8080
    localhost_only "$addr"
    [ -x "$workspace/.home/pypi-venv/bin/pypi-server" ] || { python3 -m venv "$workspace/.home/pypi-venv" && "$workspace/.home/pypi-venv/bin/pip" install -q pypiserver==2.3.2 twine build setuptools wheel; } >"$work/log" 2>&1 || fail 'could not install the PyPI tools'
    [ -d "$workspace/.home/pypi-wheels" ] || "$workspace/.home/pypi-venv/bin/pip" download -q -d "$workspace/.home/pypi-wheels" setuptools wheel >"$work/log" 2>&1 || fail 'could not download setuptools'
    export PATH="$workspace/.home/pypi-venv/bin:$PATH"
    export PIP_NO_INDEX=1 PIP_FIND_LINKS="$workspace/.home/pypi-wheels"
    mkdir "$work/packages"
    "$workspace/.home/pypi-venv/bin/pypi-server" run -p 8080 -a . -P . "$work/packages" >"$work/log" 2>&1 & pid=$!
    ready "$addr/simple/"
    mkdir -p src/slipway_sample
    cat >pyproject.toml <<'EOF'
[build-system]
requires = ["setuptools>=68"]
build-backend = "setuptools.build_meta"
[project]
name = "slipway-sample"
version = "0.0.1"
requires-python = ">=3.9"
[tool.setuptools]
package-dir = {"" = "src"}
[tool.setuptools.packages.find]
where = ["src"]
EOF
    echo "def value(): return 'library value'" >src/slipway_sample/__init__.py
    export TWINE_USERNAME=slipway-test TWINE_PASSWORD=not-a-real-secret TWINE_REPOSITORY_URL="$addr"
    ;;
  cargo)
    addr=http://127.0.0.1:8099
    localhost_only "$addr"
    cat >"$work/registry.py" <<'EOF'
# The smallest registry that "cargo publish" accepts: a sparse index, uploads and downloads.
import hashlib, http.server, json, struct
crates = {}
class H(http.server.BaseHTTPRequestHandler):
    def answer(self, body, code=200):
        self.send_response(code); self.send_header("Content-Length", str(len(body))); self.end_headers(); self.wfile.write(body)
    def do_GET(self):
        parts = self.path.strip("/").split("/")
        if self.path == "/index/config.json":
            return self.answer(json.dumps({"dl": "http://127.0.0.1:8099/dl/{crate}/{version}", "api": "http://127.0.0.1:8099"}).encode())
        if parts[0] == "index" and parts[-1] in crates:
            return self.answer("\n".join(json.dumps(e) for e, _ in crates[parts[-1]].values()).encode())
        if parts[0] == "dl" and parts[2] in crates.get(parts[1], {}):
            return self.answer(crates[parts[1]][parts[2]][1])
        self.answer(b"", 404)
    def do_PUT(self):
        body = self.rfile.read(int(self.headers["Content-Length"]))
        n = struct.unpack("<I", body[:4])[0]; meta = json.loads(body[4:4 + n]); data = body[8 + n:]
        have = crates.setdefault(meta["name"], {})
        if self.headers["Authorization"] != "local-test-token": return self.answer(b"", 403)
        if meta["vers"] in have: return self.answer(json.dumps({"errors": [{"detail": "crate version `%s` is already uploaded" % meta["vers"]}]}).encode())
        have[meta["vers"]] = ({"name": meta["name"], "vers": meta["vers"], "deps": [], "cksum": hashlib.sha256(data).hexdigest(), "features": {}, "yanked": False}, data)
        self.answer(b'{"warnings":{"invalid_categories":[],"invalid_badges":[],"other":[]}}')
    def log_message(self, *a): pass
http.server.ThreadingHTTPServer(("127.0.0.1", 8099), H).serve_forever()
EOF
    python3 "$work/registry.py" >"$work/log" 2>&1 & pid=$!
    ready "$addr/index/config.json"
    export CARGO_HOME="$work/cargo" CARGO_REGISTRIES_LOCAL_INDEX="sparse+$addr/index/" CARGO_REGISTRIES_LOCAL_TOKEN=local-test-token CARGO_REGISTRY_DEFAULT=local
    cat >Cargo.toml <<'EOF'
[package]
name = "slipway-sample"
version = "0.0.1"
edition = "2021"
description = "test"
license = "MIT"
EOF
    mkdir src; echo 'pub fn value() -> &'"'"'static str { "library value" }' >src/lib.rs
    cargo generate-lockfile >"$work/log" 2>&1 || fail 'could not create Cargo.lock'
    ;;
  maven)
    addr=file://$work/maven
    localhost_only "$addr"
    mkdir -p src/main/java/sample
    echo 'package sample; public class Library { public static String value() { return "library value"; } }' >src/main/java/sample/Library.java
    cat >pom.xml <<EOF
<project xmlns="http://maven.apache.org/POM/4.0.0"><modelVersion>4.0.0</modelVersion>
<groupId>sample</groupId><artifactId>slipway-sample</artifactId><version>0.0.1</version>
<properties><maven.compiler.release>17</maven.compiler.release></properties>
<distributionManagement><repository><id>local</id><url>$addr</url></repository></distributionManagement></project>
EOF
    ;;
  gradle)
    addr=file://$work/maven
    localhost_only "$addr"
    mkdir -p src/main/java/sample
    echo 'rootProject.name = "slipway-sample"' >settings.gradle
    cat >build.gradle <<'EOF'
plugins { id 'java-library'; id 'maven-publish' }
group = 'sample'
publishing {
  publications { library(MavenPublication) { from components.java } }
  repositories { maven { url = uri('MAVEN_ADDRESS') } }
}
EOF
    sed -i "s#MAVEN_ADDRESS#$addr#" build.gradle
    printf '#!/bin/sh\nexec gradle --no-daemon -q "$@"\n' >gradlew; chmod +x gradlew
    echo 'package sample; public class Library { public static String value() { return "library value"; } }' >src/main/java/sample/Library.java
    ;;
  go)
    addr=file://$work/proxy
    localhost_only "$addr"
    mod=example.com/slipway/sample
    cat >"$work/zip.go" <<'EOF'
package main
import ("archive/zip"; "io"; "os"; "path/filepath")
func main() {
  out, err := os.Create(os.Args[1]); if err != nil { panic(err) }; z := zip.NewWriter(out)
  err = filepath.Walk(os.Args[2], func(p string, info os.FileInfo, err error) error {
    if err != nil { return err }; if info.IsDir() { return nil }; rel, err := filepath.Rel(os.Args[2], p); if err != nil { return err }
    h, err := z.Create(os.Args[3]+"/"+filepath.ToSlash(rel)); if err != nil { return err }; f, err := os.Open(p); if err != nil { return err }; _, err = io.Copy(h,f); f.Close(); return err
  }); if err != nil { panic(err) }; if err = z.Close(); err != nil { panic(err) }; if err = out.Close(); err != nil { panic(err) }
}
EOF
    mkdir -p "$work/proxy/${mod}/@v" sample
    cat >go.mod <<EOF
module $mod

go 1.23
EOF
    cat >sample/sample.go <<'EOF'
package sample
func Value() string { return "library value" }
EOF
    git init -q -b main
    git config user.email test@example.invalid; git config user.name 'Slipway Test'
    git init -q --bare "$work/origin.git"
    git remote add origin "$work/origin.git"
    git add go.mod sample; git commit -qm initial; git push -q -u origin main
    ;;
esac

"$slipway" init -kind library >/dev/null || fail 'slipway init failed'
publish() {
  local version=$1
  localhost_only "$addr"
  if [ "$lang" = cargo ]; then # like a real release: the version is set and committed first
    if "$slipway" publish -version "$version" >"$work/wrong.log" 2>&1; then fail 'published a version that Cargo.toml does not have'; fi
    grep -q 'in Cargo.toml' "$work/wrong.log" || fail 'no hint about Cargo.toml'
    sed -i "s/^version = .*/version = \"$version\"/" Cargo.toml; cargo generate-lockfile >/dev/null 2>&1
  fi
  if ! "$slipway" publish -version "$version" >"$work/publish.log" 2>&1; then cat "$work/publish.log" >&2; fail "publish $version failed"; fi
}
if [ "$lang" = go ]; then
  go_publish_tag() {
    local version=$1
    git tag -f "v$version" >/dev/null
    git push -q -f origin "refs/tags/v$version"
    mkdir -p "$work/stage/${mod}@v$version"
    cp go.mod "$work/stage/${mod}@v$version/"; mkdir -p "$work/stage/${mod}@v$version/sample"; cp sample/sample.go "$work/stage/${mod}@v$version/sample/sample.go"
    go run "$work/zip.go" "$work/proxy/${mod}/@v/v$version.zip" "$work/stage/${mod}@v$version" "${mod}@v$version"
    printf '{"Version":"v%s","Time":"2026-01-01T00:00:00Z"}\n' "$version" >"$work/proxy/${mod}/@v/v$version.info"
    cp go.mod "$work/proxy/${mod}/@v/v$version.mod"
    echo "v$version" >>"$work/proxy/${mod}/@v/list"
    publish "$version"
  }
  export GOPROXY="$addr" GOSUMDB=off GONOSUMDB=example.com/slipway/*
  go_publish_tag 1.0.0
  go_publish_tag 1.1.0-rc.1
else
  publish 1.0.0
  publish 1.1.0-rc.1
fi
case $lang in
  npm)
    [ "$(npm view @slipway-test/library version --registry "$addr")" = 1.0.0 ] || fail 'pre-release became npm latest'
    for version in 1.0.0 1.1.0-rc.1; do
      mkdir "$work/install-$version"; cd "$work/install-$version"
      npm init -y >/dev/null 2>&1
      npm install --registry "$addr" "@slipway-test/library@$version" >/dev/null 2>&1 || fail "npm install $version failed"
      [ "$(node -p "require('@slipway-test/library')")" = 'library value' ] || fail "npm $version did not work"
    done
    cd "$work/app"
    ;;
  go)
    mkdir "$work/install-default"; cd "$work/install-default"
    go mod init consumer >/dev/null
    go get "$mod@latest" >"$work/go.log" 2>&1 || { cat "$work/go.log" >&2; find "$work/proxy" -type f -print >&2; find "$work/proxy" -type f -exec sh -c 'echo --- "$1"; cat "$1" 2>/dev/null || true' sh {} \; >&2; fail 'default Go install failed'; }
    [ "$(go list -m -f '{{.Version}}' "$mod")" = v1.0.0 ] || fail 'pre-release became Go default'
    for version in v1.0.0 v1.1.0-rc.1; do
      mkdir "$work/install-$version"; cd "$work/install-$version"
      go mod init consumer >/dev/null
      go get "$mod@$version" >/dev/null 2>&1 || fail "go get $version failed"
      cat >main.go <<EOF
package main
import ("fmt"; "${mod}/sample")
func main() { fmt.Print(sample.Value()) }
EOF
      [ "$(go run .)" = 'library value' ] || fail "Go $version did not work"
    done
    cd "$work/app"
    ;;
  pypi)
    unset PIP_NO_INDEX PIP_FIND_LINKS
    mkdir "$work/install-default"; "$workspace/.home/pypi-venv/bin/python" -m venv "$work/install-default/venv"
    "$work/install-default/venv/bin/pip" install --index-url "$addr/simple" slipway-sample >"$work/install.log" 2>&1 || { cat "$work/install.log" >&2; fail 'default PyPI install failed'; }
    [ "$("$work/install-default/venv/bin/python" -c 'import importlib.metadata as m; print(m.version("slipway-sample"))')" = 1.0.0 ] || fail 'pre-release became PyPI default'
    for version in 1.0.0 1.1.0rc1; do
      mkdir "$work/install-$version"; "$workspace/.home/pypi-venv/bin/python" -m venv "$work/install-$version/venv"
      "$work/install-$version/venv/bin/pip" install --index-url "$addr/simple" "slipway-sample==$version" >/dev/null 2>&1 || fail "pip install $version failed"
      [ "$("$work/install-$version/venv/bin/python" -c 'import slipway_sample; print(slipway_sample.value())')" = 'library value' ] || fail "PyPI $version did not work"
    done
    cd "$work/app"
    ;;
  cargo)
    for want in '*=1.0.0' '1.1.0-rc.1=1.1.0-rc.1'; do
      cargo new -q "$work/use-${want#*=}" --name user >/dev/null 2>&1; cd "$work/use-${want#*=}"
      printf 'slipway-sample = { version = "%s", registry = "local" }\n' "${want%%=*}" >>Cargo.toml
      echo 'fn main() { print!("{}", slipway_sample::value()) }' >src/main.rs
      [ "$(cargo run -q 2>>"$work/log")" = 'library value' ] || fail "crate ${want#*=} did not work"
      grep -A1 'name = "slipway-sample"' Cargo.lock | grep -q "\"${want#*=}\"" || fail "asked for ${want%%=*} and did not get ${want#*=}"
    done
    cd "$work/app"; sed -i 's/^version = .*/version = "1.0.0"/' Cargo.toml; cargo generate-lockfile >/dev/null 2>&1
    ;;
  gradle|maven)
    for version in 1.0.0 1.1.0-rc.1; do
      jar="$work/maven/sample/slipway-sample/$version/slipway-sample-$version.jar"
      [ -s "$jar" ] || fail "Maven $version was not published"
      mkdir "$work/use-$version"; echo 'class User { public static void main(String[] a) { System.out.print(sample.Library.value()); } }' >"$work/use-$version/User.java"
      [ "$(java -cp "$jar" "$work/use-$version/User.java")" = 'library value' ] || fail "Maven $version did not work"
    done
    ;;
esac
case $lang in
  # A pushed tag is the release, so doing it again changes nothing. A Maven folder has no rules.
  go|gradle|maven) echo "ok   $lang: published and used a stable version and a pre-release"; exit 0 ;;
esac
if "$slipway" publish -version 1.0.0 >"$work/duplicate.log" 2>&1; then cat "$work/duplicate.log" >&2; fail 'duplicate 1.0.0 publish unexpectedly succeeded'; fi
grep -Eqi 'already|exists|409|cannot' "$work/duplicate.log" || fail 'duplicate publish error was not clear'
echo "ok   $lang: published stable and pre-release; duplicate was rejected"
