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
helm lint --strict "$chart" -f "$tests/values-base.yaml" -f "$tests/values-ha.yaml" -f "$tests/values-search.yaml"

golden ha-off                               # one instance: unchanged by the HA values
golden ha-shared -f "$tests/values-ha.yaml" # several instances, in-chart Redis, data on the shared volume
golden aks -f "$chart/examples/values-aks.yaml"
golden search-pods -f "$tests/values-ha.yaml" -f "$tests/values-search.yaml"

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
refused "ha.storage.azureBlob.endpoint is required" "${ha[@]}" --set ha.storage.type=azureblob

# the search pods' NetworkPolicy can be turned off (it is in the search-pods golden file when on)
if render "${ha[@]}" -f "$tests/values-search.yaml" --set ha.indexer.searchPods.networkPolicy.enabled=false | grep -q "kind: NetworkPolicy"; then
	echo "FAIL: ha.indexer.searchPods.networkPolicy.enabled=false still renders a NetworkPolicy"
	failed=1
fi

# an existing claim isn't checked for ReadWriteMany (its access modes aren't known here)
render "${ha[@]}" --set 'persistence.accessModes={ReadWriteOnce}' --set persistence.existingClaim=shared >/dev/null

if [ "$failed" = 0 ]; then echo "helm chart tests: ok"; fi
exit "$failed"
