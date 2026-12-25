#!/usr/bin/env bash
# Copyright 2026 The gitdepo contributors. All rights reserved.
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Offline check of the table in docs/fork-ui-changes.md: every row records the
# blob (`git hash-object`) of the in-tree upstream file it was reviewed against.
#
#   tools/check-upstream-overrides.sh                  check every row
#   tools/check-upstream-overrides.sh --record [FILE]  record the current blob of
#                                                      the row of each FILE (local
#                                                      file column; no FILE = all)
#
# The check fails when an upstream file changed since it was recorded (and
# prints the diff), when a listed file is missing, when a file is listed twice
# and when a committed file under custom/templates/ is not listed. An upstream
# file of `-` means none (a new custom/ file): nothing is compared.
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"
doc=docs/fork-ui-changes.md
[ -f "$doc" ] || { echo "$doc is missing"; exit 1; }

# rows prints "line<TAB>local<TAB>upstream<TAB>blob" for each data row of the
# first table, cells trimmed and without backticks.
rows() {
  awk -F'|' '
    /^\|/ { if (done) next; if (!header) { header = 1; next } }
    !/^\|/ { if (header) done = 1; next }
    /^\|[ :|-]+$/ { next }
    {
      out = NR
      for (i = 2; i <= 4; i++) { c = $i; gsub(/`/, "", c); gsub(/^[ \t]+|[ \t]+$/, "", c); out = out "\t" c }
      print out
    }' "$doc"
}

if [ "${1:-}" = --record ]; then
  shift
  for f in "$@"; do
    rows | cut -f2 | grep -qxF -- "$f" || { echo "FAIL $f: no row in $doc"; exit 1; }
  done
  edits=$(mktemp)
  tmp=$(mktemp)
  trap 'rm -f "$edits" "$tmp"' EXIT
  while IFS=$'\t' read -r line local upstream _; do
    if [ $# -gt 0 ]; then
      want=0
      for f in "$@"; do [ "$f" = "$local" ] && want=1; done
      [ "$want" = 1 ] || continue
    fi
    [ "$upstream" = - ] && continue
    [ -f "$upstream" ] || { echo "FAIL $local: upstream file $upstream is missing"; exit 1; }
    printf '%s\t%s\n' "$line" "$(git hash-object "$upstream")" >> "$edits"
  done < <(rows)
  awk -F'|' -v OFS='|' 'NR == FNR { blob[$1] = $2; next } FNR in blob { $4 = " `" blob[FNR] "` " } { print }' \
    FS=$'\t' "$edits" FS='|' "$doc" > "$tmp"
  cat "$tmp" > "$doc"
  exit 0
fi

fail=0
listed=$(rows | cut -f2)
while IFS= read -r f; do
  echo "FAIL $f: listed more than once (one row per file)"
  fail=1
done < <(sort <<< "$listed" | uniq -d)

while IFS=$'\t' read -r _ local upstream blob; do
  [ -n "$local" ] || continue
  if [ ! -f "$local" ]; then echo "FAIL $local: listed but missing"; fail=1; fi
  [ "$upstream" = - ] && continue
  if [ ! -f "$upstream" ]; then echo "FAIL $local: upstream file $upstream is missing"; fail=1; continue; fi
  current=$(git hash-object "$upstream")
  [ "$current" = "$blob" ] && continue
  fail=1
  echo "FAIL $local: $upstream changed since it was reviewed (recorded ${blob:-nothing}, now $current)"
  if [ -n "$blob" ] && git cat-file -e "$blob" 2>/dev/null; then
    old=$(mktemp)
    git cat-file blob "$blob" > "$old"
    git --no-pager diff --no-index "$old" "$upstream" | sed "s|${old#/}|$upstream (recorded)|g" || true
    rm -f "$old"
  else
    echo "  (blob ${blob:-?} is not in this clone, no diff)"
  fi
done < <(rows)

# committed files only: custom/ is gitignored, so a developer's local overrides don't count
while IFS= read -r f; do
  grep -qxF -- "$f" <<< "$listed" || { echo "FAIL $f: override not listed in $doc"; fail=1; }
done < <(git ls-files custom/templates)

if [ "$fail" = 1 ]; then
  echo "Update the override (or in-place edit), then run: tools/check-upstream-overrides.sh --record <local file>"
  exit 1
fi
echo "upstream overrides: ok"
