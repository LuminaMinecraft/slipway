#!/usr/bin/env bash
# Ships a tiny web app in one language: install 1.0.0, update live to 1.1.0, survive a broken
# 1.2.0-rc.1. Usage: e2e/language.sh go|rust|node|bun|python|java|kotlin|c|cpp   (needs that toolchain)
set -euo pipefail
lang=$1
root=$(cd "$(dirname "$0")/.." && pwd)
slipway=${SLIPWAY:-$root/slipway}
work=$(mktemp -d "${TMPDIR:-/tmp}/slipway-e2e-$lang.XXXXXX")
agent=""
trap '[ -z "$agent" ] || { kill "$agent" 2>/dev/null; wait "$agent" 2>/dev/null; } || true; rm -rf "$work"' EXIT
fail() { echo "FAIL $lang: $*"; tail -15 "$work/log" 2>/dev/null; exit 1; }
mkdir "$work/app" && cd "$work/app"

source_for() { # version, broken?
  local v=$1 die=$2
  case $lang in
    go) [ -f go.mod ] || printf 'module app\ngo 1.22\n' > go.mod
      printf 'package main\nimport ("fmt";"net/http";"os")\nfunc main(){ if %s {os.Exit(3)}; http.HandleFunc("/",func(w http.ResponseWriter,r *http.Request){fmt.Fprint(w,"%s")}); http.ListenAndServe("127.0.0.1:"+os.Getenv("PORT"),nil)}\n' "$die" "$v" > main.go ;;
    rust) mkdir -p src; printf '[package]\nname = "app"\nversion = "0.1.0"\nedition = "2021"\n' > Cargo.toml; printf 'version = 3\n\n[[package]]\nname = "app"\nversion = "0.1.0"\n' > Cargo.lock
      printf 'use std::io::{Read,Write};\nfn main(){ if %s {std::process::exit(3)} let l=std::net::TcpListener::bind(format!("127.0.0.1:{}",std::env::var("PORT").unwrap())).unwrap(); for s in l.incoming(){ if let Ok(mut s)=s { let mut b=[0;1024]; let _=s.read(&mut b); let _=s.write_all(b"HTTP/1.1 200 OK\\r\\nConnection: close\\r\\nContent-Length: %s\\r\\n\\r\\n%s"); } } }\n' "$die" "${#v}" "$v" > src/main.rs ;;
    node) echo '{"name":"app","version":"0.0.0","main":"index.js"}' > package.json
      printf 'if (%s) process.exit(3);\nrequire("http").createServer((q,r)=>r.end("%s")).listen(process.env.PORT,"127.0.0.1");\n' "$die" "$v" > index.js ;;
    bun) echo '{"name":"app","version":"0.0.0","module":"index.ts"}' > package.json
      printf 'if (%s) process.exit(3);\nBun.serve({port:Number(process.env.PORT),hostname:"127.0.0.1",fetch:()=>new Response("%s")});\n' "$die" "$v" > index.ts
      [ -f bun.lock ] || bun install --lockfile-only >/dev/null 2>&1; [ -f bun.lock ] || touch bunfig.toml ;;
    python) : > requirements.txt
      printf 'import os,sys\nfrom http.server import *\nif %s: sys.exit(3)\nclass H(BaseHTTPRequestHandler):\n  def do_GET(s): s.send_response(200); s.send_header("Content-Length","%s"); s.end_headers(); s.wfile.write(b"%s")\nThreadingHTTPServer(("127.0.0.1",int(os.environ["PORT"])),H).serve_forever()\n' "$([ "$die" = true ] && echo True || echo False)" "${#v}" "$v" > main.py ;;
    java) touch pom.xml
      printf 'public class Main { public static void main(String[] a) throws Exception { if (%s) System.exit(3); var s=com.sun.net.httpserver.HttpServer.create(new java.net.InetSocketAddress("127.0.0.1",Integer.parseInt(System.getenv("PORT"))),0); s.createContext("/",e->{byte[] b="%s".getBytes(); e.sendResponseHeaders(200,b.length); e.getResponseBody().write(b); e.close();}); s.start(); } }\n' "$die" "$v" > Main.java ;;
    kotlin) mkdir -p src/main/kotlin; echo 'rootProject.name = "app"' > settings.gradle.kts
      printf '#!/bin/sh\nexec gradle --no-daemon -q "$@"\n' > gradlew; chmod +x gradlew
      printf 'plugins { kotlin("jvm") version "2.1.21" }\nrepositories { mavenCentral() }\ntasks.jar { archiveFileName = "app.jar"; manifest { attributes("Main-Class" to "MainKt") }; duplicatesStrategy = DuplicatesStrategy.EXCLUDE; from(configurations.runtimeClasspath.get().map { zipTree(it) }) }\n' > build.gradle.kts
      printf 'import com.sun.net.httpserver.HttpServer\nfun main() { if (%s) System.exit(3); val s = HttpServer.create(java.net.InetSocketAddress("127.0.0.1", System.getenv("PORT").toInt()), 0); s.createContext("/") { e -> val b = "%s".toByteArray(); e.sendResponseHeaders(200, b.size.toLong()); e.responseBody.write(b); e.close() }; s.start() }\n' "$die" "$v" > src/main/kotlin/Main.kt ;;
    c|cpp) local ext=c; [ $lang = cpp ] && ext=cpp
      [ $lang = c ] && printf 'app: main.c\n\tcc -O2 -o app main.c\n' > Makefile
      [ $lang = cpp ] && printf 'cmake_minimum_required(VERSION 3.10)\nproject(app CXX)\nadd_executable(app main.cpp)\n' > CMakeLists.txt
      printf '#include <stdio.h>\n#include <stdlib.h>\n#include <string.h>\n#include <unistd.h>\n#include <arpa/inet.h>\n#include <sys/socket.h>\nint main(){ if(%s) exit(3); int s=socket(AF_INET,SOCK_STREAM,0),y=1; setsockopt(s,SOL_SOCKET,SO_REUSEADDR,&y,sizeof y); struct sockaddr_in a; memset(&a,0,sizeof a); a.sin_family=AF_INET; a.sin_port=htons(atoi(getenv("PORT"))); a.sin_addr.s_addr=htonl(INADDR_LOOPBACK); if(bind(s,(struct sockaddr*)&a,sizeof a)||listen(s,64)) exit(1); for(;;){ int c=accept(s,0,0); char b[1024]; if(read(c,b,sizeof b)>0){ const char*r="HTTP/1.1 200 OK\\r\\nConnection: close\\r\\nContent-Length: %s\\r\\n\\r\\n%s"; if(write(c,r,strlen(r))<0){} } close(c);} }\n' "$([ "$die" = true ] && echo 1 || echo 0)" "${#v}" "$v" > main.$ext ;;
    *) echo "unknown language $lang"; exit 2 ;;
  esac
}
ship() { # version, broken?
  source_for "$1" "$2"
  { "$slipway" pack -version "$1" && "$slipway" publish -version "$1" -store "dir:$work/store" -channel stable; } >> "$work/build" 2>&1 \
    || { tail -20 "$work/build"; fail "could not ship $1"; }
}
until_serves() { for _ in $(seq 150); do [ "$(curl -s -m 2 "localhost:$port" || true)" = "$1" ] && return; sleep 0.1; done; fail "never served $1"; }

"$slipway" keygen -out "$work/key" > "$work/pub"
export SLIPWAY_SIGNING_KEY_FILE="$work/key"
pub=$(grep -o 'slipway-pub-[^ ]*' "$work/pub")
source_for 1.0.0 false
"$slipway" init -app app > /dev/null
# Only the wait after "ready" is shortened; Java also swaps Maven for plain javac.
sed -i 's/"hold": "5s"/"hold": "500ms"/' slipway.json
[ $lang = java ] && sed -i 's|mvn -B package|mkdir -p target/c \&\& javac -d target/c Main.java \&\& jar cfe target/app.jar Main -C target/c .|' slipway.json
ship 1.0.0 false
port=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])')
cat > "$work/agent.json" <<J
{"dir":"$work/server","store":"dir:$work/store","keys":["$pub"],"service":{"app":"app"},"listen":{"PORT":"127.0.0.1:$port"},"poll":"200ms"}
J
"$slipway" run -config "$work/agent.json" < /dev/null > "$work/log" 2>&1 & agent=$!
until_serves 1.0.0
ship 1.1.0 false
until_serves 1.1.0
ship 1.2.0-rc.1 true
for _ in $(seq 100); do "$slipway" status -config "$work/agent.json" | grep -q 'blocked *1.2.0-rc.1' && break; sleep 0.1; done
"$slipway" status -config "$work/agent.json" | grep -q 'blocked *1.2.0-rc.1' || fail "broken release was not blocked"
[ "$(curl -s "localhost:$port")" = 1.1.0 ] || fail "broken release took the app down"
echo "ok   $lang: installed, updated live, broken release undone"
