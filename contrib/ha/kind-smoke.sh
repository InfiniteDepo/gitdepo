#!/usr/bin/env bash
# Smoke test of several gitdepo instances (helm/gitdepo with ha.enabled) on a local kind cluster.
#
# Creates a kind cluster (a control plane and two workers), PostgreSQL and Redis on the control plane, and a
# ReadWriteMany volume (a host directory mounted into both workers), installs the chart with two replicas, then:
#   - checks that a RUN_AT_START task ran once across both instances and a scheduled task once per tick;
#   - creates a user, pushes a repository over HTTP and opens a pull request through the API;
#   - checks that a container registry token issued by one instance is accepted by each;
#   - deletes one instance and drains the node of another while a client clones and calls the API through the
#     Service, and fails on any request that still fails after RETRIES retries.
#
# Needs docker, kind, kubectl, helm and jq. Usage: contrib/ha/kind-smoke.sh
#   IMAGE=repo:tag   use this image (already built) instead of building Dockerfile.rootless from the checkout
#   KEEP=1           keep the cluster afterwards (delete it with: kind delete cluster --name "$CLUSTER")
#   CLUSTER=name     kind cluster name (default gitdepo-ha)
#   STORAGE_LAYOUT=by-id  store new repositories by ID in shares on the shared volume ([repository] STORAGE_LAYOUT,
#                    default legacy) and check that the pushed repository is there
set -euo pipefail

CLUSTER=${CLUSTER:-gitdepo-ha}
STORAGE_LAYOUT=${STORAGE_LAYOUT:-legacy}
NS=gitdepo
RETRIES=${RETRIES:-2}
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
ADMIN=smoke
PASS=smoke-$RANDOM-$RANDOM-pass
SHARED=$(mktemp -d "${TMPDIR:-/tmp}/gitdepo-ha-shared.XXXXXX")
chmod 0777 "$SHARED"

log() { printf '\n== %s\n' "$*"; }
fail() {
	printf '\nFAIL: %s\n' "$*" >&2
	exit 1
}
cluster_up=""
loop=""
# on any failure (a fail, or a command that set -e stops at): the pods and the instances' logs
dump() {
	kubectl -n "$NS" get pods -o wide >&2 || true
	for pod in $(kubectl -n "$NS" get pods -l app.kubernetes.io/name=gitdepo -o name 2>/dev/null); do
		printf '\n--- %s (previous container, if it restarted)\n' "$pod" >&2
		kubectl -n "$NS" logs "$pod" --previous --tail=40 >&2 2>/dev/null || true
		printf -- '--- %s\n' "$pod" >&2
		kubectl -n "$NS" logs "$pod" --tail=40 >&2 || true
	done
}
cleanup() {
	status=$?
	if [ -n "$loop" ]; then
		kill "$loop" 2>/dev/null || true
	fi
	if [ "$status" != 0 ] && [ -n "$cluster_up" ]; then
		echo "exit status $status" >&2
		dump
	fi
	if [ "${KEEP:-}" = 1 ]; then
		echo "Cluster $CLUSTER kept; shared volume at $SHARED"
		return
	fi
	# the instances write the shared directory as uid 1000: remove its content from inside a node
	docker exec "$CLUSTER-worker" sh -c 'rm -rf /shared/* /shared/.[!.]*' 2>/dev/null || true
	kind delete cluster --name "$CLUSTER" >/dev/null 2>&1 || true
	rm -rf "$SHARED" 2>/dev/null || true
}
trap cleanup EXIT

for tool in docker kind kubectl helm jq; do
	command -v "$tool" >/dev/null || fail "$tool is not installed"
done

if [ -z "${IMAGE:-}" ]; then
	IMAGE=gitdepo-smoke:dev
	context=$ROOT
	if [ ! -d "$ROOT/.git" ]; then
		# a git worktree: its .git is a file, so the build can't read the
		# commit the version comes from. Build the committed HEAD from a clone.
		context=$(mktemp -d "${TMPDIR:-/tmp}/gitdepo-smoke-src.XXXXXX")
		git clone --quiet --no-checkout "$ROOT" "$context"
		git -C "$context" checkout --quiet "$(git -C "$ROOT" rev-parse HEAD)"
	fi
	log "Building $IMAGE from $context"
	docker build -f "$context/Dockerfile.rootless" -t "$IMAGE" "$context"
	[ "$context" = "$ROOT" ] || rm -rf "$context"
fi

log "Creating kind cluster $CLUSTER"
kind delete cluster --name "$CLUSTER" >/dev/null 2>&1 || true
cluster_up=1
kind create cluster --name "$CLUSTER" --wait 120s --config - <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
  - role: worker
    extraMounts: [{hostPath: "$SHARED", containerPath: /shared}]
  - role: worker
    extraMounts: [{hostPath: "$SHARED", containerPath: /shared}]
EOF
kind load docker-image "$IMAGE" --name "$CLUSTER"

log "PostgreSQL, Redis, the shared volume and a client on the control plane"
kubectl create namespace "$NS"
kubectl -n "$NS" create secret generic gitdepo-db --from-literal=password="db-$RANDOM-$RANDOM"
kubectl -n "$NS" create secret generic gitdepo-ha \
	--from-literal=SECRET_KEY="$(openssl rand -hex 32)" \
	--from-literal=JWT_SECRET="$(openssl rand -base64 32 | tr '+/' '-_' | tr -d '=')" \
	--from-literal=LFS_JWT_SECRET="$(openssl rand -base64 32 | tr '+/' '-_' | tr -d '=')"
kubectl -n "$NS" create secret generic gitdepo-redis --from-literal=url=redis://redis:6379
kubectl -n "$NS" apply -f - <<EOF
apiVersion: v1
kind: PersistentVolume
metadata: {name: gitdepo-shared}
spec:
  capacity: {storage: 5Gi}
  accessModes: [ReadWriteMany]
  persistentVolumeReclaimPolicy: Retain
  storageClassName: shared
  hostPath: {path: /shared, type: Directory}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: gitdepo-shared}
spec:
  accessModes: [ReadWriteMany]
  storageClassName: shared
  volumeName: gitdepo-shared
  resources: {requests: {storage: 5Gi}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: postgres}
spec:
  selector: {matchLabels: {app: postgres}}
  template:
    metadata: {labels: {app: postgres}}
    spec:
      nodeSelector: {node-role.kubernetes.io/control-plane: ""}
      tolerations: [{key: node-role.kubernetes.io/control-plane, effect: NoSchedule}]
      containers:
        - name: postgres
          image: postgres:16-alpine
          env:
            - {name: POSTGRES_USER, value: gitdepo}
            - {name: POSTGRES_DB, value: gitdepo}
            - name: POSTGRES_PASSWORD
              valueFrom: {secretKeyRef: {name: gitdepo-db, key: password}}
          ports: [{containerPort: 5432}]
          readinessProbe: {exec: {command: [pg_isready, -U, gitdepo]}, periodSeconds: 2}
---
apiVersion: v1
kind: Service
metadata: {name: postgres}
spec:
  selector: {app: postgres}
  ports: [{port: 5432}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: redis}
spec:
  selector: {matchLabels: {app: redis}}
  template:
    metadata: {labels: {app: redis}}
    spec:
      nodeSelector: {node-role.kubernetes.io/control-plane: ""}
      tolerations: [{key: node-role.kubernetes.io/control-plane, effect: NoSchedule}]
      containers:
        - name: redis
          image: redis:7.4-alpine
          args: ["--save", "", "--appendonly", "no"]
          ports: [{containerPort: 6379}]
          readinessProbe: {tcpSocket: {port: 6379}, periodSeconds: 2}
---
apiVersion: v1
kind: Service
metadata: {name: redis}
spec:
  selector: {app: redis}
  ports: [{port: 6379}]
---
apiVersion: v1
kind: Pod
metadata: {name: client}
spec:
  nodeSelector: {node-role.kubernetes.io/control-plane: ""}
  tolerations: [{key: node-role.kubernetes.io/control-plane, effect: NoSchedule}]
  securityContext: {runAsUser: 1000, runAsGroup: 1000}
  containers:
    - name: client
      image: $IMAGE
      imagePullPolicy: Never
      command: [sleep, infinity]
      workingDir: /tmp
      env: [{name: HOME, value: /tmp}]
EOF
kubectl -n "$NS" rollout status deploy/postgres --timeout=180s
kubectl -n "$NS" rollout status deploy/redis --timeout=180s
kubectl -n "$NS" wait --for=condition=Ready pod/client --timeout=120s

log "Installing the chart: two instances"
values=$(mktemp "${TMPDIR:-/tmp}/gitdepo-ha-values.XXXXXX")
cat >"$values" <<EOF
rootUrl: http://gitdepo-http:3000/
database: {host: "postgres:5432", sslMode: disable, existingSecret: gitdepo-db}
image: {repository: "${IMAGE%:*}", tag: "${IMAGE##*:}", pullPolicy: Never}
replicaCount: 2
ha:
  enabled: true
  existingSecret: gitdepo-ha
  redis: {existingSecret: gitdepo-redis}
persistence: {existingClaim: gitdepo-shared}
config:
  cron.archive_cleanup: {ENABLED: "true", RUN_AT_START: "true", SCHEDULE: "@every 1h"}
  cron.delete_old_system_notices: {ENABLED: "true", RUN_AT_START: "false", SCHEDULE: "@every 20s"}
  repository: {STORAGE_LAYOUT: "$STORAGE_LAYOUT"}
EOF
helm install gitdepo "$ROOT/helm/gitdepo" -n "$NS" -f "$values" --wait --timeout 15m || fail "helm install"
rm -f "$values"
kubectl -n "$NS" get pods -o wide

# the running gitdepo instances, without those shutting down
pods() {
	kubectl -n "$NS" get pods -l app.kubernetes.io/name=gitdepo --field-selector=status.phase=Running -o json |
		jq -r '.items[] | select(.metadata.deletionTimestamp == null) | .metadata.name'
}
mapfile -t instances < <(pods)
[ "${#instances[@]}" = 2 ] || fail "expected 2 instances, got ${#instances[@]}"
# both started at once against a fresh database and shared volume: neither may have crashed doing so
restarts=$(kubectl -n "$NS" get pods -l app.kubernetes.io/name=gitdepo -o json | jq '[.items[].status.containerStatuses[].restartCount] | add')
[ "$restarts" = 0 ] || fail "the instances restarted $restarts times while starting together"

log "Creating the administrator"
kubectl -n "$NS" exec "${instances[0]}" -- gitea admin user create --admin --username "$ADMIN" --password "$PASS" \
	--email smoke@example.com --must-change-password=false >/dev/null

# exec_times of a cron task summed over the instances (each instance counts its own runs)
exec_times() {
	local total=0 n
	for pod in "${instances[@]}"; do
		n=$(kubectl -n "$NS" exec "$pod" -- curl -fsS -u "$ADMIN:$PASS" http://localhost:3000/api/v1/admin/cron |
			jq --arg t "$1" '[.[] | select(.name == $t) | .exec_times] | add // 0')
		total=$((total + n))
	done
	echo "$total"
}

log "Cron: RUN_AT_START once across the instances, a scheduled task once per tick"
at_start=$(exec_times archive_cleanup)
echo "archive_cleanup (RUN_AT_START) runs across both instances: $at_start"
[ "$at_start" = 1 ] || fail "archive_cleanup ran $at_start times at start, expected once across the instances"
before=$(exec_times delete_old_system_notices)
sleep 100
after=$(exec_times delete_old_system_notices)
ticks=$((after - before))
# every 20 s, and a run holds its tick for 18 s: at most 6 runs in 100 s across both instances (12 without the
# lock), at least 4
echo "delete_old_system_notices (@every 20s) runs in 100 s across both instances: $ticks"
[ "$ticks" -ge 4 ] && [ "$ticks" -le 6 ] || fail "delete_old_system_notices ran $ticks times in 100 s, expected 4 to 6"

client() { kubectl -n "$NS" exec -i client -- env ADMIN="$ADMIN" PASS="$PASS" RETRIES="$RETRIES" bash -s; }

log "Pushing a repository over HTTP and opening a pull request"
client <<'EOF' || fail "push or pull request"
set -euo pipefail
B=http://gitdepo-http:3000
curl -fsS -u "$ADMIN:$PASS" -H 'Content-Type: application/json' -d '{"name":"demo"}' "$B/api/v1/user/repos" >/dev/null
rm -rf demo && mkdir demo && cd demo
git init -q -b main && git config user.email smoke@example.com && git config user.name smoke
echo one >README.md && git add README.md && git commit -qm one
git push -q "http://$ADMIN:$PASS@gitdepo-http:3000/$ADMIN/demo.git" main
git checkout -qb feature && echo two >>README.md && git commit -qam two
git push -q "http://$ADMIN:$PASS@gitdepo-http:3000/$ADMIN/demo.git" feature
# the image has no jq: check the JSON fields with grep. Until the push queue has processed the first push the
# repository counts as empty, which has no pull requests (404), so retry for a while.
for _ in $(seq 30); do
	pr=$(curl -sS -u "$ADMIN:$PASS" -H 'Content-Type: application/json' \
		-d '{"base":"main","head":"feature","title":"Smoke"}' "$B/api/v1/repos/$ADMIN/demo/pulls")
	grep -q '"number":1,' <<<"$pr" && break
	sleep 2
done
grep -q '"number":1,' <<<"$pr" || { echo "opening the pull request: $pr" >&2; exit 1; }
# the conflict check runs from the Redis queue on any instance
for _ in $(seq 60); do
	if curl -fsS "$B/api/v1/repos/$ADMIN/demo/pulls/1" | grep -q '"mergeable":true'; then
		echo "pull request 1 is mergeable"
		exit 0
	fi
	sleep 2
done
echo "pull request 1 never became mergeable" >&2
exit 1
EOF

log "The repository is stored in the $STORAGE_LAYOUT layout on the shared volume"
# the first two ids of the repository's JSON are its own and its owner's
ids=$(client <<'EOF' || fail "reading the repository"
curl -fsS -u "$ADMIN:$PASS" "http://gitdepo-http:3000/api/v1/repos/$ADMIN/demo" | grep -o '"id":[0-9]*' | head -2 | cut -d: -f2 | tr '\n' ' '
EOF
)
read -r repo_id owner_id <<<"$ids"
[ -n "${owner_id:-}" ] || fail "no repository and owner ID in the API answer"
# look from inside a node: with rootless Docker the host user can't read what the instances wrote
on_volume() { docker exec "$CLUSTER-worker" find /shared -type d "$@" -print -quit 2>/dev/null || true; }
by_id=$(on_volume -path "*/.shares/u-$owner_id/$repo_id.git")
legacy=$(on_volume -path "*/$ADMIN/demo.git")
if [ "$STORAGE_LAYOUT" = by-id ]; then
	[ -n "$by_id" ] || fail "repository $repo_id is not in its by-id folder u-$owner_id/$repo_id.git"
	[ -z "$legacy" ] || fail "a by-id repository also has a legacy copy at $legacy"
	echo "found $by_id, no legacy copy"
else
	[ -n "$legacy" ] || fail "the repository is not at its legacy path $ADMIN/demo.git"
	[ -z "$by_id" ] || fail "a legacy repository also has a by-id copy at $by_id"
	echo "found $legacy, no by-id copy"
fi

log "A container registry token from one instance works on each"
# the token is signed with [oauth2] JWT_SECRET: an instance with a secret of its own refuses another's tokens
token=$(client <<'EOF'
curl -fsS -u "$ADMIN:$PASS" "http://gitdepo-http:3000/v2/token?service=container_registry&scope=*" | sed -n 's/.*"token":"\([^"]*\)".*/\1/p'
EOF
)
[ -n "$token" ] || fail "no registry token"
for pod in "${instances[@]}"; do
	ip=$(kubectl -n "$NS" get pod "$pod" -o jsonpath='{.status.podIP}')
	code=$(kubectl -n "$NS" exec client -- curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $token" "http://$ip:3000/v2/")
	echo "$pod: GET /v2/ with the token: $code"
	[ "$code" = 200 ] || fail "$pod refused a registry token: $code"
done

log "Clones and API calls through the Service while instances go away"
# the client loops until /tmp/stop exists; every operation gets RETRIES retries a second apart
client <<'EOF' &
B=http://gitdepo-http:3000
rm -f /tmp/stop /tmp/result
ops=0 failed=0
try() {
	local i
	for i in $(seq 0 "$RETRIES"); do
		"$@" >/dev/null 2>&1 && return 0
		sleep 1
	done
	echo "failed after $RETRIES retries: $*" >&2
	return 1
}
while [ ! -e /tmp/stop ]; do
	rm -rf /tmp/clone
	try git clone -q "$B/$ADMIN/demo.git" /tmp/clone || failed=$((failed + 1))
	try curl -fsS --max-time 10 "$B/api/v1/repos/$ADMIN/demo/pulls/1" || failed=$((failed + 1))
	ops=$((ops + 2))
done
echo "$ops $failed" >/tmp/result
EOF
loop=$!
sleep 10

victim=${instances[0]}
echo "deleting instance $victim"
kubectl -n "$NS" delete pod "$victim" --wait=true
kubectl -n "$NS" rollout status deploy/gitdepo --timeout=10m
sleep 10

mapfile -t instances < <(pods)
node=$(kubectl -n "$NS" get pod "${instances[0]}" -o jsonpath='{.spec.nodeName}')
echo "draining node $node"
kubectl drain "$node" --ignore-daemonsets --delete-emptydir-data --timeout=10m
kubectl -n "$NS" rollout status deploy/gitdepo --timeout=10m
sleep 10
kubectl uncordon "$node"

kubectl -n "$NS" exec client -- touch /tmp/stop
wait "$loop" || true
read -r ops failed < <(kubectl -n "$NS" exec client -- cat /tmp/result)
echo "operations: $ops, failed after $RETRIES retries: $failed"
[ "$ops" -ge 20 ] || fail "only $ops operations ran"
[ "$failed" = 0 ] || fail "$failed operations failed after $RETRIES retries"

log "PASS: kind smoke test of two instances"
