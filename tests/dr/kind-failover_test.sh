#!/usr/bin/env bash
# Tests kind-failover.sh without docker or a cluster: stub docker, kind, kubectl and helm on PATH answer what the
# script asks and record every call with the kubeconfig it ran with. Usage: tests/dr/kind-failover_test.sh
set -euo pipefail

script=$(cd "$(dirname "$0")" && pwd)/kind-failover.sh
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
late=2222222222222222222222222222222222222222

mkdir "$dir/bin"
cat >"$dir/bin/stub" <<'STUB'
#!/usr/bin/env bash
# one stub for the four tools; STUB_DIR holds its state, STUB_* its orders
tool=$(basename "$0")
printf '%s KUBECONFIG=%s %s\n' "$tool" "${KUBECONFIG:-}" "$(printf '%s' "$*" | tr '\n' ' ' | cut -c1-200)" >>"$STUB_DIR/calls"
count() { # the number of times $1 was asked, this one included
	echo x >>"$STUB_DIR/count-$1"
	wc -l <"$STUB_DIR/count-$1" | tr -d ' '
}
case $tool in
docker) exit 0 ;;
kind)
	case "$1 $2" in
	"get clusters") printf '%s' "${STUB_CLUSTERS:-}" ;;
	"create cluster")
		[ -z "${STUB_CREATE_FAILS:-}" ] || exit 1
		shift 2
		while [ $# -gt 0 ]; do
			[ "$1" != --kubeconfig ] || echo "$2" >"$STUB_DIR/kubeconfig"
			shift
		done
		;;
	esac
	exit 0
	;;
esac
# kubectl and helm: only the kubeconfig of the cluster this run created, never the caller's
if [ -z "${KUBECONFIG:-}" ] || [ "$KUBECONFIG" != "$(cat "$STUB_DIR/kubeconfig" 2>/dev/null)" ]; then
	echo "$tool $*" | head -n 1 >>"$STUB_DIR/unpinned"
	exit 1
fi
[ "$tool" = kubectl ] || exit 0
if [ -n "${STUB_EXIT_2:-}" ] && [[ "$*" == *"$STUB_EXIT_2"* ]]; then
	exit 2
fi
case "$*" in
*" missing-refs /var/lib/gitea/git/repositories")
	[ "$(count missing)" != 1 ] || { echo "1 dradmin/demo refs/heads/late $STUB_LATE missing"; exit 1; } ;;
*"rev-parse late") echo "$STUB_LATE" ;;
*"jsonpath={.spec.replicas}") echo 0 ;;
*"select pg_is_in_recovery()") [ -e "$STUB_DIR/promoted" ] && echo f || echo t ;;
*"select pg_promote(true, 60)") touch "$STUB_DIR/promoted"; echo t ;;
*"select count(*) from issue") count issues ;;
*"select count(*) from "*) echo 1 ;;
*"from audit_chain_head") echo 1:abc ;;
esac
exit 0
STUB
chmod +x "$dir/bin/stub"
for tool in docker kind kubectl helm; do ln -s stub "$dir/bin/$tool"; done

# runs the script with the stubs, keeps its output in $out, its exit code in $rc and the calls in $calls
run() {
	export STUB_DIR=$dir/state
	rm -rf "$STUB_DIR" && mkdir "$STUB_DIR"
	out=$(env PATH="$dir/bin:$PATH" KUBECONFIG="$dir/the-callers-kubeconfig" IMAGE=gitdepo:test TMPDIR="$dir" \
		STUB_LATE=$late "$@" "$script" 2>&1) && rc=0 || rc=$?
	calls=$(cat "$STUB_DIR/calls")
}
check() { # name condition...
	"${@:2}" || { echo "FAIL $1"; echo "$out"; echo "calls:"; echo "$calls"; exit 1; }
	echo "ok $1"
}
called() { grep -q "^$1" <<<"$calls"; }
not_called() { ! called "$1"; }
not_skipped() { ! grep -q SKIPPED <<<"$out"; }
pinned() { [ ! -e "$STUB_DIR/unpinned" ] && called "kubectl KUBECONFIG=$(cat "$STUB_DIR/kubeconfig") "; }

run env
check "the whole run passes" [ "$rc" = 0 ]
check "every kubectl and helm call uses the kubeconfig of the cluster it created" pinned
check "it deletes the cluster it created" called "kind KUBECONFIG=[^ ]* delete cluster --name gitdepo-dr"

run env STUB_EXIT_2="create namespace"
check "a command that exits 2 makes it exit 1" [ "$rc" = 1 ]
check "a failed run is not reported as skipped" not_skipped
check "a failed run deletes the cluster it created" called "kind KUBECONFIG=[^ ]* delete cluster --name gitdepo-dr"
check "a failed run's diagnostics use that kubeconfig too" pinned

run env STUB_CLUSTERS=$'other\ngitdepo-dr\n'
check "an existing cluster is refused" [ "$rc" = 1 ]
check "an existing cluster is not created again" not_called "kind KUBECONFIG=[^ ]* create"
check "an existing cluster is not deleted" not_called "kind KUBECONFIG=[^ ]* delete"
check "an existing cluster is not touched" not_called "kubectl\|helm"

run env STUB_CREATE_FAILS=1
check "a failed create fails the run" [ "$rc" = 1 ]
check "a cluster that was not created is not deleted" not_called "kind KUBECONFIG=[^ ]* delete"
check "a cluster that was not created is not touched" not_called "kubectl\|helm"
echo PASS
