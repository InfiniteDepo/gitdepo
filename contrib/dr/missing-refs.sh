#!/bin/sh
# After a failover (docs/disaster-recovery.md): list the branches and tags the database knows whose commits are not in
# the repositories on disk, i.e. pushes that reached the database but not the replicated git data. Run it before
# anything syncs branches from git ("Sync branches" on the admin dashboard marks such branches deleted).
#
#   contrib/dr/missing-refs.sh --query          prints the SQL; run it with psql -AtF '<tab>' against the database
#   <psql output> | sh missing-refs.sh ROOT [SHARES_ROOT]
#
# ROOT is [repository] ROOT (the chart's image: /var/lib/gitea/git/repositories), SHARES_ROOT is
# [repository] STORAGE_SHARES_ROOT (default ROOT/.shares). Needs git. In Kubernetes, run the check in an instance,
# which has git and the volume:
#
#   psql "$DSN" -AtF "$(printf '\t')" -c "$(sh contrib/dr/missing-refs.sh --query)" |
#     kubectl -n gitdepo exec -i deploy/gitdepo -- sh -c "$(cat contrib/dr/missing-refs.sh)" missing-refs \
#       /var/lib/gitea/git/repositories
#
# Output, one line per problem: <repo id> <owner/name> <ref> <commit> missing|no-repository. Exit status 1 when it
# found any, 0 when every ref is on disk.
set -eu

if [ "${1:-}" = --query ]; then
	# every live branch and every published tag, with the repository's storage location ("-" for an empty share,
	# the legacy one, and for an empty folder: the owner/name.git of a row written before locations were recorded;
	# read collapses empty fields between tabs)
	cat <<'SQL'
SELECT r.id, r.owner_name || '/' || r.name, COALESCE(NULLIF(r.storage_share, ''), '-'), COALESCE(NULLIF(r.storage_folder, ''), '-'), 'refs/heads/' || b.name, b.commit_id
FROM branch b JOIN repository r ON r.id = b.repo_id
WHERE NOT b.is_deleted AND b.commit_id <> ''
UNION ALL
SELECT r.id, r.owner_name || '/' || r.name, COALESCE(NULLIF(r.storage_share, ''), '-'), COALESCE(NULLIF(r.storage_folder, ''), '-'), 'refs/tags/' || t.tag_name, t.sha1
FROM release t JOIN repository r ON r.id = t.repo_id
WHERE NOT t.is_draft AND t.sha1 <> ''
ORDER BY 1, 5
SQL
	exit 0
fi

root=${1:?usage: missing-refs.sh ROOT [SHARES_ROOT] < psql output}
shares=${2:-$root/.shares}
tab=$(printf '\t')
found=0
while IFS=$tab read -r id name share folder ref sha; do
	[ -n "$id" ] || continue
	[ "$share" != - ] || share=
	[ "$folder" != - ] || folder="$(printf '%s' "$name" | tr 'A-Z' 'a-z').git"
	if [ -n "$share" ]; then dir=$shares/$share/$folder; else dir=$root/$folder; fi
	if [ ! -d "$dir" ]; then
		echo "$id $name $ref $sha no-repository"
		found=1
	elif ! git --git-dir="$dir" cat-file -e "$sha^{commit}" 2>/dev/null; then
		echo "$id $name $ref $sha missing"
		found=1
	fi
done
exit "$found"
