#!/usr/bin/env bash
# Exercises fixed-image Kubernetes deploys, updates, failed readiness and init-container fetch.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
slipway=${SLIPWAY:-$root/slipway}
work=$(mktemp -d "${TMPDIR:-/tmp}/slipway-e2e-kubernetes.XXXXXX")
cluster=slipway-e2e-$$
store_pid=
fail() {
  echo "FAIL kubernetes: $*" >&2
  kubectl get all -A -o wide >&2 2>/dev/null || true
  kubectl get events -A --sort-by=.lastTimestamp >&2 2>/dev/null || true
  kubectl logs -n slipway check >&2 2>/dev/null || true
  kubectl logs -n slipway -l app=web --all-containers=true --tail=100 >&2 2>/dev/null || true
  exit 1
}
cleanup() {
  [ -z "$store_pid" ] || kill "$store_pid" >/dev/null 2>&1 || true
  kind delete cluster --name "$cluster" >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT
for tool in docker kind kubectl go node python3; do command -v "$tool" >/dev/null || { echo "FAIL kubernetes: missing $tool" >&2; exit 1; }; done
if [ ! -x "$slipway" ]; then
  CGO_ENABLED=0 go build -C "$root" -o "$work/slipway" ./cmd/slipway || { echo "FAIL kubernetes: could not build slipway" >&2; exit 1; }
  slipway=$work/slipway
fi
mkdir -p "$work/app" "$work/context"
cd "$work/app"
printf 'module app\ngo 1.22\n' > go.mod
"$slipway" keygen -out "$work/key" >"$work/pub" 2>&1 || { echo "FAIL kubernetes: keygen failed" >&2; exit 1; }
export SLIPWAY_SIGNING_KEY_FILE="$work/key"
pub=$(grep -o 'slipway-pub-[^ ]*' "$work/pub")
[ -n "$pub" ] || { echo "FAIL kubernetes: keygen did not print public key" >&2; exit 1; }
cat > slipway.json <<'EOF'
{"app":"web","store":"dir:store","build":[],"files":[{"from":"version.txt","to":"version.txt"},{"from":"server.js","to":"server.js"}],"run":{"command":["node","server.js"],"ready":{"http":"http://127.0.0.1:${PORT}/ready","timeout":"2s","hold":"0s"}}}
EOF
ship() {
  local version=$1 ready=${2:-true}
  printf '%s\n' "$version" > version.txt
  cat > server.js <<EOF
const http=require('http'), fs=require('fs'); const version=fs.readFileSync(__dirname+'/version.txt','utf8').trim();
http.createServer((req,res)=>{if(req.url==='/ready' && '$ready'!=='true'){res.statusCode=503;return res.end('not ready')};res.end(version)}).listen(8080,'0.0.0.0');
EOF
  "$slipway" pack -version "$version" >"$work/pack.log" 2>&1 && "$slipway" publish -version "$version" -store "dir:$work/store" >>"$work/pack.log" 2>&1 || { cat "$work/pack.log" >&2; fail "could not publish $version"; }
}
build_image() {
  local version=$1
  cp "$root/deploy/Dockerfile.fixed" "$work/context/Dockerfile.fixed"
  # The Dockerfile's comment explicitly asks users to substitute slipway.json's command.
  sed -i -e 's@FROM node:22-slim@FROM node:22.12.0-slim@g' \
    -e 's@CMD \["node", "dist/server.js"\]@CMD ["node", "server.js"]@' \
    "$work/context/Dockerfile.fixed"
  cp "$slipway" "$work/context/slipway"
  cat > "$work/context/web.json" <<EOF
{"dir":"/tmp/slipway","store":"http://127.0.0.1:8765/","keys":["$pub"],"service":{"app":"web"}}
EOF
  docker build --network host --build-arg VERSION="$version" -f "$work/context/Dockerfile.fixed" -t "slipway-e2e:$version" "$work/context" >"$work/docker.log" 2>&1 || { cat "$work/docker.log" >&2; fail "image build failed for $version"; }
  kind load docker-image "slipway-e2e:$version" --name "$cluster" >/dev/null || fail "could not load $version image into kind"
}
kind create cluster --name "$cluster" --image kindest/node:v1.31.4 --wait 60s >"$work/kind.log" 2>&1 || { cat "$work/kind.log" >&2; fail "kind cluster creation failed"; }
ship 1.0.0
python3 -m http.server 8765 --bind 127.0.0.1 --directory "$work/store" >"$work/http.log" 2>&1 & store_pid=$!
for _ in $(seq 1 50); do curl -fsS http://127.0.0.1:8765/web/channels/stable.json >/dev/null 2>&1 && break; sleep .1; done
build_image 1.0.0
echo 'ok   kubernetes: published 1.0.0 and built verified fixed image with build-time store access'
kubectl create namespace slipway >/dev/null
cat > "$work/deploy.yaml" <<'EOF'
apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: slipway}
spec:
  replicas: 3
  strategy: {type: RollingUpdate, rollingUpdate: {maxUnavailable: 0, maxSurge: 1}}
  selector: {matchLabels: {app: web}}
  template:
    metadata: {labels: {app: web}}
    spec:
      containers:
      - name: web
        image: slipway-e2e:1.0.0
        imagePullPolicy: IfNotPresent
        ports: [{containerPort: 8080}]
        readinessProbe: {httpGet: {path: /ready, port: 8080}, periodSeconds: 1, timeoutSeconds: 1, failureThreshold: 1}
        resources: {requests: {cpu: 25m, memory: 32Mi}, limits: {cpu: 250m, memory: 128Mi}}
---
apiVersion: v1
kind: Service
metadata: {name: web, namespace: slipway}
spec: {selector: {app: web}, ports: [{port: 8080, targetPort: 8080}]}
EOF
kubectl apply -f "$work/deploy.yaml" >/dev/null
kubectl rollout status -n slipway deployment/web --timeout=60s || fail "1.0.0 deployment did not become ready"
for _ in $(seq 1 40); do [ "$(kubectl get endpoints -n slipway web -o jsonpath='{.subsets[0].addresses[*].ip}' 2>/dev/null | wc -w)" -ge 3 ] && break; sleep .25; done
[ "$(kubectl get endpoints -n slipway web -o jsonpath='{.subsets[0].addresses[*].ip}' | wc -w)" -ge 3 ] || fail "Service did not expose three ready replicas"
echo 'ok   kubernetes: three ready 1.0.0 replicas behind a Service'

# Keep a client in-cluster at roughly 50 requests/s; any non-200 response is recorded.
kubectl run -n slipway load --image=busybox:1.37.0 --restart=Never --command -- sh -c 'n=0; while [ "$n" -lt 2500 ]; do wget -q -T 2 -O /dev/null http://web:8080/ || echo FAIL >> /tmp/failures; n=$((n+1)); sleep 0.02; done; touch /tmp/done; sleep 3600' >/dev/null
kubectl wait -n slipway --for=condition=Ready pod/load --timeout=30s >/dev/null || fail "load client did not start"
ship 1.1.0
build_image 1.1.0
kubectl set image -n slipway deployment/web web=slipway-e2e:1.1.0 >/dev/null
kubectl rollout status -n slipway deployment/web --timeout=60s || fail "1.1.0 rollout failed"
kubectl exec -n slipway load -- sh -c 'while [ ! -e /tmp/done ]; do sleep .1; done; test ! -e /tmp/failures' || fail "requests failed during 1.1.0 rollout"
kubectl delete pod -n slipway load --wait=true >/dev/null
kubectl run -n slipway check --image=busybox:1.37.0 --restart=Never --command -- sh -c 'got=$(wget -q -T 2 -O - http://web:8080/); echo "got $got"; test "$got" = 1.1.0' >/dev/null
kubectl wait -n slipway --for=jsonpath='{.status.phase}'=Succeeded pod/check --timeout=20s >/dev/null || fail "Service did not serve 1.1.0"
kubectl delete pod -n slipway check --wait=true >/dev/null
echo 'ok   kubernetes: 1.1.0 rolled out with no failed in-cluster requests'

ship 1.2.0 false
build_image 1.2.0
kubectl set image -n slipway deployment/web web=slipway-e2e:1.2.0 >/dev/null
if kubectl rollout status -n slipway deployment/web --timeout=20s >"$work/bad-rollout.log" 2>&1; then fail "never-ready release unexpectedly completed rollout"; fi
kubectl run -n slipway check --image=busybox:1.37.0 --restart=Never --command -- sh -c 'got=$(wget -q -T 2 -O - http://web:8080/); echo "got $got"; test "$got" = 1.1.0' >/dev/null
kubectl wait -n slipway --for=jsonpath='{.status.phase}'=Succeeded pod/check --timeout=20s >/dev/null || fail "1.1.0 stopped answering after failed rollout"
kubectl delete pod -n slipway check --wait=true >/dev/null
kubectl rollout undo -n slipway deployment/web >/dev/null || fail "kubectl rollout undo failed"
kubectl rollout status -n slipway deployment/web --timeout=60s || fail "rollout undo did not complete"
echo 'ok   kubernetes: never-ready 1.2.0 stopped rollout; 1.1.0 served and rollout undo completed'

# An init container fetches from a store mounted in the pod and writes to the shared emptyDir.
cat > "$work/store-image.Dockerfile" <<'EOF'
FROM busybox:1.37.0
COPY store /store
CMD ["sh", "-c", "sleep 3600"]
EOF
docker build -f "$work/store-image.Dockerfile" -t slipway-e2e-store:1 "$work" >"$work/store-image.log" 2>&1 || { cat "$work/store-image.log" >&2; fail "could not build mounted-store image"; }
# The final image holds only the app. The "fetch" stage is the one with slipway in it.
docker build --network host --build-arg VERSION=1.1.0 --target fetch -f "$work/context/Dockerfile.fixed" -t slipway-e2e-tool:1 "$work/context" >"$work/docker.log" 2>&1 || { cat "$work/docker.log" >&2; fail "could not build the image with slipway"; }
kind load docker-image slipway-e2e-tool:1 --name "$cluster" >/dev/null || fail "could not load the image with slipway"
kind load docker-image slipway-e2e-store:1 --name "$cluster" >/dev/null || fail "could not load mounted-store image"
cat > "$work/init-config.json" <<EOF
{"dir":"/tmp/slipway","store":"dir:/store","keys":["$pub"],"service":{"app":"web","pin":"1.1.0"}}
EOF
kubectl create configmap -n slipway init-config --from-file=agent.json="$work/init-config.json" >/dev/null
cat > "$work/init-pod.yaml" <<'EOF'
apiVersion: v1
kind: Pod
metadata: {name: fetch-check, namespace: slipway}
spec:
  restartPolicy: Never
  volumes:
  - {name: store, emptyDir: {}}
  - {name: fetched, emptyDir: {}}
  - {name: config, configMap: {name: init-config}}
  initContainers:
  - name: mount-store
    image: slipway-e2e-store:1
    command: ["sh", "-c", "cp -R /store/. /shared/"]
    volumeMounts: [{name: store, mountPath: /shared}]
  - name: slipway-fetch
    image: slipway-e2e-tool:1
    command: ["/usr/local/bin/slipway", "fetch", "-config", "/config/agent.json", "-to", "/app"]
    volumeMounts: [{name: store, mountPath: /store, readOnly: true}, {name: fetched, mountPath: /app}, {name: config, mountPath: /config, readOnly: true}]
  containers:
  - name: verify
    image: node:22.12.0-slim
    command: ["node", "-e", "const fs=require('fs'); if(fs.readFileSync('/app/version.txt','utf8').trim()!=='1.1.0') process.exit(1)"]
    volumeMounts: [{name: fetched, mountPath: /app}]
EOF
kubectl apply -f "$work/init-pod.yaml" >/dev/null
kubectl wait -n slipway --for=jsonpath='{.status.phase}'=Succeeded pod/fetch-check --timeout=60s || fail "init-container slipway fetch did not fill emptyDir"
echo 'ok   kubernetes: slipway fetch init container verified mounted-store release in emptyDir'
