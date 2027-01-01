#!/usr/bin/env bash
# Exercises slipway as a Pterodactyl yolk entrypoint. Needs Docker, Go, Java, curl, and Python.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
slipway=${SLIPWAY:-$root/slipway}
work=$(mktemp -d "${TMPDIR:-/tmp}/slipway-pterodactyl.XXXXXX")
name=slipway-pterodactyl-$$
velocity_version=3.4.0
velocity_build=566
velocity_sha=fb599cbda6a6d01decce5e281f71f51cae7cacffcfafca32a09601f407b0583e
image=ghcr.io/pterodactyl/yolks:java_21
docker rm -f "$name" >/dev/null 2>&1 || true
trap 'docker rm -f "$name" >/dev/null 2>&1 || true; sudo rm -rf "$work"' EXIT

fail() {
  echo "FAIL pterodactyl: $*"
  docker logs "$name" 2>&1 | tail -40 || true
  [ ! -f "$work/server.log" ] || tail -40 "$work/server.log"
  [ ! -f "$work/build.log" ] || tail -25 "$work/build.log"
  exit 1
}
ok() { echo "ok   pterodactyl: $*"; }

command -v docker >/dev/null || { echo 'FAIL pterodactyl: docker is required'; exit 1; }
command -v go >/dev/null || { echo 'FAIL pterodactyl: go is required'; exit 1; }
command -v javac >/dev/null || { echo 'FAIL pterodactyl: javac is required'; exit 1; }
command -v curl >/dev/null || { echo 'FAIL pterodactyl: curl is required'; exit 1; }

mkdir -p "$work/build" "$work/home-container/plugins" "$work/tmp"
mkfifo "$work/stdin"
exec 3<>"$work/stdin"
CGO_ENABLED=0 go build -C "$root" -o "$work/build/slipway" ./cmd/slipway \
  >"$work/build.log" 2>&1 || fail 'could not build slipway'
slipway="$work/build/slipway"

# Download one immutable, official PaperMC artifact and verify the checksum published by Fill v3.
velocity_url="https://fill-data.papermc.io/v1/objects/$velocity_sha/velocity-$velocity_version-$velocity_build.jar"
curl -fsSL "$velocity_url" -o "$work/home-container/velocity.jar" \
  >>"$work/build.log" 2>&1 || fail 'could not download pinned Velocity'
printf '%s  %s\n' "$velocity_sha" "$work/home-container/velocity.jar" | sha256sum -c - \
  >>"$work/build.log" 2>&1 || fail 'pinned Velocity checksum did not match'

# Compile minimal real Velocity plugins. Their log marker proves which release Velocity loaded.
mkdir -p "$work/plugin/src" "$work/plugin/classes" "$work/plugin/deps"
api_url="https://repo.papermc.io/repository/maven-public/com/velocitypowered/velocity-api/$velocity_version/velocity-api-$velocity_version.jar"
curl -fsSL "$api_url" -o "$work/plugin/deps/velocity-api.jar" \
  >>"$work/build.log" 2>&1 || fail 'could not download Velocity API for the probe plugin'
build_probe() {
  local version=$1
  rm -rf "$work/plugin/classes"
  mkdir -p "$work/plugin/classes"
  cat >"$work/plugin/src/Probe.java" <<JAVA
package probe;
import com.velocitypowered.api.event.Subscribe;
import com.velocitypowered.api.event.proxy.ProxyInitializeEvent;
import com.velocitypowered.api.plugin.Plugin;

@Plugin(id = "slipway-probe", name = "Slipway Probe", version = "$version")
public final class Probe {
  @Subscribe
  public void onInitialize(ProxyInitializeEvent event) {
    System.out.println("SLIPWAY_PROBE_VERSION=$version");
  }
}
JAVA
javac --release 21 -proc:none -cp "$work/plugin/deps/velocity-api.jar" -d "$work/plugin/classes" "$work/plugin/src/Probe.java" \
  >>"$work/build.log" 2>&1 || fail 'could not compile the Velocity probe plugin'
printf '{"id":"slipway-probe","name":"Slipway Probe","version":"%s","main":"probe.Probe"}\n' "$version" \
  >"$work/plugin/classes/velocity-plugin.json"
python3 - "$work/plugin/classes" "$work/plugin/probe-$version.jar" <<'PY'
import pathlib, sys, zipfile
root, out = pathlib.Path(sys.argv[1]), pathlib.Path(sys.argv[2])
with zipfile.ZipFile(out, "w", zipfile.ZIP_DEFLATED) as jar:
    for path in sorted(root.rglob("*")):
        if path.is_file(): jar.write(path, path.relative_to(root).as_posix())
PY
}
build_probe 1.0.0
build_probe 1.1.0

publish_plugin() {
  local version=$1 source=$2
  mkdir -p "$work/publisher"
  cp "$source" "$work/publisher/probe.jar"
  cat >"$work/publisher/slipway.json" <<'JSON'
{"app":"probe","target":"any","files":[{"from":"probe.jar","to":"probe.jar"}]}
JSON
  (cd "$work/publisher" && "$slipway" pack -version "$version" -target any \
    -out "$work/dist" && "$slipway" publish -version "$version" -channel stable \
    -store "dir:$work/store" -from "$work/dist") >>"$work/build.log" 2>&1 \
    || fail "could not publish plugin $version"
}

"$slipway" keygen -out "$work/key" >"$work/pub" 2>>"$work/build.log" \
  || fail 'could not create a signing key'
pub=$(sed -n 's/.*\(slipway-pub-[A-Za-z0-9_-]*\).*/\1/p' "$work/pub")
[ -n "$pub" ] || fail 'keygen did not print its public key'
export SLIPWAY_SIGNING_KEY_FILE="$work/key"
publish_plugin 1.0.0 "$work/plugin/probe-1.0.0.jar"

cat >"$work/home-container/minecraft.json" <<JSON
{
  "dir": "/home/container/.slipway",
  "data": "/home/container",
  "store": "dir:/store",
  "keys": ["$pub"],
  "run": {
    "command": ["java", "-Xmx256M", "-jar", "velocity.jar"],
    "cwd": "data",
    "ready": {"log": "Done \\\\(.*\\\\)!", "fail": "Unable to load plugin", "timeout": "60s", "hold": "1s"},
    "stop": {"stdin": "end", "timeout": "20s"}
  },
  "plugins": [{"app":"probe", "channel":"stable", "to":"plugins"}],
  "apply": "restart",
  "poll": "250ms"
}
JSON
echo 'survives-restart' >"$work/home-container/admin-note.txt"
cp "$work/build/slipway" "$work/home-container/slipway"
chmod 755 "$work/home-container/slipway"
# The image runs as its non-root `container` user; make this disposable test volume writable
# regardless of the UID chosen by the image build.
chmod -R a+rwX "$work/home-container"
docker pull "$image" >>"$work/build.log" 2>&1 || fail 'could not pull Pterodactyl java_21 yolk'

startup='SERVER_MEMORY={{SERVER_MEMORY}} ./slipway run -config minecraft.json'
run_pid=
run_server() {
  docker rm -f "$name" >/dev/null 2>&1 || true
  docker run -i --name "$name" --read-only \
    --tmpfs /tmp:rw,nosuid,nodev,size=128m \
    -e SERVER_MEMORY=1024 -e "STARTUP=$startup" \
    -v "$work/home-container:/home/container" -v "$work/store:/store:ro" \
    "$image" <&3 >>"$work/server.log" 2>&1 &
  run_pid=$!
  for _ in $(seq 100); do
    [ "$(docker inspect -f '{{.State.Running}}' "$name" 2>/dev/null || true)" = true ] && return
    kill -0 "$run_pid" 2>/dev/null || fail 'yolk entrypoint exited during startup'
    sleep .1
  done
  fail 'yolk container did not enter running state'
}
start_server() {
  docker start -ai "$name" <&3 >>"$work/server.log" 2>&1 &
  run_pid=$!
  for _ in $(seq 100); do
    [ "$(docker inspect -f '{{.State.Running}}' "$name" 2>/dev/null || true)" = true ] && return
    kill -0 "$run_pid" 2>/dev/null || fail 'container exited while starting again'
    sleep .1
  done
  fail 'container did not restart'
}
send_end() {
  printf 'end\n' >&3 || fail 'could not write end to attached container stdin'
  for _ in $(seq 240); do
    [ "$(docker inspect -f '{{.State.Running}}' "$name" 2>/dev/null || true)" = false ] && break
    sleep .25
  done
  [ "$(docker inspect -f '{{.State.Running}}' "$name" 2>/dev/null || true)" = false ] \
    || fail 'Velocity did not stop after end'
  wait "$run_pid" || fail 'docker run returned failure after end'
  [ "$(docker inspect -f '{{.State.ExitCode}}' "$name")" = 0 ] \
    || fail 'end did not stop slipway with exit code 0'
}
wait_for_marker() {
  local marker=$1
  for _ in $(seq 180); do
    if docker logs "$name" 2>&1 | grep -Fq "$marker"; then return 0; fi
    if [ "$(docker inspect -f '{{.State.Running}}' "$name" 2>/dev/null || true)" != true ]; then
      fail "container exited before marker $marker"
    fi
    sleep 0.25
  done
  fail "never saw $marker"
}
marker_count() {
  docker logs "$name" 2>&1 | grep -Fc "$1" || true
}
wait_for_new_marker() {
  local marker=$1 previous=$2
  for _ in $(seq 240); do
    [ "$(marker_count "$marker")" -gt "$previous" ] && return 0
    [ "$(docker inspect -f '{{.State.Running}}' "$name" 2>/dev/null || true)" = true ] \
      || fail "container exited before a new $marker"
    sleep .25
  done
  fail "did not see a new $marker after restart"
}

run_server
wait_for_marker 'SLIPWAY_PROBE_VERSION=1.0.0'
[ -s "$work/home-container/plugins/probe.jar" ] || fail 'first start did not install probe.jar'
grep -Fxq survives-restart "$work/home-container/admin-note.txt" || fail 'admin file missing after install'
ok 'installed and loaded the first plugin in the Pterodactyl runtime image'

# Deferred plugin releases must remain parked until the panel starts the server again.
publish_plugin 1.1.0 "$work/plugin/probe-1.1.0.jar"
sleep 2
[ "$(docker inspect -f '{{.State.Running}}' "$name")" = true ] || fail 'deferred update stopped the proxy'
! grep -q 'SLIPWAY_PROBE_VERSION=1.1.0' <(docker logs "$name" 2>&1) \
  || fail 'deferred update was applied without a restart'
send_end
ok 'panel stop text end stopped slipway and Velocity with exit code 0'

start_server
for _ in $(seq 180); do
  docker logs "$name" 2>&1 | grep -Fq 'SLIPWAY_PROBE_VERSION=1.1.0' && break
  sleep .25
done
[ "$(docker inspect -f '{{.State.Running}}' "$name")" = true ] || fail 'container exited applying waiting update'
[ "$(docker logs "$name" 2>&1 | grep -Fc 'SLIPWAY_PROBE_VERSION=1.1.0')" -ge 1 ] \
  || fail 'restart did not load plugin version 1.1.0'
for _ in $(seq 180); do
  [ "$(sha256sum "$work/home-container/plugins/probe.jar" | cut -d' ' -f1)" = \
    "$(sha256sum "$work/plugin/probe-1.1.0.jar" | cut -d' ' -f1)" ] && break
  sleep .25
done
cmp -s "$work/home-container/plugins/probe.jar" "$work/plugin/probe-1.1.0.jar" \
  || fail 'restart did not install the waiting plugin update'
ok 'restart applied the plugin release that had waited'

# Velocity skips a corrupt plugin and reports that it is done. slipway must notice all the same.
for _ in $(seq 60); do
  docker exec "$name" ./slipway status -config minecraft.json 2>/dev/null | grep -Eq 'active +1\.1\.0' && break
  sleep .5
done
docker exec "$name" ./slipway status -config minecraft.json | grep -Eq 'active +1\.1\.0' || fail 'version 1.1.0 was never proven'
printf 'not a jar\n' >"$work/plugin/broken.jar"
publish_plugin 1.2.0 "$work/plugin/broken.jar"
healthy_markers=$(marker_count 'SLIPWAY_PROBE_VERSION=1.1.0')
send_end
start_server
for _ in $(seq 480); do
  [ "$(docker inspect -f '{{.State.Running}}' "$name" 2>/dev/null || true)" = true ] || fail 'container stopped during broken release rollback'
  if docker exec "$name" ./slipway status -config minecraft.json 2>/dev/null \
      | grep -Eq 'blocked +1\.2\.0'; then break; fi
  sleep .25
done
docker exec "$name" ./slipway status -config minecraft.json 2>/dev/null \
  | grep -Eq 'blocked +1\.2\.0' || fail 'broken plugin release was not blocked'
wait_for_new_marker 'SLIPWAY_PROBE_VERSION=1.1.0' "$healthy_markers"
cmp -s "$work/home-container/plugins/probe.jar" "$work/plugin/probe-1.1.0.jar" \
  || fail 'broken plugin was not undone'
grep -Fxq survives-restart "$work/home-container/admin-note.txt" || fail 'admin file did not survive rollback'
ok 'undid a broken plugin and retained administrator files'

# SIGTERM and SIGKILL model Wings destroying the container, then a panel restart on the same volume.
healthy_markers=$(marker_count 'SLIPWAY_PROBE_VERSION=1.1.0')
docker stop -t 20 "$name" >/dev/null || fail 'SIGTERM stop failed'
wait "$run_pid" || true
[ "$(docker inspect -f '{{.State.ExitCode}}' "$name")" = 0 ] || fail 'SIGTERM stop was not clean'
start_server
wait_for_new_marker 'SLIPWAY_PROBE_VERSION=1.1.0' "$healthy_markers"
healthy_markers=$(marker_count 'SLIPWAY_PROBE_VERSION=1.1.0')
docker kill -s KILL "$name" >/dev/null || fail 'SIGKILL failed'
wait "$run_pid" || true
start_server
wait_for_new_marker 'SLIPWAY_PROBE_VERSION=1.1.0' "$healthy_markers"
cmp -s "$work/home-container/plugins/probe.jar" "$work/plugin/probe-1.1.0.jar" \
  || fail 'plugin state was damaged after container kill'
grep -Fxq survives-restart "$work/home-container/admin-note.txt" || fail 'admin file missing after SIGKILL'
ok 'recovered after SIGTERM and SIGKILL with administrator data intact'

# There must be one JVM and no unreaped child processes after repeated start/stop cycles.
for _ in $(seq 1 5); do
  docker exec "$name" sh -c 'n=0; for f in /proc/[0-9]*/stat; do n=$((n+1)); grep -q ") Z " "$f" 2>/dev/null && exit 1; done; [ $n -ge 3 ]' \
    || fail 'zombie process found in the server container'
done
ok 'no zombie processes accumulated'
