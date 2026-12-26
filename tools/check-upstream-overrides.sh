#!/usr/bin/env bash
# Copyright 2026 The gitdepo contributors. All rights reserved.
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Offline check of the table in docs/fork-ui-changes.md: every row records the
# blob of the upstream file under templates/ as it is committed (the index:
# `git rev-parse :<path>`) when the change was reviewed.
#
#   tools/check-upstream-overrides.sh                  check every row
#   tools/check-upstream-overrides.sh --record [FILE]  record the current blob of
#                                                      the row of each FILE (local
#                                                      file column; no FILE = all)
#
# The check fails when an upstream file changed since it was recorded (and
# prints the diff), when a listed file is missing or not committed, when a file
# is listed twice, when a cell is empty, when the table is empty and when a
# committed file under custom/templates/ is not listed. An upstream file of `-`
# means none (a new custom/templates/ file): nothing is compared.
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"
doc=docs/fork-ui-changes.md
[ -f "$doc" ] || { echo "$doc is missing"; exit 1; }
sep=$'\x1f' # not whitespace, so `read` keeps empty fields

norm() { realpath -m --relative-to=. -- "$1"; }

# rows prints "line␟local␟upstream␟blob" for each data row of the first table,
# cells trimmed and without backticks.
rows() {
  awk -F'|' -v sep="$sep" '
    /^\|/ { if (done) next; if (!header) { header = 1; next } }
    !/^\|/ { if (header) done = 1; next }
    /^\|[ :|-]+$/ { next }
    {
      out = NR
      for (i = 2; i <= 4; i++) { c = $i; gsub(/`/, "", c); gsub(/^[ \t]+|[ \t]+$/, "", c); out = out sep c }
      print out
    }' "$doc"
}

# blob prints the committed (index) blob of a file, or fails when it isn't committed.
blob() { git rev-parse --verify -q ":$1" 2>/dev/null; }

fail=0
err() { echo "FAIL $*"; fail=1; }

# table reads the rows into the arrays line, files, upstream, recorded and checks
# the cells; $1 = check|record (record allows an empty blob).
table() {
  line=() files=() upstream=() recorded=()
  local n l u b
  while IFS="$sep" read -r n l u b; do
    [ -n "$l" ] || { err "$doc:$n: Local file is empty"; continue; }
    [ -n "$u" ] || { err "$doc:$n: Upstream file is empty"; continue; }
    [ -n "$b" ] || [ "$1" = record ] || { err "$doc:$n: Upstream blob is empty (run --record)"; continue; }
    l=$(norm "$l")
    [ "$u" = - ] || u=$(norm "$u")
    if [ "$u" = - ] && [[ $l != custom/templates/* ]]; then
      err "$l: '-' as upstream file is only for new files under custom/templates/"
      continue
    fi
    line+=("$n") files+=("$l") upstream+=("$u") recorded+=("$b")
  done < <(rows)
  [ "${#files[@]}" -gt 0 ] || [ "$fail" = 1 ] || err "$doc: the table lists no file"
  while IFS= read -r f; do
    [ -n "$f" ] && err "$f: listed more than once (one row per file)"
  done < <(printf '%s\n' "${files[@]}" | sort | uniq -d)
  return 0
}

if [ "${1:-}" = --record ]; then
  shift
  table record
  [ "$fail" = 0 ] || exit 1
  want=()
  for f in "$@"; do
    f=$(norm "$f")
    printf '%s\n' "${files[@]}" | grep -qxF -- "$f" || { echo "FAIL $f: no row in $doc"; exit 1; }
    want+=("$f")
  done
  edits=$(mktemp)
  tmp=$(mktemp)
  trap 'rm -f "$edits" "$tmp"' EXIT
  for i in "${!files[@]}"; do
    if [ "${#want[@]}" -gt 0 ] && ! printf '%s\n' "${want[@]}" | grep -qxF -- "${files[$i]}"; then continue; fi
    [ "${upstream[$i]}" = - ] && continue
    b=$(blob "${upstream[$i]}") || { echo "FAIL ${files[$i]}: upstream file ${upstream[$i]} is not committed (git add it first)"; exit 1; }
    printf '%s\t%s\n' "${line[$i]}" "$b" >> "$edits"
  done
  [ -s "$edits" ] || { echo "FAIL nothing to record (only rows without an upstream file)"; exit 1; }
  awk -F'|' -v OFS='|' -v edits="$edits" '
    FILENAME == edits { split($0, e, "\t"); blob[e[1]] = e[2]; next }
    FNR in blob { $4 = " `" blob[FNR] "` " }
    { print }' "$edits" "$doc" > "$tmp"
  cat "$tmp" > "$doc"
  exit 0
fi

table check
for i in "${!files[@]}"; do
  l=${files[$i]} u=${upstream[$i]} b=${recorded[$i]}
  if [ ! -f "$l" ]; then err "$l: listed but missing"
  elif ! blob "$l" > /dev/null; then err "$l: listed but not committed"
  fi
  [ "$u" = - ] && continue
  if [ ! -f "$u" ]; then err "$l: upstream file $u is missing"; continue; fi
  current=$(blob "$u") || { err "$l: upstream file $u is not committed"; continue; }
  [ "$current" = "$b" ] && continue
  err "$l: $u changed since it was reviewed (recorded $b, now $current)"
  if git cat-file -e "$b" 2>/dev/null; then
    git --no-pager diff "$b" "$current" | sed "s|^--- a/$b|--- $u (recorded)|; s|^+++ b/$current|+++ $u|" || true
  else
    echo "  (blob $b is not in this clone, no diff)"
  fi
done

# committed files only: custom/ is gitignored, so a developer's local overrides don't count
while IFS= read -r f; do
  printf '%s\n' "${files[@]}" | grep -qxF -- "$f" || err "$f: override not listed in $doc"
done < <(git ls-files custom/templates)

if [ "$fail" = 1 ]; then
  echo "Update the override (or in-place edit), git add it, then run: tools/check-upstream-overrides.sh --record <local file>"
  exit 1
fi
echo "upstream overrides: ok"
