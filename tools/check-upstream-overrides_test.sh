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

mkdir -p docs templates/repo custom/templates/repo
echo "upstream v1" > templates/repo/home.tmpl
echo "override" > custom/templates/repo/home.tmpl
cat > docs/fork-ui-changes.md <<'DOC'
| Local file | Upstream file | Upstream blob | Approach | Why |
| --- | --- | --- | --- | --- |
| `custom/templates/repo/home.tmpl` | `templates/repo/home.tmpl` | `0000` | override | test |
DOC
git add -A && git commit -q -m base

check; expect "wrong blob fails" 1 "templates/repo/home.tmpl changed"
check --record custom/templates/repo/home.tmpl; expect "record" 0
grep -qF "\`$(git hash-object templates/repo/home.tmpl)\`" docs/fork-ui-changes.md || { echo "FAIL: blob not recorded"; exit 1; }
grep -qF "| override | test |" docs/fork-ui-changes.md || { echo "FAIL: record changed other cells"; exit 1; }
check; expect "unchanged passes" 0 "ok"

echo "upstream v2" > templates/repo/home.tmpl
git add -A && git commit -q -m "upstream merge"
check; expect "changed upstream fails with diff" 1 "+upstream v2"
grep -qF -- "-upstream v1" <<< "$out" || { echo "FAIL: diff lacks old line"; echo "$out"; exit 1; }
check --record; expect "record all" 0
check; expect "recorded again passes" 0

mv custom/templates/repo/home.tmpl custom/home.tmpl.bak
check; expect "missing override fails" 1 "listed but missing"
mv custom/home.tmpl.bak custom/templates/repo/home.tmpl

mv templates/repo/home.tmpl templates/home.tmpl.bak
check; expect "missing upstream fails" 1 "upstream file templates/repo/home.tmpl is missing"
mv templates/home.tmpl.bak templates/repo/home.tmpl

echo "new" > custom/templates/repo/extra.tmpl
check; expect "unlisted override fails" 1 "custom/templates/repo/extra.tmpl: override not listed"
