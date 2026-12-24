#!/usr/bin/env bash
# Smoke test of several gitdepo instances (helm/gitdepo with ha.enabled) on a local kind cluster.
#
# Creates a kind cluster (a control plane and two workers), PostgreSQL and Redis on the control plane, and a
# ReadWriteMany volume (a host directory mounted into both workers, or with NFS=1 a real NFSv4.1 mount), installs the
# chart with two replicas, then:
#   - checks that a RUN_AT_START task ran once across both instances and a scheduled task once per tick;
#   - creates a user, pushes a repository over HTTP and opens a pull request through the API;
#   - checks that a container registry token issued by one instance is accepted by each;
#   - pushes to one repository in parallel through both instances, then checks every pushed ref and `git fsck`;
#   - deletes one instance and drains the node of another while a client clones and calls the API through the
#     Service, fails on any request that still fails after RETRIES retries, and runs `git fsck` again.
#
# Needs docker, kind, kubectl, helm, jq and openssl (NFS=1: curl and sha256sum too). Usage: contrib/ha/kind-smoke.sh
#   IMAGE=repo:tag   use this image (already built) instead of building Dockerfile.rootless from the checkout
#   KEEP=1           keep the cluster afterwards (delete it with: kind delete cluster --name "$CLUSTER")
#   CLUSTER=name     kind cluster name (default gitdepo-ha)
#   STORAGE_LAYOUT=by-id  store new repositories by ID in shares on the shared volume ([repository] STORAGE_LAYOUT,
#                    default legacy) and check that the pushed repository is there
#   NFS=1            put the shared volume on NFSv4.1: an nfs-ganesha server on the control plane, csi-driver-nfs
#                    (chart and images pinned by digest) and a StorageClass with the mount options git needs
#                    (docs/storage-layout.md, "Git on NFS"), and check the instances' mount. Kernel NFS mounts need
#                    a rootful Docker: the nodes of a rootless Docker can't mount NFS.
set -euo pipefail

CLUSTER=${CLUSTER:-gitdepo-ha}
STORAGE_LAYOUT=${STORAGE_LAYOUT:-legacy}
NFS=${NFS:-0}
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
	if [ "$NFS" = 1 ]; then
		printf '\n--- NFS server\n' >&2
		kubectl -n nfs logs nfs-server --tail=60 >&2 || true
		kubectl -n "$NS" get pvc,pv -o wide >&2 || true
		kubectl -n kube-system logs -l app=csi-nfs-node -c nfs --tail=20 >&2 || true
	fi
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

tools=(docker kind kubectl helm jq openssl)
[ "$NFS" != 1 ] || tools+=(curl sha256sum)
for tool in "${tools[@]}"; do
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
mounts="extraMounts: [{hostPath: \"$SHARED\", containerPath: /shared}]"
[ "$NFS" != 1 ] || mounts=""
kind create cluster --name "$CLUSTER" --wait 120s --config - <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
  - role: worker
    $mounts
  - role: worker
    $mounts
EOF
kind load docker-image "$IMAGE" --name "$CLUSTER"

if [ "$NFS" = 1 ]; then
	log "NFSv4.1: nfs-ganesha on the control plane, csi-driver-nfs and its StorageClass"
	# nfs-ganesha from the sig-storage NFS provisioner image, run as a plain server (NFS 4.1 and 4.2, no rpcbind).
	# The export is a memory emptyDir: a tmpfs, the only mount of its device in the pod (overlayfs has no file handles
	# to export, and a directory of the node's /var shares its device with /etc/hosts and the configMap, which the
	# VFS backend can take for another file system). Filesystem_Id gives every file and directory of the export one
	# fsid: the client takes a directory whose fsid differs from its parent's for a mount point to cross. The
	# sig-storage provisioner sets it too.
	# Owners are numeric: git refuses a repository that the instances' uid 1000 doesn't own, and an NFSv4 id
	# mapping without a shared domain would show them as nobody.
	kubectl create namespace nfs
	kubectl -n nfs apply -f - <<'NFS'
apiVersion: v1
kind: ConfigMap
metadata: {name: ganesha}
data:
  ganesha.conf: |
    NFS_Core_Param { Protocols = 4; NFS_Port = 2049; Enable_NLM = false; Enable_RQUOTA = false; }
    NFSv4 { Minor_Versions = 1, 2; Graceless = true; RecoveryBackend = fs; Only_Numeric_Owners = true; }
    EXPORT {
      Export_Id = 1; Path = /export; Pseudo = /; Filesystem_Id = 1.1; Access_Type = RW; Squash = No_Root_Squash;
      SecType = sys; Protocols = 4; Transports = TCP; FSAL { Name = VFS; }
    }
    LOG { Default_Log_Level = EVENT; }
---
apiVersion: v1
kind: Pod
metadata: {name: nfs-server, labels: {app: nfs-server}}
spec:
  nodeSelector: {node-role.kubernetes.io/control-plane: ""}
  tolerations: [{key: node-role.kubernetes.io/control-plane, effect: NoSchedule}]
  containers:
    - name: ganesha
      image: registry.k8s.io/sig-storage/nfs-provisioner:v4.0.8@sha256:c825f3d5e28bde099bd7a3daace28772d412c9157ad47fa752a9ad0baafc118d
      command:
        - sh
        - -c
        - mkdir -p /var/lib/nfs/ganesha /usr/local/var/run/ganesha &&
          exec ganesha.nfsd -F -L /dev/stdout -p /usr/local/var/run/ganesha/ganesha.pid -f /etc/ganesha/ganesha.conf
      securityContext: {privileged: true}
      ports: [{containerPort: 2049}]
      readinessProbe: {tcpSocket: {port: 2049}, periodSeconds: 2}
      volumeMounts:
        - {name: export, mountPath: /export}
        - {name: config, mountPath: /etc/ganesha}
  volumes:
    - {name: export, emptyDir: {medium: Memory, sizeLimit: 1Gi}}
    - {name: config, configMap: {name: ganesha}}
---
apiVersion: v1
kind: Service
metadata: {name: nfs-server}
spec:
  selector: {app: nfs-server}
  ports: [{port: 2049}]
NFS
	kubectl -n nfs wait --for=condition=Ready pod/nfs-server --timeout=180s
	# the nodes mount from their own network namespace: give the class the Service IP, not its DNS name
	nfs_ip=$(kubectl -n nfs get svc nfs-server -o jsonpath='{.spec.clusterIP}')

	csi_version=4.13.6
	csi_chart=$(mktemp -d "${TMPDIR:-/tmp}/gitdepo-csi-nfs.XXXXXX")
	curl -fsSL -o "$csi_chart/chart.tgz" \
		"https://raw.githubusercontent.com/kubernetes-csi/csi-driver-nfs/master/charts/v$csi_version/csi-driver-nfs-$csi_version.tgz"
	echo "4b471fb134bfea4fcaa3dc3342a67acd646431b746c673c978327353db5d22da  $csi_chart/chart.tgz" |
		sha256sum -c --quiet || fail "csi-driver-nfs chart: checksum mismatch"
	helm install csi-driver-nfs "$csi_chart/chart.tgz" -n kube-system --wait --timeout 10m \
		--set controller.enableSnapshotter=false \
		--set image.nfs.tag="v$csi_version@sha256:40663419bac36836b8e4ef6929199e35920e28f6a74a46892e1c125ea5f0ce0b" \
		--set image.csiProvisioner.tag="v6.3.0@sha256:a4b0b1a37605b7b04a293e136edf7006ec1786a8eb3f4e5a945f81d667dcc371" \
		--set image.csiResizer.tag="v2.2.1@sha256:ea1d25e23479000c7e8eeb92d827df66258df4e482ca054c5e7ce3fc0f5c41a5" \
		--set image.livenessProbe.tag="v2.19.0@sha256:06da0d5b8908072f2e4522692aee8dc119fba7247a9658497e1153992cd777e9" \
		--set image.nodeDriverRegistrar.tag="v2.17.0@sha256:f9de845b170155199f2a2a3f9531cf13d78e31235e9db6b6582a8b0db0a50dad" ||
		fail "installing csi-driver-nfs"
	rm -rf "$csi_chart"
	# the mount options of helm/gitdepo/examples/storage-azurefile-nfs.yaml that gitdepo checks at start
	kubectl apply -f - <<NFS
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata: {name: nfs}
provisioner: nfs.csi.k8s.io
parameters: {server: "$nfs_ip", share: /, mountPermissions: "0777"}
reclaimPolicy: Delete
volumeBindingMode: Immediate
mountOptions: [nfsvers=4.1, hard, lookupcache=positive]
NFS
fi

log "PostgreSQL, Redis, the shared volume and a client on the control plane"
kubectl create namespace "$NS"
kubectl -n "$NS" create secret generic gitdepo-db --from-literal=password="db-$RANDOM-$RANDOM"
kubectl -n "$NS" create secret generic gitdepo-ha \
	--from-literal=SECRET_KEY="$(openssl rand -hex 32)" \
	--from-literal=JWT_SECRET="$(openssl rand -base64 32 | tr '+/' '-_' | tr -d '=')" \
	--from-literal=LFS_JWT_SECRET="$(openssl rand -base64 32 | tr '+/' '-_' | tr -d '=')"
kubectl -n "$NS" create secret generic gitdepo-redis --from-literal=url=redis://redis:6379
if [ "$NFS" = 1 ]; then
	kubectl -n "$NS" apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: gitdepo-shared}
spec:
  accessModes: [ReadWriteMany]
  storageClassName: nfs
  resources: {requests: {storage: 5Gi}}
EOF
	kubectl -n "$NS" wait --for=jsonpath='{.status.phase}'=Bound pvc/gitdepo-shared --timeout=180s
else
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
EOF
fi
kubectl -n "$NS" apply -f - <<EOF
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

if [ "$NFS" = 1 ]; then
	log "The instances' repositories are on NFSv4.1 with the options git needs (their mount check passed at start)"
	for pod in "${instances[@]}"; do
		mount=$(kubectl -n "$NS" exec "$pod" -- cat /proc/self/mountinfo | grep ' /var/lib/gitea ' || true)
		echo "$pod: $mount"
		grep -q ' - nfs4 ' <<<"$mount" || fail "$pod: /var/lib/gitea is not an NFSv4 mount"
		for opt in vers=4.1 hard lookupcache=pos; do
			grep -Eq "[ ,]$opt(,|\$)" <<<"$mount" || fail "$pod: the NFS mount has no $opt"
		done
	done
fi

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
# look from inside an instance: with rootless Docker the host user can't read what the instances wrote, and on NFS
# the files are in the server pod
on_volume() { kubectl -n "$NS" exec "${instances[0]}" -- find /var/lib/gitea -type d "$@" 2>/dev/null | head -n 1 || true; }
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
repo_path=${by_id:-$legacy}
# git fsck of the repository on the shared volume, from an instance
fsck() {
	kubectl -n "$NS" exec "$(pods | head -n 1)" -- git -C "$repo_path" fsck --full --strict --no-progress ||
		fail "git fsck of $repo_path $1"
	echo "git fsck of $repo_path $1: ok"
}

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

log "Parallel pushes to one repository through both instances"
# PUSHERS clients, each sending ROUNDS pushes to an instance's pod IP in turn: to a branch of its own, and to the
# branch "race" all of them push to (a lost race is a rejection, never an error, and is retried). Every
# acknowledged push must be there afterwards.
ips=$(for pod in "${instances[@]}"; do kubectl -n "$NS" get pod "$pod" -o jsonpath='{.status.podIP} '; done)
kubectl -n "$NS" exec -i client -- env ADMIN="$ADMIN" PASS="$PASS" IPS="$ips" PUSHERS=8 ROUNDS=3 bash -s <<'EOF' ||
set -euo pipefail
read -ra ips <<<"$IPS"
rm -rf /tmp/par && mkdir /tmp/par && cd /tmp/par
git clone -q "http://$ADMIN:$PASS@gitdepo-http:3000/$ADMIN/demo.git" base
git -C base push -q origin main:refs/heads/race
pusher() {
	local w=$1 ip=${ips[$(($1 % ${#ips[@]}))]} r try
	cp -r base "w$w" && cd "w$w"
	git config user.email smoke@example.com && git config user.name smoke
	git remote set-url origin "http://$ADMIN:$PASS@$ip:3000/$ADMIN/demo.git"
	git checkout -qb "load-$w" main
	for r in $(seq "$ROUNDS"); do
		head -c 262144 /dev/urandom >"blob-$w-$r" && git add "blob-$w-$r" && git commit -qm "load $w $r"
		git push -q origin "load-$w" 2>"../err-$w" || { echo "pusher $w, push $r to load-$w:" >&2; cat "../err-$w" >&2; return 1; }
		for try in $(seq 30); do
			git fetch -q origin race && git checkout -q -B race FETCH_HEAD
			echo "$w $r" >"race-$w-$r" && git add "race-$w-$r" && git commit -qm "race $w $r"
			git push -q origin race 2>"../err-$w" && break
			grep -q 'rejected' "../err-$w" || { echo "pusher $w, push $r to race:" >&2; cat "../err-$w" >&2; return 1; }
			[ "$try" != 30 ] || { echo "pusher $w: push $r to race still rejected after 30 tries" >&2; return 1; }
			sleep "0.$((RANDOM % 5))"
		done
	done
	git rev-parse "load-$w" >"../want-$w"
}
pids=()
for w in $(seq "$PUSHERS"); do
	pusher "$w" &
	pids+=($!)
done
failed=0
for pid in "${pids[@]}"; do wait "$pid" || failed=$((failed + 1)); done
[ "$failed" = 0 ] || { echo "$failed of $PUSHERS pushers failed" >&2; exit 1; }
cd base
remote=$(git ls-remote origin)
for w in $(seq "$PUSHERS"); do
	grep -q "^$(cat "../want-$w")	refs/heads/load-$w\$" <<<"$remote" || { echo "load-$w is not at its last pushed commit" >&2; exit 1; }
done
git fetch -q origin race
landed=$(git ls-tree --name-only FETCH_HEAD | grep -c '^race-' || true)
[ "$landed" = $((PUSHERS * ROUNDS)) ] || { echo "race holds $landed of $((PUSHERS * ROUNDS)) acknowledged pushes" >&2; exit 1; }
echo "$PUSHERS pushers x $ROUNDS rounds through ${#ips[@]} instances: every branch at its last push, race holds all $landed pushes"
EOF
	fail "parallel pushes"
fsck "after the parallel pushes"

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
fsck "after deleting an instance and draining a node"

log "PASS: kind smoke test of two instances (volume: $([ "$NFS" = 1 ] && echo NFSv4.1 || echo host directory), layout: $STORAGE_LAYOUT)"
