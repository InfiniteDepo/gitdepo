#!/usr/bin/env bash
# Warm-standby failover test (docs/disaster-recovery.md) on a local kind cluster, with fakes only.
#
# Two namespaces are the two regions. Region A runs PostgreSQL (the primary) and gitdepo (helm/gitdepo), region B a
# streaming replica (pg_basebackup -R) and the chart installed with standby.enabled (no instance). The volumes are host
# directories of the node; "replicating the share" is a copy of A's directory to B's, taken once, which stands in for
# an Azure Files snapshot or a storage replica: repositories, LFS and attachments are on that volume. The test:
#   - creates a repository (push), an issue with an attachment in region A, then copies the volume (without the
#     queues and indexes, as the runbook says for one instance without ha.enabled);
#   - after the copy pushes a branch and opens a second issue: the database replica gets them, the copy doesn't;
#   - deletes region A (the region is lost and fenced: nothing of it can come back), promotes the replica and starts
#     region B in read-only maintenance mode: writes are refused, both issues and the attachment are there, the branch
#     pushed after the copy is missing and contrib/dr/missing-refs.sh names exactly it;
#   - opens writes, pushes the lost branch again from the client's clone, opens a third issue and checks git fsck, the
#     branches, missing-refs (none) and the audit log chain against the head the replica had (`audit verify --anchor`).
#
# Needs docker, kind, kubectl and helm; exits 2 (skipped, never a pass) only when one is missing or docker doesn't run.
# Any other failure exits 1, also one of a command that itself exits 2. It refuses to run when a kind cluster of that
# name exists already, and deletes only the cluster it created. The cluster gets a kubeconfig file of its own, which
# every kubectl and helm call uses: the caller's kubeconfig is never read or changed, so switching its context while the
# test runs can't send a delete to another cluster. Not run by CI. Usage: tests/dr/kind-failover.sh
#   IMAGE=repo:tag   use this image (already built) instead of building Dockerfile.rootless from the checkout
#   KEEP=1           keep the cluster and its kubeconfig afterwards (it prints the file and how to delete both)
#   CLUSTER=name     kind cluster name (default gitdepo-dr)
set -euo pipefail

CLUSTER=${CLUSTER:-gitdepo-dr}
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
NODE=$CLUSTER-control-plane
ADMIN=dradmin
PASS=dr-$RANDOM-$RANDOM-pass
DB_PASS=db-$RANDOM-$RANDOM
REPL_PASS=repl-$RANDOM-$RANDOM

log() { printf '\n== %s\n' "$*"; }
fail() {
	printf '\nFAIL: %s\n' "$*" >&2
	exit 1
}
skipped=""
skip() {
	printf 'SKIPPED (not a pass): %s\n' "$*" >&2
	skipped=1
	exit 2
}

for tool in docker kind kubectl helm; do
	command -v "$tool" >/dev/null || skip "$tool is not installed"
done
docker info >/dev/null 2>&1 || skip "docker is installed but not running (docker info failed)"

cluster_up=""
kubeconfig=""
cleanup() {
	status=$?
	# 2 means skipped only when skip() said so: a failing command (grep, missing-refs, kubectl) can exit 2 too
	if [ "$status" = 2 ] && [ -z "$skipped" ]; then
		status=1
	fi
	if [ "$status" != 0 ] && [ -z "$skipped" ] && [ -n "$cluster_up" ]; then
		echo "exit status $status" >&2
		for ns in region-a region-b; do
			kubectl -n "$ns" get pods -o wide >&2 2>/dev/null || true
			kubectl -n "$ns" logs deploy/gitdepo --tail=40 >&2 2>/dev/null || true
			kubectl -n "$ns" logs deploy/postgres --tail=20 >&2 2>/dev/null || true
		done
	fi
	if [ -n "$cluster_up" ] && [ "${KEEP:-}" = 1 ]; then
		echo "Cluster $CLUSTER kept: export KUBECONFIG=$kubeconfig"
		echo "Delete it with: kind delete cluster --name $CLUSTER --kubeconfig $kubeconfig; rm $kubeconfig"
	else
		# only a cluster this run created; one whose create failed was removed by kind itself
		[ -z "$cluster_up" ] || kind delete cluster --name "$CLUSTER" --kubeconfig "$kubeconfig" >/dev/null 2>&1 || true
		[ -z "$kubeconfig" ] || rm -f "$kubeconfig"
	fi
	exit "$status"
}
trap cleanup EXIT

if [ -z "${IMAGE:-}" ]; then
	IMAGE=gitdepo-dr:dev
	context=$ROOT
	if [ ! -d "$ROOT/.git" ]; then
		# a git worktree: build the committed HEAD from a clone (see contrib/ha/kind-smoke.sh)
		context=$(mktemp -d "${TMPDIR:-/tmp}/gitdepo-dr-src.XXXXXX")
		git clone --quiet --no-checkout "$ROOT" "$context"
		git -C "$context" checkout --quiet "$(git -C "$ROOT" rev-parse HEAD)"
	fi
	log "Building $IMAGE from $context"
	docker build -f "$context/Dockerfile.rootless" -t "$IMAGE" "$context"
	[ "$context" = "$ROOT" ] || rm -rf "$context"
fi

log "Creating kind cluster $CLUSTER"
# never delete a cluster this run didn't create: refuse one that exists
clusters=$(kind get clusters 2>/dev/null) || fail "kind get clusters failed"
if grep -qxF "$CLUSTER" <<<"$clusters"; then
	fail "a kind cluster named $CLUSTER exists already; delete it yourself or set CLUSTER to another name"
fi
kubeconfig=$(mktemp "${TMPDIR:-/tmp}/gitdepo-dr-kubeconfig.XXXXXX")
export KUBECONFIG=$kubeconfig
kind create cluster --name "$CLUSTER" --kubeconfig "$kubeconfig" --wait 120s || fail "kind create cluster failed"
cluster_up=1
kind load docker-image "$IMAGE" --name "$CLUSTER"
# each region's volume: a directory of the node the instance (uid 1000) can write
docker exec "$NODE" sh -c 'mkdir -p /regions/a /regions/b && chmod 0777 /regions/a /regions/b'

# the Secrets, volume and values both regions share: the same database password (the replica is a copy), the same
# SECRET_KEY (it decrypts what the database stores) and the same public URL (DNS moves at failover)
region() {
	local ns=$1 dir=$2
	kubectl create namespace "$ns"
	kubectl -n "$ns" create secret generic gitdepo-db --from-literal=password="$DB_PASS" --from-literal=replication="$REPL_PASS"
	kubectl -n "$ns" create secret generic gitdepo-secrets --from-literal=SECRET_KEY="$SECRET_KEY"
	kubectl -n "$ns" apply -f - <<EOF
apiVersion: v1
kind: PersistentVolume
metadata: {name: gitdepo-$ns}
spec:
  capacity: {storage: 5Gi}
  accessModes: [ReadWriteOnce]
  persistentVolumeReclaimPolicy: Retain
  storageClassName: region
  claimRef: {namespace: $ns, name: gitdepo-data}
  hostPath: {path: /regions/$dir, type: Directory}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: gitdepo-data}
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: region
  volumeName: gitdepo-$ns
  resources: {requests: {storage: 5Gi}}
EOF
}
SECRET_KEY=$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')
values=$(mktemp "${TMPDIR:-/tmp}/gitdepo-dr-values.XXXXXX")
cat >"$values" <<EOF
rootUrl: http://git.dr.test/
database: {host: "postgres:5432", sslMode: disable, existingSecret: gitdepo-db}
image: {repository: "${IMAGE%:*}", tag: "${IMAGE##*:}", pullPolicy: Never}
extraEnvFrom: [{secretRef: {name: gitdepo-secrets}}]
persistence: {existingClaim: gitdepo-data}
EOF

log "Region A: PostgreSQL primary and gitdepo"
region region-a a
kubectl -n region-a apply -f - <<'EOF'
apiVersion: v1
kind: ConfigMap
metadata: {name: postgres-init}
data:
  replication.sh: |
    set -e
    psql -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c "CREATE ROLE replicator WITH REPLICATION LOGIN PASSWORD '$REPL_PASSWORD'"
    echo "host replication replicator all scram-sha-256" >>"$PGDATA/pg_hba.conf"
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: postgres}
spec:
  selector: {matchLabels: {app: postgres}}
  template:
    metadata: {labels: {app: postgres}}
    spec:
      containers:
        - name: postgres
          image: postgres:16-alpine
          env:
            - {name: POSTGRES_USER, value: gitdepo}
            - {name: POSTGRES_DB, value: gitdepo}
            - name: POSTGRES_PASSWORD
              valueFrom: {secretKeyRef: {name: gitdepo-db, key: password}}
            - name: REPL_PASSWORD
              valueFrom: {secretKeyRef: {name: gitdepo-db, key: replication}}
          ports: [{containerPort: 5432}]
          readinessProbe: {exec: {command: [pg_isready, -U, gitdepo]}, periodSeconds: 2}
          volumeMounts: [{name: init, mountPath: /docker-entrypoint-initdb.d}]
      volumes: [{name: init, configMap: {name: postgres-init}}]
---
apiVersion: v1
kind: Service
metadata: {name: postgres}
spec:
  selector: {app: postgres}
  ports: [{port: 5432}]
EOF
kubectl -n region-a rollout status deploy/postgres --timeout=180s
helm install gitdepo "$ROOT/helm/gitdepo" -n region-a -f "$values" --wait --timeout 10m || fail "helm install in region A"

log "Region B: a streaming replica of A's database and the chart as a warm standby"
region region-b b
kubectl -n region-b apply -f - <<'EOF'
apiVersion: apps/v1
kind: Deployment
metadata: {name: postgres}
spec:
  selector: {matchLabels: {app: postgres}}
  strategy: {type: Recreate}
  template:
    metadata: {labels: {app: postgres}}
    spec:
      securityContext: {runAsUser: 70, runAsGroup: 70, fsGroup: 70}
      initContainers:
        - name: basebackup
          image: postgres:16-alpine
          # a copy of the primary, with primary_conninfo and a replication slot (-R -C -S); once only
          command:
            - sh
            - -c
            - '[ -s "$PGDATA/PG_VERSION" ] || pg_basebackup -h postgres.region-a -U replicator -D "$PGDATA" -R -X stream -C -S region_b'
          env:
            - {name: PGDATA, value: /var/lib/postgresql/data/pgdata}
            - name: PGPASSWORD
              valueFrom: {secretKeyRef: {name: gitdepo-db, key: replication}}
          volumeMounts: [{name: data, mountPath: /var/lib/postgresql/data}]
      containers:
        - name: postgres
          image: postgres:16-alpine
          env: [{name: PGDATA, value: /var/lib/postgresql/data/pgdata}]
          ports: [{containerPort: 5432}]
          readinessProbe: {exec: {command: [pg_isready, -U, gitdepo]}, periodSeconds: 2}
          volumeMounts: [{name: data, mountPath: /var/lib/postgresql/data}]
      volumes: [{name: data, emptyDir: {}}]
---
apiVersion: v1
kind: Service
metadata: {name: postgres}
spec:
  selector: {app: postgres}
  ports: [{port: 5432}]
EOF
kubectl -n region-b rollout status deploy/postgres --timeout=180s
sql() { kubectl -n "$1" exec -i deploy/postgres -- psql -U gitdepo -d gitdepo -At "${@:2}"; }
[ "$(sql region-b -c 'select pg_is_in_recovery()')" = t ] || fail "region B's database is not a replica"
helm install gitdepo "$ROOT/helm/gitdepo" -n region-b -f "$values" --set standby.enabled=true --wait --timeout 5m ||
	fail "helm install of the standby"
[ "$(kubectl -n region-b get deploy gitdepo -o jsonpath='{.spec.replicas}')" = 0 ] || fail "the standby runs instances"

log "A client outside both regions"
kubectl create namespace dr-client
kubectl -n dr-client apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata: {name: client}
spec:
  securityContext: {runAsUser: 1000, runAsGroup: 1000}
  containers:
    - name: client
      image: $IMAGE
      imagePullPolicy: Never
      command: [sleep, infinity]
      workingDir: /tmp
      env: [{name: HOME, value: /tmp}]
EOF
kubectl -n dr-client wait --for=condition=Ready pod/client --timeout=120s
# runs a script in the client against region $1 (the image has git and curl, no jq)
client() { kubectl -n dr-client exec -i client -- env ADMIN="$ADMIN" PASS="$PASS" B="http://gitdepo-http.$1:3000" bash -s; }

log "Region A: a repository, an issue with an attachment"
kubectl -n region-a exec deploy/gitdepo -- gitea admin user create --admin --username "$ADMIN" --password "$PASS" \
	--email dr@example.com --must-change-password=false >/dev/null
client region-a <<'EOF' || fail "creating data in region A"
set -euo pipefail
api() { curl -fsS -u "$ADMIN:$PASS" "$@"; }
api -H 'Content-Type: application/json' -d '{"name":"demo"}' "$B/api/v1/user/repos" >/dev/null
rm -rf demo && mkdir demo && cd demo
git init -q -b main && git config user.email dr@example.com && git config user.name dr
echo one >README.md && git add README.md && git commit -qm one
git push -q "http://$ADMIN:$PASS@${B#http://}/$ADMIN/demo.git" main
api -H 'Content-Type: application/json' -d '{"title":"before the copy"}' "$B/api/v1/repos/$ADMIN/demo/issues" >/dev/null
echo "attached before the copy" >/tmp/note.txt
api -F attachment=@/tmp/note.txt "$B/api/v1/repos/$ADMIN/demo/issues/1/assets" >/dev/null
EOF

# waits until region B's replica answers $1 with $2
replicated() {
	for _ in $(seq 60); do
		[ "$(sql region-b -c "$1")" = "$2" ] && return 0
		sleep 1
	done
	fail "the replica never answered $2 to: $1"
}
replicated "select count(*) from issue" 1

log "Replicating the share: one copy of region A's volume to region B"
docker exec "$NODE" sh -c 'cp -a /regions/a/. /regions/b/'
# one instance without ha.enabled: its LevelDB queues and bleve indexes were copied mid-write; the runbook deletes them
docker exec "$NODE" sh -c 'rm -rf /regions/b/queues /regions/b/indexers'

log "Region A after the copy: a branch push and a second issue (the database replica gets them, the copy doesn't)"
client region-a <<'EOF' || fail "writing to region A after the copy"
set -euo pipefail
cd demo
git checkout -qb late && echo two >>README.md && git commit -qam two
git push -q "http://$ADMIN:$PASS@${B#http://}/$ADMIN/demo.git" late
curl -fsS -u "$ADMIN:$PASS" -H 'Content-Type: application/json' -d '{"title":"after the copy"}' \
	"$B/api/v1/repos/$ADMIN/demo/issues" >/dev/null
EOF
replicated "select count(*) from issue" 2
# the branch row is written by the push queue after the push
replicated "select count(*) from branch where name = 'late' and not is_deleted" 1
late=$(kubectl -n dr-client exec client -- git -C demo rev-parse late)
# the sealed audit chain head that reached the replica: once promoted, its chain must hold exactly this row
replicated "select count(*) from audit_chain_head where seq > 0" 1

log "Losing region A (deleted: it is fenced, nothing of it comes back) and promoting the replica"
kubectl delete namespace region-a --grace-period=0 --wait=true --timeout=180s
[ "$(sql region-b -c 'select pg_promote(true, 60)')" = t ] || fail "promoting the replica"
[ "$(sql region-b -c 'select pg_is_in_recovery()')" = f ] || fail "the promoted database is still in recovery"
head=$(sql region-b -c "select seq || ':' || hash from audit_chain_head")
[ -n "$head" ] || fail "no audit chain head in the promoted database"

log "Region B: first start in read-only maintenance mode"
helm upgrade gitdepo "$ROOT/helm/gitdepo" -n region-b -f "$values" --set config.maintenance.MODE=read-only --wait \
	--timeout 10m || fail "starting region B"
client region-b <<'EOF' || fail "checking region B in read-only mode"
set -euo pipefail
api() { curl -fsS -u "$ADMIN:$PASS" "$@"; }
for i in 1 2; do api "$B/api/v1/repos/$ADMIN/demo/issues/$i" | grep -q "\"number\":$i," || { echo "issue $i is missing" >&2; exit 1; }; done
asset=$(api "$B/api/v1/repos/$ADMIN/demo/issues/1/assets" | grep -o '"browser_download_url":"[^"]*"' | cut -d'"' -f4)
[ "$(api "$B/attachments/${asset##*/}")" = "attached before the copy" ] || { echo "the attachment is not readable" >&2; exit 1; }
code=$(curl -s -o /dev/null -w '%{http_code}' -u "$ADMIN:$PASS" -H 'Content-Type: application/json' \
	-d '{"title":"refused"}' "$B/api/v1/repos/$ADMIN/demo/issues")
[ "$code" = 503 ] || { echo "a write in read-only mode answered $code, expected 503" >&2; exit 1; }
rm -rf check && git clone -q "$B/$ADMIN/demo.git" check && git -C check fsck --no-progress
git -C check ls-remote --heads origin | grep -q refs/heads/late && { echo "the branch pushed after the copy is on disk" >&2; exit 1; }
echo "issues 1 and 2, the attachment and main are there; writes are refused"
EOF

# contrib/dr/missing-refs.sh in region B's instance, fed by the promoted database. The query runs in this shell (not in
# the $(missing) subshell, where fail would only end the subshell with 1, the "found" status), so a failed psql stops
# the test; the script also refuses an answer without its trailer row (exit 2). missing prints the report and returns
# the script's exit status.
refs=
missing_query() {
	refs=$(sql region-b -v ON_ERROR_STOP=1 -F "$(printf '\t')" -c "$(sh "$ROOT/contrib/dr/missing-refs.sh" --query)") ||
		fail "the missing-refs query failed"
}
missing() {
	printf '%s\n' "$refs" | kubectl -n region-b exec -i deploy/gitdepo -- sh -c "$(cat "$ROOT/contrib/dr/missing-refs.sh")" \
		missing-refs /var/lib/gitea/git/repositories
}
log "Refs the database knows that the copied git data lacks"
missing_query
report=$(missing) && status=0 || status=$?
echo "$report"
[ "$status" = 1 ] || fail "missing-refs exited $status, expected 1"
[ "$report" = "1 $ADMIN/demo refs/heads/late $late missing" ] || fail "missing-refs should name exactly the late branch"

log "Opening writes, then pushing the lost branch again from the client's clone"
helm upgrade gitdepo "$ROOT/helm/gitdepo" -n region-b -f "$values" --wait --timeout 10m || fail "opening writes"
client region-b <<'EOF' || fail "pushing the lost branch"
set -euo pipefail
git -C demo push -q "http://$ADMIN:$PASS@${B#http://}/$ADMIN/demo.git" late
EOF
missing_query
report=$(missing) && status=0 || status=$?
[ "$status" = 0 ] || fail "missing-refs exited $status after the push, expected 0: $report"
client region-b <<'EOF' || fail "checking region B after the failover"
set -euo pipefail
api() { curl -fsS -u "$ADMIN:$PASS" "$@"; }
api -H 'Content-Type: application/json' -d '{"title":"after the failover"}' "$B/api/v1/repos/$ADMIN/demo/issues" |
	grep -q '"number":3,' || { echo "issue 3 was not created" >&2; exit 1; }
rm -rf check && git clone -q "$B/$ADMIN/demo.git" check && git -C check fsck --no-progress
[ "$(git -C check ls-remote --heads origin | wc -l)" = 2 ] || { echo "expected the branches main and late" >&2; exit 1; }
echo "issue 3 created, main and late cloned"
EOF
# the chain verifies, and holds the head the replica had at promotion (--anchor)
kubectl -n region-b exec deploy/gitdepo -- gitea admin audit verify --anchor "$head" ||
	fail "the audit log chain is broken in region B, or doesn't hold the replicated head $head"
rm -f "$values"

log "PASS: region B serves everything region A had, the one ref the copy missed was found and pushed again"
