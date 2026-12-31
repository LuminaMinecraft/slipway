#!/usr/bin/env bash
# The whole thing: a real Pterodactyl Panel and Wings, our egg, and a server controlled through
# the Panel's API. Changes the machine (Wings needs root), so it only runs in CI.
set -euo pipefail
[ "${CI:-}" = true ] || { echo "FAIL panel: set CI=true to run this host-changing test" >&2; exit 1; }
root=$(cd "$(dirname "$0")/.." && pwd); work=$(mktemp -d /tmp/slipway-panel.XXXXXX)
panel_image=ghcr.io/pterodactyl/panel:v1.15.3; wings_version=v1.13.6
wings_sha=ce89437f232227cb7a5939e37babbdf4ec320f4b78a096ba1805840579a27ef3
api_sha_url=https://repo.papermc.io/repository/maven-public/com/velocitypowered/velocity-api/3.4.0/velocity-api-3.4.0.jar
ip=$(ip -4 route get 1.1.1.1 | sed -n 's/.* src \([0-9.]*\).*/\1/p'); panel=http://$ip:8000; web=""; wings=""; uuid=""
random() { openssl rand -hex 16; }
fail() {
  echo "FAIL panel: $*"
  [ -z "$uuid" ] || { echo "--- server"; docker logs "$uuid" 2>&1 | tail -40; sudo ls -la "/var/lib/pterodactyl/volumes/$uuid" 2>/dev/null | head -20; }
  echo "--- wings"; tail -30 "$work/wings.log" 2>/dev/null; echo "--- install"; sudo sh -c 'tail -40 /var/log/pterodactyl/install/*.log' 2>/dev/null
  echo "--- panel"; docker logs e2e-panel 2>&1 | tail -15; docker exec e2e-panel sh -c 'tail -c 3000 storage/logs/laravel-*.log' 2>/dev/null; cat "$work/last" 2>/dev/null; exit 1
}
cleanup() { [ -z "$wings" ] || sudo kill "$wings" 2>/dev/null; [ -z "$web" ] || kill "$web" 2>/dev/null; docker rm -f e2e-panel e2e-db e2e-redis ${uuid:-} >/dev/null 2>&1; sudo rm -rf "$work"; }
trap cleanup EXIT; trap 'fail "line $LINENO: $BASH_COMMAND"' ERR
ok() { echo "ok   panel: $*"; }

# --- slipway, a plugin, and a web server that stands in for the downloads and the store
mkdir -p "$work/www/release" "$work/plugin"; cd "$work/plugin"
CGO_ENABLED=0 go build -C "$root" -o "$work/www/release/slipway-linux-amd64" ./cmd/slipway; slipway=$work/www/release/slipway-linux-amd64
(cd "$work/www/release" && sha256sum slipway-linux-amd64 > SHA256SUMS)
"$slipway" keygen -out "$work/key" > "$work/pub"; pub=$(grep -o 'slipway-pub-[^ ]*' "$work/pub"); export SLIPWAY_SIGNING_KEY_FILE=$work/key
curl -fsSL -o "$work/api.jar" "$api_sha_url"
echo '{"app":"probe","target":"any","files":[{"from":"probe.jar"}]}' > slipway.json
ship() { # version, or "broken"
  rm -rf classes; mkdir -p classes src
  cat > src/Probe.java <<J
package probe;
@com.velocitypowered.api.plugin.Plugin(id = "probe", name = "Probe", version = "$1")
public final class Probe {
  @com.velocitypowered.api.event.Subscribe
  public void on(com.velocitypowered.api.event.proxy.ProxyInitializeEvent e) { ${2:-} System.out.println("PROBE $1 loaded"); }
}
J
  javac --release 21 -proc:none -cp "$work/api.jar" -d classes src/Probe.java
  echo "{\"id\":\"probe\",\"name\":\"Probe\",\"version\":\"$1\",\"main\":\"probe.Probe\"}" > classes/velocity-plugin.json
  (cd classes && jar cf ../probe.jar .)
  "$slipway" pack -version "$1" >/dev/null 2>&1 && "$slipway" publish -version "$1" -store "dir:$work/www/store" >/dev/null 2>&1 || fail "could not publish $1"
}
ship 1.0.0
python3 -m http.server 9000 --bind 0.0.0.0 --directory "$work/www" >/dev/null 2>&1 & web=$!

# --- the Panel
db=$(random)
docker network create e2e-panel >/dev/null
docker run -d --name e2e-db --network e2e-panel -e MARIADB_PASSWORD="$db" -e MARIADB_RANDOM_ROOT_PASSWORD=yes -e MARIADB_DATABASE=panel -e MARIADB_USER=pterodactyl mariadb:11.4 >/dev/null
docker run -d --name e2e-redis --network e2e-panel redis:7.4-alpine >/dev/null
for _ in $(seq 60); do docker exec e2e-db healthcheck.sh --connect --innodb_initialized >/dev/null 2>&1 && break; sleep 1; done
docker run -d --name e2e-panel --network e2e-panel -p 8000:80 -e APP_URL="$panel" -e APP_ENV=production -e APP_ENVIRONMENT_ONLY=true -e APP_KEY="$(random)" -e HASHIDS_SALT="$(random)" \
  -e DB_HOST=e2e-db -e DB_PORT=3306 -e DB_DATABASE=panel -e DB_USERNAME=pterodactyl -e DB_PASSWORD="$db" -e CACHE_STORE=redis -e CACHE_DRIVER=redis -e SESSION_DRIVER=redis -e QUEUE_CONNECTION=redis -e REDIS_HOST=e2e-redis \
  -e MAIL_MAILER=log -e MAIL_FROM_ADDRESS=noreply@example.com -e APP_SERVICE_AUTHOR=noreply@example.com -e RECAPTCHA_ENABLED=false "$panel_image" >/dev/null
for _ in $(seq 120); do [ "$(curl -s -o /dev/null -w '%{http_code}' "$panel/auth/login")" = 200 ] && break; sleep 1; done
[ "$(curl -s -o /dev/null -w '%{http_code}' "$panel/auth/login")" = 200 ] || fail "the Panel did not come up"
artisan() { docker exec e2e-panel php artisan "$@"; }
artisan p:user:make --email=e2e@example.com --username=e2e --name-first=E --name-last=E --password="$(random)Aa1" --admin=1 >/dev/null
artisan p:location:make --short=e2e --long=e2e >/dev/null
artisan p:node:make --name=e2e --description=e2e --locationId=1 --fqdn="$ip" --public=1 --scheme=http --proxy=0 --maintenance=0 --maxMemory=4096 --overallocateMemory=0 --maxDisk=8192 --overallocateDisk=0 --uploadSize=100 --daemonListeningPort=8081 --daemonSFTPPort=2022 --daemonBase=/var/lib/pterodactyl/volumes >/dev/null

# --- our egg, with only the download address changed to this test's own build
python3 - "$root/deploy/pterodactyl-egg.json" "$work/egg.json" "http://$ip:9000/release" <<'P'
import json, sys
e = json.load(open(sys.argv[1])); s = e["scripts"]["installation"]["script"]
old = 'from="https://github.com/LuminaMinecraft/slipway/releases/download/${SLIPWAY_VERSION}"'
assert s.count(old) == 1; e["scripts"]["installation"]["script"] = s.replace(old, 'from="%s"' % sys.argv[3]); json.dump(e, open(sys.argv[2], "w"))
P
docker cp "$work/egg.json" e2e-panel:/tmp/egg.json >/dev/null; docker exec e2e-panel chmod 644 /tmp/egg.json
artisan tinker --execute '
$u = \Pterodactyl\Models\User::first();
$egg = app(\Pterodactyl\Services\Eggs\Sharing\EggImporterService::class)->handle(new \Illuminate\Http\UploadedFile("/tmp/egg.json", "egg.json", null, null, true), 1);
foreach ($egg->variables as $v) { if (in_array($v->env_variable, explode(",", \Pterodactyl\Models\EggVariable::RESERVED_ENV_NAMES))) { echo "RESERVED ".$v->env_variable."\n"; } }
$p = []; foreach (\Pterodactyl\Services\Acl\Api\AdminAcl::getResourceList() as $r) { $p["r_".$r] = 3; }
$k = app(\Pterodactyl\Services\Api\KeyCreationService::class)->setKeyType(2)->handle(["memo" => "e2e", "user_id" => $u->id, "allowed_ips" => []], $p);
echo "EGG ".$egg->id."\nAPP ".$k->identifier.decrypt($k->token)."\nCLIENT ".$u->createToken("e2e", [])->plainTextToken."\n";' > "$work/last" 2>&1
egg=$(sed -n 's/^EGG //p' "$work/last"); app_key=$(sed -n 's/^APP //p' "$work/last"); client_key=$(sed -n 's/^CLIENT //p' "$work/last")
[ -n "$egg" ] && [ -n "$app_key" ] && [ -n "$client_key" ] || fail "could not import the egg or create keys"
! grep -q RESERVED "$work/last" || fail "the egg uses a reserved variable name"
ok "the Panel imported the egg"

# --- Wings
curl -fsSL -o "$work/wings" "https://github.com/pterodactyl/wings/releases/download/$wings_version/wings_linux_amd64"; echo "$wings_sha  $work/wings" | sha256sum -c - >/dev/null; chmod +x "$work/wings"
sudo mkdir -p /etc/pterodactyl; artisan p:node:configuration 1 --format=yaml | sudo tee /etc/pterodactyl/config.yml >/dev/null
sudo "$work/wings" --config /etc/pterodactyl/config.yml > "$work/wings.log" 2>&1 & sleep 1; wings=$(pgrep -f "^$work/wings" | head -1)
for _ in $(seq 60); do curl -s -o /dev/null "http://$ip:8081/" && break; sleep 1; done; curl -s -o /dev/null "http://$ip:8081/" || fail "Wings did not come up"

api() { # key, method, path, body
  local code; code=$(curl -s -o "$work/last" -w '%{http_code}' -X "$2" -H "Authorization: Bearer $1" -H 'Accept: application/json' -H 'Content-Type: application/json' ${4:+-d "$4"} "$panel/api/$3"); [ "${code:0:1}" = 2 ] || fail "$2 $3 answered $code"; }
api "$app_key" POST application/nodes/1/allocations "{\"ip\":\"$ip\",\"ports\":[\"25577\"]}"
api "$app_key" GET application/nodes/1/allocations; alloc=$(jq -r '.data[0].attributes.id' "$work/last")
api "$app_key" POST application/servers "{\"name\":\"e2e\",\"user\":1,\"egg\":$egg,\"docker_image\":\"ghcr.io/pterodactyl/yolks:java_21\",\"startup\":\"./slipway run\",\"environment\":{\"SLIPWAY_STORE\":\"http://$ip:9000/store\",\"SLIPWAY_PUBLIC_KEY\":\"$pub\",\"SLIPWAY_PLUGIN\":\"probe\",\"SLIPWAY_CHANNEL\":\"stable\",\"SLIPWAY_VERSION\":\"test\"},\"limits\":{\"memory\":1024,\"swap\":0,\"disk\":2048,\"io\":500,\"cpu\":0},\"feature_limits\":{\"databases\":0,\"allocations\":0,\"backups\":0},\"allocation\":{\"default\":$alloc}}"
uuid=$(jq -r .attributes.uuid "$work/last"); id=$(jq -r .attributes.identifier "$work/last"); files=/var/lib/pterodactyl/volumes/$uuid
for _ in $(seq 150); do api "$app_key" GET "application/servers/$(jq -r .attributes.id "$work/last")" ; [ "$(jq -r .attributes.container.installed "$work/last")" = 1 ] && break; sleep 2; done
[ "$(jq -r .attributes.container.installed "$work/last")" = 1 ] || fail "the server was not installed"
sudo test -x "$files/slipway" && sudo test -s "$files/velocity.jar" || fail "the install script left files out"
ok "Wings ran the egg's install script"

state() { api "$client_key" GET "client/servers/$id/resources"; jq -r .attributes.current_state "$work/last"; }
until_state() { for _ in $(seq 150); do [ "$(state)" = "$1" ] && return; sleep 1; done; fail "the server never became $1, it is $(state)"; }
power() { api "$client_key" POST "client/servers/$id/power" "{\"signal\":\"$1\"}"; }
console() { docker logs "$uuid" > "$work/console" 2>&1 || true; }
loaded() { for _ in $(seq 60); do console; grep -q "PROBE $1 loaded" "$work/console" && return; sleep 1; done; fail "plugin $1 was not loaded"; }
power start; until_state running; loaded 1.0.0
ok "Start works, the Panel sees the server as running, and the plugin was installed"
timeout 3 bash -c "</dev/tcp/$ip/25577" 2>/dev/null || fail "Velocity does not listen on the port the Panel assigned"
ok "the server uses the port from the Panel"

ship 1.1.0; sleep 2
api "$client_key" POST "client/servers/$id/command" '{"command":"velocity plugins"}'
for _ in $(seq 20); do console; grep -qi 'probe' <(sed '1,/PROBE 1.0.0/d' "$work/console") && break; sleep 1; done
grep -qi 'probe' <(sed '1,/PROBE 1.0.0/d' "$work/console") || fail "a console command did not reach Velocity"
ok "console commands from the Panel reach the server"
power restart; sleep 3; until_state running; loaded 1.1.0
ok "Restart applies the waiting plugin update"

ship 1.2.0 'if (true) throw new Error("boom"); else' # loads, but never says that it is ready... so:
sudo cp "$files/slipway.agent.json" "$work/agent.json"; sudo chmod a+r "$work/agent.json"
python3 - "$work/agent.json" <<'P'
import json, sys
c = json.load(open(sys.argv[1])); c["run"]["ready"] = {"log": "PROBE .* loaded", "timeout": "25s", "hold": "2s"}; json.dump(c, open(sys.argv[1], "w"))
P
sudo sh -c "cat '$work/agent.json' > '$files/slipway.agent.json'"
power stop; until_state offline
ok "Stop ends the server cleanly"
power start; until_state running; loaded 1.1.0
sudo grep -q '"1.2.0"' "$files/.slipway/state.json" || fail "the broken plugin was not blocked"
ok "a broken plugin is undone and the server comes back"
power kill; until_state offline; power start; until_state running; loaded 1.1.0
ok "the server starts again after Kill"
grep -qi 'crash' "$work/wings.log" && fail "Wings counted a crash" || true
power stop; until_state offline
