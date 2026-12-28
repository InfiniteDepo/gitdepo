#!/usr/bin/env bash
# Lint and render the chart with and without ha.enabled, compare with the golden files and check the refusals.
# Usage: helm/gitdepo/tests/run.sh [--update] (--update rewrites the golden files; review the diff).
set -euo pipefail
chart=$(cd "$(dirname "$0")/.." && pwd)
tests=$chart/tests
update=${1:-}
failed=0

render() { helm template gitdepo "$chart" -n gitdepo -f "$tests/values-base.yaml" "$@"; }

golden() { # name, helm args...
	local name=$1 out
	shift
	out=$(render "$@")
	if [ "$update" = --update ]; then
		printf '%s\n' "$out" >"$tests/golden/$name.yaml"
	elif ! diff -u "$tests/golden/$name.yaml" <(printf '%s\n' "$out"); then
		echo "FAIL: $name differs from tests/golden/$name.yaml"
		failed=1
	fi
}

refused() { # expected message, helm args...
	local want=$1 out
	shift
	if out=$(render "$@" 2>&1); then
		echo "FAIL: rendered although it should fail with: $want"
		failed=1
	elif ! grep -qF -- "$want" <<<"$out"; then
		echo "FAIL: expected \"$want\", got: $out"
		failed=1
	fi
}

helm lint --strict "$chart" -f "$tests/values-base.yaml"
helm lint --strict "$chart" -f "$tests/values-base.yaml" -f "$tests/values-ha.yaml"
helm lint --strict "$chart" -f "$tests/values-base.yaml" -f "$chart/examples/values-aks.yaml"
helm lint --strict "$chart" -n gitdepo -f "$tests/values-base.yaml" -f "$tests/values-ha.yaml" -f "$tests/values-git-pods.yaml"
helm lint --strict "$chart" -f "$tests/values-base.yaml" -f "$tests/values-ha.yaml" -f "$tests/values-search.yaml"
helm lint --strict "$chart" -n gitdepo -f "$tests/values-base.yaml" -f "$tests/values-ha.yaml" -f "$tests/values-git-pods.yaml" -f "$tests/values-search.yaml"
helm lint --strict "$chart" -f "$tests/values-base.yaml" -f "$tests/values-ha.yaml" -f "$tests/values-pgbouncer.yaml"
helm lint --strict "$chart" -n gitdepo -f "$tests/values-base.yaml" -f "$chart/examples/values-aks-production.yaml"

golden ha-off                               # one instance: unchanged by the HA values
golden ha-shared -f "$tests/values-ha.yaml" # several instances, in-chart Redis, data on the shared volume
golden aks -f "$chart/examples/values-aks.yaml"
golden git-pods -f "$tests/values-ha.yaml" -f "$tests/values-git-pods.yaml" # the controller's Role and the policy
golden git-pods-pv -f "$tests/values-ha.yaml" -f "$tests/values-git-pods.yaml" --set gitPods.persistentVolumes=true --set gitPods.storageClassName=
golden search-pods -f "$tests/values-ha.yaml" -f "$tests/values-search.yaml"
golden standby -f "$tests/values-ha.yaml" -f "$tests/values-search.yaml" -f "$tests/values-standby.yaml" # replicas 0, strategy kept
golden pgbouncer -f "$tests/values-ha.yaml" -f "$tests/values-pgbouncer.yaml"                # PgBouncer, TLS from the instances
golden aks-production -f "$chart/examples/values-aks-production.yaml" # the 2,000-user AKS example (docs/runbooks)
golden search-sets -f "$tests/values-ha.yaml" -f "$tests/values-search.yaml" --set ha.indexer.searchPods.sets=2

# search pods never mount the repository volume: they read it through the instances
for sets in 1 2; do
	pods=$(render -f "$tests/values-ha.yaml" -f "$tests/values-search.yaml" --set ha.indexer.searchPods.sets=$sets |
		awk 'BEGIN { RS = "\n---" } /\nkind: StatefulSet/')
	if [ -z "$pods" ] || grep -qE 'claimName|mountPath: /var/lib/gitea[,}]' <<<"$pods"; then
		echo "FAIL: a search pod mounts the repository volume (sets=$sets)"
		failed=1
	fi
done

# the content API the search pods read through has its own Service, which no Ingress routes to
out=$(render -f "$tests/values-ha.yaml" -f "$tests/values-search.yaml" --set ingress.enabled=true --set 'ingress.hosts[0].host=git.example.com')
ingress=$(awk 'BEGIN { RS = "\n---" } /\nkind: Ingress/' <<<"$out")
if ! grep -q "name: gitdepo-http" <<<"$ingress" || ! grep -q "name: gitdepo-content" <<<"$out" || grep -q -- "-content" <<<"$ingress"; then
	echo "FAIL: the content Service is missing or an Ingress routes to it"
	failed=1
fi

ha=(-f "$tests/values-ha.yaml")
refused "ha.enabled needs replicaCount >= 2" "${ha[@]}" --set replicaCount=1
refused "replicaCount > 1 needs ha.enabled" --set replicaCount=2
refused "ha.existingSecret (SECRET_KEY, JWT_SECRET, LFS_JWT_SECRET) is required" "${ha[@]}" --set ha.existingSecret=
refused "ha.enabled needs ha.redis.existingSecret or ha.redis.internal" "${ha[@]}" --set ha.redis.internal=false
refused "ha.enabled needs persistence.accessModes [ReadWriteMany]" "${ha[@]}" --set 'persistence.accessModes={ReadWriteOnce}'
refused "ha.storage.type must be shared or azureblob" "${ha[@]}" --set ha.storage.type=local
refused "ha.indexer.searchPods needs ha.enabled" --set ha.indexer.searchPods.enabled=true
refused "ha.indexer.searchPods and ha.indexer.elasticsearchSecret can't both be set" "${ha[@]}" --set ha.indexer.searchPods.enabled=true --set ha.indexer.elasticsearchSecret=es
refused "ha.indexer.searchPods.replicas must be at least 1" "${ha[@]}" --set ha.indexer.searchPods.enabled=true --set ha.indexer.searchPods.replicas=0
refused "ha.indexer.searchPods.sets must be 1 or 2" "${ha[@]}" --set ha.indexer.searchPods.enabled=true --set ha.indexer.searchPods.sets=3
refused "ha.storage.azureBlob.endpoint is required" "${ha[@]}" --set ha.storage.type=azureblob

# the search pods' NetworkPolicy can be turned off (it is in the search-pods golden file when on)
if render "${ha[@]}" -f "$tests/values-search.yaml" --set ha.indexer.searchPods.networkPolicy.enabled=false | grep -q "kind: NetworkPolicy"; then
	echo "FAIL: ha.indexer.searchPods.networkPolicy.enabled=false still renders a NetworkPolicy"
	failed=1
fi
pods=(-f "$tests/values-ha.yaml" -f "$tests/values-git-pods.yaml")
refused "gitPods.existingSecret (TOKEN_KEY) is required" "${pods[@]}" --set gitPods.existingSecret=
refused "gitPods.storageClassName is required" "${pods[@]}" --set gitPods.storageClassName=
refused "gitPods.storageClassName must start with gitdepo- (the release namespace)" "${pods[@]}" --set gitPods.storageClassName=azurefile-csi-nfs
refused "gitPods.enabled needs persistence.accessModes [ReadWriteMany]" -f "$tests/values-git-pods.yaml"
refused "gitPods.storageClassName must be empty with gitPods.persistentVolumes" "${pods[@]}" --set gitPods.persistentVolumes=true
refused "gitPods.shareKinds must name at least one" "${pods[@]}" --set 'gitPods.shareKinds=null'
refused 'gitPods.shareKinds: unknown kind "projects"' "${pods[@]}" --set 'gitPods.shareKinds={projects}'
# every kind: the policy names each kind's shares, the instances get SHARE_KINDS
out=$(render "${pods[@]}" --set 'gitPods.shareKinds={project,org_direct,personal}')
for want in "-git-(p-[1-9][0-9]*(-o[1-9][0-9]*)?|o-[1-9][0-9]*-direct|u-[1-9][0-9]*)\$')" \
	"variables.share.matches(request.operation == 'DELETE' ? '^(p-[1-9][0-9]*(-o[1-9][0-9]*)?|o-[1-9][0-9]*-direct|u-[1-9][0-9]*)\$' : '^(p-[1-9][0-9]*(-o[1-9][0-9]*)?|o-[1-9][0-9]*-direct|u-[1-9][0-9]*)\$')" \
	'value: "project,org_direct,personal"'; do
	if ! grep -qF -- "$want" <<<"$out"; then
		echo "FAIL: gitPods.shareKinds with every kind renders no $want"
		failed=1
	fi
done
if out=$(helm template gitdepo-with-a-long-name "$chart" -n gitdepo -f "$tests/values-base.yaml" "${pods[@]}" 2>&1) ||
	! grep -qF "needs a release name of at most 16 characters" <<<"$out"; then
	echo "FAIL: a long release name with gitPods.enabled should be refused"
	failed=1
fi

# project shares only: a DELETE still takes the names of every kind, so a kind taken off the list can be cleaned up
out=$(render "${pods[@]}")
want="variables.share.matches(request.operation == 'DELETE' ? '^(p-[1-9][0-9]*(-o[1-9][0-9]*)?|o-[1-9][0-9]*-direct|u-[1-9][0-9]*)\$' : '^(p-[1-9][0-9]*(-o[1-9][0-9]*)?)\$')"
if ! grep -qF -- "$want" <<<"$out"; then
	echo "FAIL: the policy should allow deletes of every kind's objects: no $want"
	failed=1
fi

pgb=(-f "$tests/values-pgbouncer.yaml")
refused "pgbouncer.poolMode must be transaction or session" "${pgb[@]}" --set pgbouncer.poolMode=statement
refused "pgbouncer.poolMode transaction can't be used with config.database.SCHEMA" "${pgb[@]}" --set config.database.SCHEMA=gitdepo
refused "pgbouncer.enabled needs a single database.host" "${pgb[@]}" --set 'database.host=a:5432\,b:5432'
refused "pgbouncer.enabled needs database.host as host:port, not a socket" "${pgb[@]}" --set database.host=/run/postgresql
refused "pgbouncer.replicas must be at least 1" "${pgb[@]}" --set pgbouncer.replicas=0
refused "pgbouncer.enabled needs database.type postgres" "${pgb[@]}" --set database.type=mysql
refused "pgbouncer.enabled needs pgbouncer.tlsSecret (TLS from the instances), or pgbouncer.allowPlaintextClients: true" "${pgb[@]}" --set pgbouncer.tlsSecret=
refused "pgbouncer.poolMode transaction can't be used with config.database.SCHEMA" "${pgb[@]}" --set config.DATABASE.schema=gitdepo
refused "pgbouncer.enabled sets the instances' database HOST itself: remove config.database.host" "${pgb[@]}" --set config.database.host=db:5432
refused "pgbouncer.enabled sets the instances' database SSL_MODE itself" "${pgb[@]}" --set config.database.SSL_MODE=disable
refused "pgbouncer.enabled needs an IPv6 database.host in brackets" "${pgb[@]}" --set database.host=fd00::1
refused "pgbouncer.enabled needs an IPv6 database.host in brackets" "${pgb[@]}" --set database.host=fd00::1:5432
# a bracketed IPv6 server becomes PgBouncer's host without brackets; the instances verify PgBouncer's certificate
out=$(render "${pgb[@]}" --set 'database.host=[fd00::1]:5433' --set database.name='gitdepo?connect_timeout=5')
if ! grep -qF "host=fd00::1 port=5433 dbname=gitdepo" <<<"$out" ||
	! grep -qF 'GITEA__DATABASE__SSL_MODE, value: "verify-full"' <<<"$out" ||
	! grep -qF 'value: "gitdepo?connect_timeout=5&sslrootcert=/etc/gitdepo-pgbouncer-ca/ca.crt"' <<<"$out"; then
	echo "FAIL: pgbouncer with an IPv6 server and database.name parameters"
	failed=1
fi
# one instance (HA off) with PgBouncer, and PgBouncer's NetworkPolicy off
out=$(render -f "$tests/values-pgbouncer.yaml" --set pgbouncer.networkPolicy.enabled=false)
if grep -q "kind: NetworkPolicy" <<<"$out" || ! grep -qF 'gitdepo-pgbouncer.gitdepo.svc:6432' <<<"$out" ||
	! grep -qF "name: pgbouncer-ca" <<<"$out"; then
	echo "FAIL: pgbouncer with ha.enabled=false and pgbouncer.networkPolicy.enabled=false"
	failed=1
fi
refused "networkPolicy.httpFrom (the ingress controller's pods) is required" --set networkPolicy.enabled=true
# with networkPolicy and the search pods' content policy both on, no policy opens the instances' HTTP port to everyone
content=$(render -f "$tests/values-ha.yaml" -f "$tests/values-search.yaml" --set networkPolicy.enabled=true \
	--set 'networkPolicy.httpFrom[0].namespaceSelector.matchLabels.name=ingress' |
	awk 'BEGIN { RS = "\n---" } /\nkind: NetworkPolicy/ && /\n  name: gitdepo-content\n/')
if [ -z "$content" ] || grep -qF "port: http" <<<"$content" || ! grep -qF -- "- {port: content, protocol: TCP}" <<<"$content"; then
	echo "FAIL: the content NetworkPolicy must not open the instances' HTTP port when networkPolicy.enabled is on"
	failed=1
fi
# a separate Redis for the locks only
out=$(render "${ha[@]}" --set ha.redis.globalLockSecret=gitdepo-lock-redis)
if ! grep -qF 'GITEA__GLOBAL_LOCK__SERVICE_CONN_STR, value: "$(GITDEPO_LOCK_REDIS_URL)/0"' <<<"$out" ||
	! grep -A1 "name: GITDEPO_LOCK_REDIS_URL" <<<"$out" | grep -qF "name: gitdepo-lock-redis, key: url" ||
	! grep -qF 'GITEA__QUEUE__CONN_STR, value: "$(GITDEPO_REDIS_URL)/1"' <<<"$out"; then
	echo "FAIL: ha.redis.globalLockSecret should move only [global_lock] to its own Redis"
	failed=1
fi
# two instances keep minAvailable 1 (in the ha-shared golden file), three or more get maxUnavailable 1
if ! render "${ha[@]}" --set replicaCount=3 | grep -A14 "kind: PodDisruptionBudget" | grep -qF "maxUnavailable: 1"; then
	echo "FAIL: three instances should get a PodDisruptionBudget with maxUnavailable 1"
	failed=1
fi
# session mode with a schema is allowed; one PgBouncer gets no budget; without tlsSecret the instances use no TLS to it
out=$(render "${pgb[@]}" --set pgbouncer.poolMode=session --set config.database.SCHEMA=gitdepo --set pgbouncer.replicas=1 --set pgbouncer.tlsSecret= --set pgbouncer.allowPlaintextClients=true)
if grep -q "name: gitdepo-pgbouncer$" <<<"$(grep -A3 "kind: PodDisruptionBudget" <<<"$out")" ||
	! grep -qF 'GITEA__DATABASE__SSL_MODE, value: "disable"' <<<"$out" || ! grep -qF "pool_mode = session" <<<"$out"; then
	echo "FAIL: pgbouncer with poolMode=session, one replica and no tlsSecret"
	failed=1
fi

# an existing claim isn't checked for ReadWriteMany (its access modes aren't known here)
render "${ha[@]}" --set 'persistence.accessModes={ReadWriteOnce}' --set persistence.existingClaim=shared >/dev/null

if [ "$failed" = 0 ]; then echo "helm chart tests: ok"; fi
exit "$failed"
