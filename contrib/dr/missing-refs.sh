#!/bin/sh
# After a failover (docs/disaster-recovery.md): list the branches and tags the database knows whose commits are not in
# the repositories on disk, i.e. pushes that reached the database but not the replicated git data. Run it before
# anything syncs branches from git ("Sync branches" on the admin dashboard marks such branches deleted).
#
#   contrib/dr/missing-refs.sh --query          prints the SQL; run it with psql -AtF '<tab>' against the database
#   <psql output> | sh missing-refs.sh ROOT [SHARES_ROOT]
#
# ROOT is [repository] ROOT (the chart's image: /var/lib/gitea/git/repositories), SHARES_ROOT is
# [repository] STORAGE_SHARES_ROOT (default ROOT/.shares). Needs git. In Kubernetes, save the query's output first (a
# failed psql then stops here, and the file is part of the evidence), and run the check in an instance, which has git
# and the volume. Name the database by a connection service (~/.pg_service.conf or PGSERVICEFILE) and keep its
# password in a password file (~/.pgpass or PGPASSFILE, mode 0600), never in a connection string on the command line:
#
#   psql service=gitdepo -v ON_ERROR_STOP=1 -AtF "$(printf '\t')" -c "$(sh contrib/dr/missing-refs.sh --query)" >refs.tsv
#   kubectl -n gitdepo exec -i deploy/gitdepo -- sh -c "$(cat contrib/dr/missing-refs.sh)" missing-refs \
#     /var/lib/gitea/git/repositories <refs.tsv
#
# The query ends with a trailer row "END ... <number of rows>", so a psql that failed or was cut off (no output, part of
# it) is never read as "nothing missing". Output, one line per problem: <repo id> <owner/[project/]name> <ref> <commit>
# missing|no-repository. Exit status: 0 when every ref is on disk, 1 when it found any, 2 when the input is incomplete
# (no trailer, a row after it, a row count that differs from it, a malformed row): then nothing was checked reliably.
set -eu

if [ "${1:-}" = --query ]; then
	# every live branch and every published tag, with the repository's storage location ("-" for an empty share,
	# the legacy one, and for an empty folder: the owner/[project/]name.git of a row written before locations were
	# recorded, as Repository.RepoPath builds it; read collapses empty fields between tabs), then the trailer
	cat <<'SQL'
WITH refs AS (
	SELECT r.id, r.owner_name || '/' || CASE WHEN r.group_id = 0 THEN '' WHEN r.group_name = '' THEN '@' || r.group_id || '/' ELSE r.group_name || '/' END || r.name AS path,
		COALESCE(NULLIF(r.storage_share, ''), '-') AS share, COALESCE(NULLIF(r.storage_folder, ''), '-') AS folder, 'refs/heads/' || b.name AS ref, b.commit_id AS sha
	FROM branch b JOIN repository r ON r.id = b.repo_id
	WHERE NOT b.is_deleted AND b.commit_id <> ''
	UNION ALL
	SELECT r.id, r.owner_name || '/' || CASE WHEN r.group_id = 0 THEN '' WHEN r.group_name = '' THEN '@' || r.group_id || '/' ELSE r.group_name || '/' END || r.name,
		COALESCE(NULLIF(r.storage_share, ''), '-'), COALESCE(NULLIF(r.storage_folder, ''), '-'), 'refs/tags/' || t.tag_name, t.sha1
	FROM release t JOIN repository r ON r.id = t.repo_id
	WHERE NOT t.is_draft AND t.sha1 <> ''
)
SELECT id, path, share, folder, ref, sha FROM (
	SELECT 0 AS k, id AS n, CAST(id AS text) AS id, path, share, folder, ref, sha FROM refs
	UNION ALL
	SELECT 1, 0, 'END', '-', '-', '-', '-', CAST(count(*) AS text) FROM refs
) x
ORDER BY k, n, ref
SQL
	exit 0
fi

root=${1:?usage: missing-refs.sh ROOT [SHARES_ROOT] < psql output}
shares=${2:-$root/.shares}
tab=$(printf '\t')
found=0
rows=0
want=
incomplete() {
	echo "missing-refs: $1: the input is incomplete, nothing is checked reliably (did psql fail?)" >&2
	exit 2
}
while IFS=$tab read -r id name share folder ref sha; do
	[ -n "$id" ] || continue
	[ -z "$want" ] || incomplete "a row after the trailer"
	if [ "$id" = END ]; then
		case $sha in '' | *[!0-9]*) incomplete "a malformed trailer" ;; esac
		want=$sha
		continue
	fi
	[ -n "$sha" ] || incomplete "a malformed row for repository $id"
	rows=$((rows + 1))
	[ "$share" != - ] || share=
	[ "$folder" != - ] || folder="$(printf '%s' "$name" | tr '[:upper:]' '[:lower:]').git"
	if [ -n "$share" ]; then dir=$shares/$share/$folder; else dir=$root/$folder; fi
	if [ ! -d "$dir" ]; then
		echo "$id $name $ref $sha no-repository"
		found=1
	elif ! git --git-dir="$dir" cat-file -e "$sha^{commit}" 2>/dev/null; then
		echo "$id $name $ref $sha missing"
		found=1
	fi
done
[ -n "$want" ] || incomplete "no trailer row"
[ "$rows" = "$want" ] || incomplete "$rows rows, the trailer counts $want"
exit "$found"
