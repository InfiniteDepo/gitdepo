#!/usr/bin/env bash
# Copyright 2026 The gitdepo contributors. All rights reserved.
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Self-test of check-upstream-overrides.sh on a throwaway repository.
set -euo pipefail

script=$(cd "$(dirname "$0")" && pwd)/check-upstream-overrides.sh
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
cd "$dir"
git init -q -b develop .
git config user.name Tester
git config user.email tester@example.com
git config commit.gpgsign false

check() { out=$("$script" "$@" 2>&1) && rc=0 || rc=$?; }
expect() { # name expected-rc [text the output must hold]
  [ "$rc" -eq "$2" ] || { echo "FAIL $1: exit $rc, wanted $2"; echo "$out"; exit 1; }
  [ -z "${3:-}" ] || grep -qF -- "$3" <<< "$out" || { echo "FAIL $1: output lacks '$3'"; echo "$out"; exit 1; }
  echo "ok $1"
}

# table writes the doc: the header, then each argument as a row
table() { { echo '| Local file | Upstream file | Upstream blob | Approach | Why |'; echo '| --- | --- | --- | --- | --- |'; printf '%s\n' "$@"; } > docs/fork-ui-changes.md; }
rows=(
  '| `custom/templates/repo/home.tmpl` | `templates/repo/home.tmpl` | `0000` | override | test |'
  '| `templates/repo/list.tmpl` | `templates/repo/list.tmpl` | `0000` | in-place | test |'
  '| `custom/templates/repo/extra.tmpl` | - | - | new | no upstream file |'
)

mkdir -p docs templates/repo custom/templates/repo
echo "upstream v1" > templates/repo/home.tmpl
echo "edited in place" > templates/repo/list.tmpl
echo "override" > custom/templates/repo/home.tmpl
echo "new page" > custom/templates/repo/extra.tmpl
table "${rows[@]}"
cat >> docs/fork-ui-changes.md <<'DOC'

Another table, not part of the list:

| Name | Value |
| --- | --- |
| `custom/templates/repo/gone.tmpl` | x |
DOC
git add -A && git commit -q -m base

check; expect "wrong blob fails" 1 "templates/repo/home.tmpl changed"
check --record custom/templates/repo/nothere.tmpl; expect "record of an unlisted file fails" 1 "no row"
check --record custom/templates/repo/extra.tmpl; expect "record of only '-' rows fails" 1 "nothing to record"
[ -s docs/fork-ui-changes.md ] || { echo "FAIL: record emptied the doc"; exit 1; }
check --record ./custom/templates/repo/home.tmpl; expect "record one row (path normalised)" 0
grep -qF "\`$(git rev-parse :templates/repo/home.tmpl)\`" docs/fork-ui-changes.md || { echo "FAIL: blob not recorded"; exit 1; }
grep -qF '| `templates/repo/list.tmpl` | `templates/repo/list.tmpl` | `0000` | in-place | test |' docs/fork-ui-changes.md || { echo "FAIL: record changed another row"; exit 1; }
grep -qF '| `custom/templates/repo/gone.tmpl` | x |' docs/fork-ui-changes.md || { echo "FAIL: record changed the second table"; exit 1; }
check; expect "in-place row with an old blob fails" 1 "templates/repo/list.tmpl changed"
check --record templates/repo/list.tmpl; expect "record in-place row" 0
check; expect "unchanged passes (in-place, '-' upstream, second table ignored)" 0 "ok"
grep -qF '| `custom/templates/repo/extra.tmpl` | - | - | new |' docs/fork-ui-changes.md || { echo "FAIL: '-' row changed"; exit 1; }
git add -A && git commit -q -m recorded
good=$(cat docs/fork-ui-changes.md)
restore() { printf '%s\n' "$good" > docs/fork-ui-changes.md; }
# addrow adds a row at the end of the first table
addrow() { awk -v row="$1" '{ print } /extra\.tmpl/ { print row }' docs/fork-ui-changes.md > doc.tmp && mv doc.tmp docs/fork-ui-changes.md; }

echo "upstream v2" > templates/repo/home.tmpl
check; expect "unstaged upstream change is not seen" 0
git add templates/repo/home.tmpl
check; expect "changed upstream fails with diff" 1 "+upstream v2"
grep -qF -- "-upstream v1" <<< "$out" || { echo "FAIL: diff lacks old line"; echo "$out"; exit 1; }
check --record; expect "record all" 0
check; expect "recorded again passes" 0
git commit -q -am "upstream merge"
good=$(cat docs/fork-ui-changes.md)

echo "edited again" > templates/repo/list.tmpl && git add templates/repo/list.tmpl
check; expect "later edit of an in-place file fails" 1 "templates/repo/list.tmpl changed"
check --record templates/repo/list.tmpl; expect "record" 0
git commit -q -am "edit"
good=$(cat docs/fork-ui-changes.md)

mv custom/templates/repo/home.tmpl custom/home.tmpl.bak
check; expect "missing override fails" 1 "listed but missing"
mv custom/home.tmpl.bak custom/templates/repo/home.tmpl

mv templates/repo/home.tmpl templates/home.tmpl.bak
check; expect "missing upstream fails" 1 "upstream file templates/repo/home.tmpl is missing"
mv templates/home.tmpl.bak templates/repo/home.tmpl

echo "local only" > custom/templates/repo/local.tmpl
check; expect "untracked local override is ignored" 0
git add custom/templates/repo/local.tmpl
check; expect "unlisted committed override fails" 1 "custom/templates/repo/local.tmpl: override not listed"
git rm -q --cached custom/templates/repo/local.tmpl

addrow '| `custom/templates/repo/local.tmpl` | - | - | new | not committed |'
check; expect "listed file that isn't committed fails" 1 "custom/templates/repo/local.tmpl: listed but not committed"
restore

addrow '| `./templates//repo/list.tmpl` | `templates/repo/list.tmpl` | `0000` | in-place | twice |'
check; expect "file listed twice (other spelling) fails" 1 "templates/repo/list.tmpl: listed more than once"
restore

addrow '| `templates/repo/home.tmpl` | - | - | in-place | no check |'
check; expect "'-' outside custom/templates fails" 1 "only for new files under custom/templates/"
restore

addrow '| `templates/repo/home.tmpl` | | `0000` | in-place | empty cell |'
check; expect "empty upstream cell fails by name" 1 "Upstream file is empty"
check --record; expect "record with an empty cell fails" 1 "Upstream file is empty"
restore
addrow '| `templates/repo/home.tmpl` | `templates/repo/home.tmpl` | | in-place | not recorded |'
check; expect "empty blob fails by name" 1 "Upstream blob is empty"
restore

table
check; expect "empty table fails" 1 "the table lists no file"
check --record; expect "record of an empty table fails" 1 "lists no file"
echo "# no table" > docs/fork-ui-changes.md
check; expect "no table fails" 1 "the table lists no file"
restore
check; expect "restored passes" 0
