#!/usr/bin/env bash
# Kills slipway with SIGKILL at random moments while good and broken releases keep arriving.
# Afterwards the newest good release must be running, exactly once. Needs Node. About 45 seconds.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd); slipway=${SLIPWAY:-$root/slipway}
work=$(mktemp -d "${TMPDIR:-/tmp}/slipway-chaos.XXXXXX"); agent=""
trap '[ -z "$agent" ] || kill "$agent" 2>/dev/null || true; sleep 1; rm -rf "$work"' EXIT
cd "$work"; mkdir app; cd app
echo '{"name":"app","main":"index.js"}' > package.json; echo '//' > index.js
"$slipway" keygen -out "$work/key" > "$work/pub"; export SLIPWAY_SIGNING_KEY_FILE="$work/key"
"$slipway" init -app app >/dev/null; sed -i 's/"5s"/"300ms"/; s/"60s"\|"1m0s"/"2s"/' slipway.json
port=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])')
echo "{\"dir\":\"$work/server\",\"store\":\"dir:$work/store\",\"keys\":[\"$(grep -o 'slipway-pub-[^ ]*' "$work/pub")\"],\"service\":{\"app\":\"app\"},\"listen\":{\"PORT\":\"127.0.0.1:$port\"},\"poll\":\"100ms\",\"drain\":\"1s\"}" > "$work/agent.json"
ship() { printf '%s\nrequire("http").createServer((q,r)=>r.end("%s")).listen(process.env.PORT,"127.0.0.1")\n' "$2" "$1" > index.js
  { "$slipway" pack -version "$1"; "$slipway" publish -version "$1" -store "dir:$work/store"; } >> "$work/build" 2>&1; }
up() { "$slipway" run -config "$work/agent.json" < /dev/null >> "$work/log" 2>&1 & agent=$!; }
serves() { local until=$((SECONDS+20)); while [ $SECONDS -lt $until ]; do [ "$(curl -s -m 2 "localhost:$port" || true)" = "$1" ] && return; sleep 0.1; done
  tail -20 "$work/log"; echo "FAIL chaos: not serving $1"; exit 1; }
kills=0; bad=0; ship 1.0.0 ""; good=1.0.0
# First install: there is no state yet, so every start has to begin from scratch.
for ms in 005 010 020 030 050 080 120 200 300 500; do up; sleep 0.$ms; kill -9 $agent; wait $agent 2>/dev/null || true; kills=$((kills+1)); done
up; serves 1.0.0
end=$((SECONDS+30)); n=0
while [ $SECONDS -lt $end ]; do
  n=$((n+1)); v=1.$n.0
  case $((RANDOM%4)) in
    0) ship $v 'process.exit(3)'; bad=$((bad+1)) ;;
    1) ship $v 'setInterval(()=>{},1e3); return'; bad=$((bad+1)) ;;
    *) ship $v ""; good=$v ;;
  esac
  sleep 0.$((RANDOM%9+1))
  if [ $((RANDOM%2)) = 0 ]; then kill -9 $agent; wait $agent 2>/dev/null || true; kills=$((kills+1)); python3 -m json.tool "$work/server/state.json" >/dev/null || { echo "FAIL chaos: state file damaged"; exit 1; }; up; fi
done
n=$((n+1)); good=1.$n.0; ship $good ""
serves $good
sleep 2; copies=$(pgrep -fc "^node index.js" -u "$(id -u)" || true); mine=0
for p in $(pgrep -f "^node index.js" || true); do case $(readlink /proc/$p/cwd) in "$work"*) mine=$((mine+1));; esac; done
[ $mine = 1 ] || { echo "FAIL chaos: $mine copies are running"; exit 1; }
echo "ok   chaos: $n releases, $bad broken, slipway killed $kills times; newest good one runs exactly once"
