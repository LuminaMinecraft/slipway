#!/usr/bin/env bash
# Runs slipway as the entrypoint of an otherwise empty container. Needs Docker and Go.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd); slipway=${SLIPWAY:-$root/slipway}
work=$(mktemp -d "${TMPDIR:-/tmp}/slipway-e2e-container.XXXXXX"); name=slipway-e2e-$$
trap 'docker rm -f $name >/dev/null 2>&1 || true; docker rmi -f $name >/dev/null 2>&1 || true; rm -rf "$work"' EXIT
mkdir -p "$work/app" "$work/ctx/tmp"; cd "$work/app"
printf 'module app\ngo 1.22\n' > go.mod
"$slipway" keygen -out "$work/key" > "$work/pub"; export SLIPWAY_SIGNING_KEY_FILE="$work/key"
ship() { printf 'package main\nimport ("fmt";"net/http";"os")\nfunc main(){ http.HandleFunc("/",func(w http.ResponseWriter,r *http.Request){fmt.Fprint(w,"%s")}); http.ListenAndServe("127.0.0.1:"+os.Getenv("PORT"),nil)}\n' "$1" > main.go
  [ -f slipway.json ] || { "$slipway" init -app app; sed -i 's/"5s"/"500ms"/' slipway.json; }
  "$slipway" pack -version "$1"; "$slipway" publish -version "$1" -store "dir:$work/store"; }
ship 1.0.0 > "$work/build" 2>&1 || { cat "$work/build"; exit 1; }
CGO_ENABLED=0 go build -C "$root" -o "$work/ctx/slipway" ./cmd/slipway
echo "{\"dir\":\"/tmp/s\",\"store\":\"dir:/store\",\"keys\":[\"$(grep -o 'slipway-pub-[^ ]*' "$work/pub")\"],\"service\":{\"app\":\"app\"},\"listen\":{\"PORT\":\":8080\"},\"poll\":\"200ms\"}" > "$work/ctx/slipway.agent.json"
printf 'FROM scratch\nCOPY . /\nENTRYPOINT ["/slipway","run"]\n' > "$work/ctx/Dockerfile"
docker build -q -t $name "$work/ctx" >/dev/null
docker run -d --init --name $name -p 127.0.0.1::8080 -v "$work/store:/store:ro" $name >/dev/null
addr=$(docker port $name 8080 | head -1)
want() { for _ in $(seq 100); do [ "$(curl -s -m 2 "$addr" || true)" = "$1" ] && return; sleep 0.1; done; docker logs $name; echo "FAIL container: never served $1"; exit 1; }
want 1.0.0; ship 1.1.0 >> "$work/build" 2>&1; want 1.1.0
docker stop -t 10 $name >/dev/null; code=$(docker inspect -f '{{.State.ExitCode}}' $name)
[ "$code" = 0 ] || { echo "FAIL container: exit code $code on stop"; exit 1; }
echo "ok   container: installed, updated live, stopped cleanly"
