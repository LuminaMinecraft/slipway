#!/usr/bin/env bash
# A real Paper server with deploy/minecraft.json and a real plugin. Needs Java 21 (JDK) and network.
# Set EULA=true only if you accept https://aka.ms/MinecraftEULA.
set -euo pipefail
[ "${EULA:-}" = true ] || { echo "FAIL paper: set EULA=true if you accept the Minecraft EULA" >&2; exit 1; }
root=$(cd "$(dirname "$0")/.." && pwd); work=$(mktemp -d "${TMPDIR:-/tmp}/slipway-paper.XXXXXX"); server=$work/server; pid=""
sha=2b1e11c038d4ea44d7932c3bbd00c41b120f7e5b7824dd008fdc4dd18e5e8db1
fail() { echo "FAIL paper: $*"; tail -60 "$work/log" 2>/dev/null; exit 1; }
trap '[ -z "$pid" ] || kill "$pid" 2>/dev/null || true' EXIT; trap 'fail "line $LINENO: $BASH_COMMAND"' ERR
ok() { echo "ok   paper: $*"; }
mkdir -p "$server" "$work/plugin/src/shop"; cd "$server"
CGO_ENABLED=0 go build -C "$root" -o "$server/slipway" ./cmd/slipway; slipway=$server/slipway
curl -fsSL -o paper.jar "https://fill-data.papermc.io/v1/objects/$sha/paper-1.21.11-133.jar"; echo "$sha  paper.jar" | sha256sum -c - >/dev/null
echo "eula=true" > eula.txt
printf 'server-port=25599\nonline-mode=false\nlevel-type=minecraft\\:flat\nview-distance=2\nsimulation-distance=2\nmotd=changed by the admin\n' > server.properties
java -Dpaperclip.patchonly=true -jar paper.jar > "$work/patch.log" 2>&1 || { tail -20 "$work/patch.log"; fail "Paper could not unpack itself"; }
api=$(find libraries -name '*.jar' | tr '\n' ':')

"$slipway" keygen -out "$work/key" > "$work/pub"; export SLIPWAY_SIGNING_KEY_FILE=$work/key SERVER_MEMORY=1500
ship() { # version, code for onEnable; "corrupt" ships something that is no jar
  ( cd "$work/plugin"; echo '{"app":"shop","target":"any","files":[{"from":"Shop.jar"}]}' > slipway.json
    printf 'package shop;\npublic final class Shop extends org.bukkit.plugin.java.JavaPlugin {\n  @Override public void onEnable() { %s getLogger().info("SHOP %s enabled"); }\n}\n' "${2:-}" "$1" > src/shop/Shop.java
    printf "name: Shop\nmain: shop.Shop\nversion: '%s'\napi-version: '1.21'\n" "$1" > plugin.yml
    if [ "${2:-}" = corrupt ]; then echo "not a jar" > Shop.jar; else
      (cd "$server" && javac --release 21 -proc:none -nowarn -cp "$api" -d "$work/plugin/classes-$1" "$work/plugin/src/shop/Shop.java")
      cp plugin.yml "classes-$1/"; jar cf Shop.jar -C "classes-$1" .; fi
    "$slipway" pack -version "$1" && "$slipway" publish -version "$1" -store "dir:$work/store" ) > "$work/ship.log" 2>&1 || { tail -20 "$work/ship.log"; fail "could not ship $1"; }
}
ship 1.0.0
# The example as it is, with only the two placeholders filled in and a shorter poll.
jq --arg key "$(grep -o 'slipway-pub-[^ ]*' "$work/pub")" --arg store "dir:$work/store" '.keys=[$key] | .store=$store | .poll="1s"' "$root/deploy/minecraft.json" > minecraft.json
mkfifo "$work/console"; exec 3<>"$work/console"
start() { : > "$work/log"; ./slipway run -config minecraft.json <&3 >> "$work/log" 2>&1 & pid=$!; }
sees() { local end=$((SECONDS+${2:-150})); while [ $SECONDS -lt $end ]; do grep -Eq "$1" "$work/log" && return; kill -0 "$pid" 2>/dev/null || fail "slipway ended while waiting for: $1"; sleep .5; done; fail "never saw: $1"; }
status() { local end=$((SECONDS+120)); while [ $SECONDS -lt $end ]; do ./slipway status -config minecraft.json 2>/dev/null | grep -Eq "$1" && return; sleep .5; done; ./slipway status -config minecraft.json || true; fail "status never showed: $1"; }
typed() { echo "$1" >&3; }
stop() { typed stop; local code=0; wait "$pid" || code=$?; [ $code = 0 ] || fail "stop ended with code $code"; pid=""; }

start; sees 'SHOP 1.0.0 enabled'; sees 'Done \(.*\)! For help'; status 'active +1\.0\.0'
typed plugins; sees 'Shop' 20; typed 'scoreboard objectives add proof dummy'; sees 'Created new objective' 20
ok "installed the plugin into a real Paper server, and the console works"
ship 1.1.0; status 'waiting +1\.1\.0'; ! grep -q 'SHOP 1.1.0' "$work/log" || fail "the update did not wait"
stop; ok "the update waits while the server runs, and stop ends everything with code 0"
start; sees 'SHOP 1.1.0 enabled'; status 'active +1\.1\.0'; typed 'scoreboard objectives list'; sees 'proof' 20
[ "$(ls plugins/*.jar | wc -l)" = 1 ] || fail "two versions of the plugin: $(ls plugins)"
ok "the restart applied the update, and the world is intact"
ship 1.2.0 'if (true) throw new IllegalStateException("boom");'; status 'waiting +1\.2\.0'; stop
start; status 'blocked +1\.2\.0 .*Error occurred while enabling'; sees 'SHOP 1.1.0 enabled'; status 'active +1\.1\.0'
ok "a plugin that crashes in onEnable is undone, although Paper itself keeps running"
ship 1.3.0 corrupt; status 'waiting +1\.3\.0'; kill -9 "$pid"; wait "$pid" 2>/dev/null || true
start; status 'blocked +1\.3\.0 .*Could not load'; sees 'SHOP 1.1.0 enabled'; status 'active +1\.1\.0'; typed 'scoreboard objectives list'; sees 'proof' 20
grep -q 'changed by the admin' server.properties || fail "server.properties was lost"
ok "a corrupt plugin after SIGKILL is undone too; world and settings survived"
stop
