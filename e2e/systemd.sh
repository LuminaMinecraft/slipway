#!/usr/bin/env bash
# Host-level systemd integration test. Requires Go, Node, curl and passwordless sudo.
set -euo pipefail
[ "${CI:-}" = true ] || { echo "FAIL systemd: set CI=true to run this host-changing test" >&2; exit 1; }
root=$(cd "$(dirname "$0")/.." && pwd)
slipway=${SLIPWAY:-$root/slipway}
work=$(mktemp -d "${TMPDIR:-/tmp}/slipway-e2e-systemd.XXXXXX")
token="slipway-e2e-$(date +%s)-$$"
port=$(python3 -c 'import socket;s=socket.socket();s.bind(("127.0.0.1",0));print(s.getsockname()[1]);s.close()')
storeport=$(python3 -c 'import socket;s=socket.socket();s.bind(("127.0.0.1",0));print(s.getsockname()[1]);s.close()')
unit=/etc/systemd/system/web.service
installed=0 storepid=""
fail() { echo "FAIL systemd: $*" >&2; sudo journalctl -u web -n 100 --no-pager >&2 || true; exit 1; }
cleanup() {
  [ -z "$storepid" ] || kill "$storepid" 2>/dev/null || true
  if [ "$installed" = 1 ]; then
    sudo systemctl stop web >/dev/null 2>&1 || true
    sudo systemctl disable web >/dev/null 2>&1 || true
    sudo rm -f "$unit" /etc/web.json /etc/web.env /usr/local/bin/slipway /etc/slipway-systemd-e2e
    sudo rm -rf /var/lib/web
    sudo userdel web >/dev/null 2>&1 || true
    sudo systemctl daemon-reload >/dev/null 2>&1 || true
  fi
  rm -rf "$work"
}
trap cleanup EXIT
trap 'fail "command failed at line $LINENO: $BASH_COMMAND"' ERR
command -v go >/dev/null || fail "Go is required"
command -v node >/dev/null || fail "Node is required"
command -v curl >/dev/null || fail "curl is required"
sudo -n true || fail "passwordless sudo is required"
case "$(systemctl is-system-running 2>/dev/null || true)" in running|degraded|starting|initializing) ;; *) false ;; esac || fail "systemd must be running"
[ ! -e "$unit" ] && [ ! -e /etc/web.json ] && [ ! -e /etc/web.env ] && [ ! -e /usr/local/bin/slipway ] && [ ! -e /var/lib/web ] || fail "web service paths already exist; refusing to overwrite them"
mkdir -p "$work/app"
if [ ! -x "$slipway" ]; then CGO_ENABLED=0 go build -C "$root" -o "$work/slipway" ./cmd/slipway || fail "build failed"; slipway="$work/slipway"; fi
"$slipway" keygen -out "$work/key" >"$work/pub" 2>"$work/keygen.log" || fail "keygen failed"
pub=$(grep -o 'slipway-pub-[^ ]*' "$work/pub" | head -1)
[ -n "$pub" ] || fail "keygen did not print a public key"
export SLIPWAY_SIGNING_KEY_FILE="$work/key"
app="$work/app"
cat >"$app/go.mod" <<'EOF'
module systemd-e2e-app

go 1.22
EOF
cat >"$app/slipway.json" <<EOF
{"app":"web","store":"dir:$work/store","build":["go build -o web ."],"files":[{"from":"web","to":"web"}],"run":{"command":["./web"],"ready":{"http":"http://127.0.0.1:\${PORT}/health","timeout":"2s","hold":"300ms"}}}
EOF
ship() {
  local version=$1 value=$2 broken=${3:-}
  cat >"$app/main.go" <<EOF
package main
import ("fmt";"net/http";"os")
func main(){v:="$value";fmt.Fprintln(os.Stderr,"SYSTEMD_E2E_APP_STARTED",v);http.HandleFunc("/health",func(w http.ResponseWriter,r *http.Request){if "$broken"=="broken"{http.Error(w,"not ready",503);return};fmt.Fprint(w,"ok")});http.HandleFunc("/",func(w http.ResponseWriter,r *http.Request){fmt.Fprint(w,v)});if err:=http.ListenAndServe("127.0.0.1:"+os.Getenv("PORT"),nil);err!=nil{panic(err)}}
EOF
  publish "$version"
}
publish() {
  local version=$1
  (cd "$app" && "$slipway" pack -version "$version" && "$slipway" publish -version "$version" -store "dir:$work/store") >>"$work/build.log" 2>&1 || { tail -60 "$work/build.log" >&2; fail "could not publish $version"; }
}
cat >"$work/store_server.js" <<'EOF'
const http=require('http'),fs=require('fs'),path=require('path'),root=path.resolve(process.argv[2]),token=fs.readFileSync(process.argv[3],'utf8').trim();
http.createServer((q,s)=>{if(q.headers.authorization!==`Bearer ${token}`){s.writeHead(401);return s.end('unauthorized')}const p=path.resolve(root,decodeURIComponent(q.url.slice(1)));if(!p.startsWith(root+path.sep)){s.writeHead(403);return s.end()}fs.createReadStream(p).on('error',()=>{s.writeHead(404);s.end()}).pipe(s)}).listen(Number(process.argv[4]),'127.0.0.1');
EOF
mkdir -p "$work/store"
printf '%s\n' "$token" >"$work/token"
serve_store() { node "$work/store_server.js" "$work/store" "$work/token" "$storeport" >>"$work/store.log" 2>&1 & storepid=$!; for _ in $(seq 100); do curl -s -o /dev/null "http://127.0.0.1:$storeport/" && return; sleep .1; done; fail "the test store did not start"; }
serve_store
[ "$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$storeport/web/channels/stable.json")" = 401 ] || fail "the store does not insist on its token"
ship 1.0.0 first
[ -z "$(id -u web 2>/dev/null || true)" ] || fail "web user already exists; refusing to change it"
sudo useradd --system --home-dir /var/lib/web --shell /usr/sbin/nologin web || fail "could not create web user"
installed=1
CGO_ENABLED=0 go build -C "$root" -o "$work/slipway-installed" ./cmd/slipway || fail "build failed"
sudo install -o root -g root -m 0755 "$work/slipway-installed" /usr/local/bin/slipway
sed -e "s#\"store\": \"github:YOUR-ORG/releases\"#\"store\": \"http://127.0.0.1:$storeport\"#" -e "s#\"slipway-pub-REPLACE-ME\"#\"$pub\"#" -e "s#\":8080\"#\":$port\"#" "$root/deploy/web.json" | sudo tee /etc/web.json >/dev/null
sudo chown root:root /etc/web.json; sudo chmod 0644 /etc/web.json
printf 'SLIPWAY_TOKEN=%s\n' "$token" | sudo tee /etc/web.env >/dev/null
sudo chown root:root /etc/web.env; sudo chmod 0600 /etc/web.env
sudo install -o root -g root -m 0644 "$root/deploy/slipway.service" "$unit"
python3 -c 'import json,sys; c=json.load(open("/etc/web.json")); c["poll"]="500ms"; json.dump(c,sys.stdout,indent=2)' >"$work/web.json"
sudo tee /etc/web.json <"$work/web.json" >/dev/null
[ "$(sudo stat -c '%U:%G:%a' /usr/local/bin/slipway)" = root:root:755 ] || fail "binary permissions are not root:root 0755"
[ "$(sudo stat -c '%U:%G:%a' /etc/web.json)" = root:root:644 ] || fail "config permissions are not root:root 0644"
[ "$(sudo stat -c '%U:%G:%a' /etc/web.env)" = root:root:600 ] || fail "environment file permissions are not root:root 0600"
[ "$(sudo stat -c '%U:%G:%a' "$unit")" = root:root:644 ] || fail "unit permissions are not root:root 0644"
sudo systemctl daemon-reload
sudo systemctl enable --now web >/dev/null || fail "service did not start"
wait_body() {
  local expected=$1 deadline=$((SECONDS+20)) got=""
  while [ "$SECONDS" -lt "$deadline" ]; do
    got=$(curl -fsS --max-time 1 "http://127.0.0.1:$port/" 2>/dev/null || true)
    [ "$got" = "$expected" ] && return 0
    sleep .1
  done
  fail "expected response $expected, got ${got:-no response}"
}
wait_body first
echo "ok   systemd: first signed release installed from token-protected HTTP store"
cat >"$work/load.py" <<'PY'
import sys,time,urllib.request
url=sys.argv[1];end=time.monotonic()+12;n=0;bad=[]
while time.monotonic()<end:
 try:
  with urllib.request.urlopen(url,timeout=1) as r:
   if r.status!=200:bad.append(str(r.status))
   r.read()
 except Exception as e:bad.append(str(e))
 n+=1;time.sleep(.025)
open(sys.argv[2],'w').write(f"{n} {len(bad)}\n")
PY
python3 "$work/load.py" "http://127.0.0.1:$port/" "$work/load.out" & loadpid=$!
sleep .5
ship 1.1.0 live
wait_body live
wait "$loadpid" || fail "load request process failed"
read -r requests failures <"$work/load.out"
[ "$failures" = 0 ] || fail "$failures failed requests across $requests update requests"
echo "ok   systemd: live update served $requests requests with zero failures below 50 requests/second"
ship 1.2.0 busted broken
sleep 3
wait_body live
echo "ok   systemd: broken release was undone and prior release kept serving"
sudo /usr/local/bin/slipway status -config /etc/web.json >"$work/status" 2>&1 || fail "root status failed"
sudo /usr/local/bin/slipway rollback -config /etc/web.json >"$work/rollback" 2>&1 || fail "root rollback failed"
wait_body first
[ "$(stat -c %U /var/lib/web)" = web ] || fail "root CLI changed StateDirectory ownership"
sudo systemctl is-active --quiet web || fail "root CLI stopped service"
echo "ok   systemd: root status and rollback worked without changing ownership"
sudo systemctl restart web || fail "restart failed"; wait_body first
sudo systemctl stop web || fail "stop failed"
if curl -fsS --max-time 1 "http://127.0.0.1:$port/" >/dev/null 2>&1; then fail "port still served after stop"; fi
sudo systemctl start web || fail "start failed"; wait_body first
echo "ok   systemd: systemctl restart, stop and start worked"
sudo systemctl kill --kill-who=main --signal=KILL web || fail "could not kill slipway"
wait_body first
sleep 1
count=$(pgrep -xc web || true)
[ "$count" = 1 ] || fail "expected exactly one app process after recovery, found $count"
echo "ok   systemd: recovered from SIGKILL with exactly one app process"
kill "$storepid"; wait "$storepid" 2>/dev/null || true; storepid=""
sudo systemctl restart web || fail "service failed to restart with store down"
wait_body first
echo "ok   systemd: started saved release from disk with store stopped"
cat >"$app/main.go" <<'EOF'
package main
import("fmt";"net/http";"os")
func main(){inside:=os.WriteFile("/var/lib/web/data/e2e-write",[]byte("ok"),0600);outside:=os.WriteFile("/etc/slipway-systemd-e2e",[]byte("bad"),0600);fmt.Fprintf(os.Stderr,"SYSTEMD_E2E_CONFINEMENT inside=%v outside=%v\n",inside,outside);http.HandleFunc("/health",func(w http.ResponseWriter,r *http.Request){fmt.Fprint(w,"ok")});http.HandleFunc("/",func(w http.ResponseWriter,r *http.Request){fmt.Fprint(w,"confinement")});if e:=http.ListenAndServe("127.0.0.1:"+os.Getenv("PORT"),nil);e!=nil{panic(e)}}
EOF
publish 1.3.0
serve_store
wait_body confinement
[ -f /var/lib/web/data/e2e-write ] || fail "app could not write under StateDirectory"
[ ! -e /etc/slipway-systemd-e2e ] || fail "app wrote to protected /etc"
echo "ok   systemd: ProtectSystem=strict permits data writes and denies /etc writes"
app_pid=$(pgrep -x web | head -1)
sudo cat "/proc/$app_pid/environ" | tr '\0' '\n' >"$work/environ"
grep -q '^PORT=' "$work/environ" || fail "could not read the app's environment"
if grep -Fq "$token" "$work/environ"; then fail "token leaked into app environment"; fi
sudo journalctl -u web --no-pager >"$work/journal"
if grep -Fq "$token" "$work/journal"; then fail "token leaked into journal"; fi
ps auxww >"$work/ps"
if grep -Fq "$token" "$work/ps"; then fail "token leaked into process listing"; fi
grep -q SYSTEMD_E2E_APP_STARTED "$work/journal" || fail "journal lacks app output"
echo "ok   systemd: token absent from app environment, journal and ps; app output reached journal"
# Ports below 1024 need the line that the unit file mentions.
sudo sed -i 's/^# *AmbientCapabilities=/AmbientCapabilities=/' "$unit"; sudo sed -i "s#\":$port\"#\":80\"#" /etc/web.json
sudo systemctl daemon-reload; sudo systemctl restart web || fail "restart on port 80 failed"; port=80
wait_body confinement
echo "ok   systemd: serves port 80 with AmbientCapabilities"

