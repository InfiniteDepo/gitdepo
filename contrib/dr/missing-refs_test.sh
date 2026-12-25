#!/usr/bin/env bash
# Copyright 2026 The gitdepo contributors. All rights reserved.
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Self-test of missing-refs.sh on throwaway repositories, with the psql output written by hand (no database needed).
# Usage: contrib/dr/missing-refs_test.sh
set -euo pipefail

script=$(cd "$(dirname "$0")" && pwd)/missing-refs.sh
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
root=$dir/repos
tab=$(printf '\t')

# a repository with one commit at $1 (relative to the root); prints the commit
repo() {
	git init -q --bare "$root/$1"
	git -C "$dir" init -q "work-$2"
	git -C "$dir/work-$2" -c user.name=t -c user.email=t@example.com commit -q --allow-empty -m "$2"
	git --git-dir="$root/$1" fetch -q "$dir/work-$2" HEAD:refs/heads/main
	git -C "$dir/work-$2" rev-parse HEAD
}
legacy=$(repo org/demo.git legacy)            # legacy layout, root repository
project=$(repo org/proj/leaf.git project)     # legacy layout, repository in a project
byid=$(repo .shares/p-5/10.git byid)          # by-id layout on a project share
absent=1111111111111111111111111111111111111111

row() { printf '%s\n' "$*" | tr ' ' "$tab"; }
rows() { # the rows of a complete answer, plus $@ as extra lines before the trailer
	row 1 Org/Demo - - refs/heads/main "$legacy"
	row 2 org/Proj/Leaf - - refs/heads/main "$project"
	row 10 org/proj/byid p-5 10.git refs/heads/main "$byid"
	for extra in "$@"; do row "$extra"; done
	row END - - - - $((3 + $#))
}

# runs the check on stdin, keeps its output in $out and its exit code in $rc
check() { out=$(sh "$script" "$root" 2>&1) && rc=0 || rc=$?; }
expect() { # name expected-rc [expected output]
	[ "$rc" -eq "$2" ] || { echo "FAIL $1: exit $rc, wanted $2"; echo "$out"; exit 1; }
	[ $# -lt 3 ] || [ "$out" = "$3" ] || { echo "FAIL $1: output"; echo "$out"; echo "wanted: $3"; exit 1; }
	echo "ok $1"
}

grep -q "'END'" <(sh "$script" --query) || { echo "FAIL the query has no trailer row"; exit 1; }
echo "ok the query ends with a trailer row"

check < <(rows); expect "every ref on disk, the project's legacy path included" 0 ""
check < <(rows "1 Org/Demo - - refs/heads/late $absent")
expect "a commit the copy lacks" 1 "1 Org/Demo refs/heads/late $absent missing"
check < <(rows "7 org/Gone - - refs/heads/main $absent")
expect "a repository the copy lacks" 1 "7 org/Gone refs/heads/main $absent no-repository"

# psql that fails prints nothing on stdout: never "nothing missing"
psql() { echo "psql: error: connection to server failed" >&2; return 2; }
check < <(psql -AtF "$tab" -c "$(sh "$script" --query)" 2>/dev/null || true); expect "psql failed (empty input)" 2
check </dev/null; expect "no input" 2

check < <(rows | sed '$d'); expect "the trailer dropped" 2
check < <(rows | sed '2d'); expect "a row dropped (count mismatch)" 2
check < <(rows "1 Org/Demo - - refs/heads/late $absent" | sed '4d'); expect "a missing ref's row dropped (count mismatch)" 2
check < <(rows; row 1 Org/Demo - - refs/heads/late "$absent"); expect "a row after the trailer" 2
check < <(rows | sed '$d'; row END - - - - three); expect "a malformed trailer" 2
check < <(row 1 Org/Demo - - refs/heads/main; row END - - - - 1); expect "a malformed row" 2
echo PASS
