#!/usr/bin/env bash
# Copyright 2026 The gitdepo contributors. All rights reserved.
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Offline check of docs/fork-ui-changes.md: every row records the blob
# (`git hash-object`) of the in-tree upstream file it was reviewed against.
#
#   tools/check-upstream-overrides.sh                 check every row
#   tools/check-upstream-overrides.sh --record [FILE] record the current blob of
#                                                     the rows of FILE (local file
#                                                     column; no FILE = every row)
#
# The check fails when an upstream file changed since it was recorded (and
# prints the diff), when a listed file is missing, and when a file under
# custom/templates/ is not listed.
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"
doc=docs/fork-ui-changes.md
[ -f "$doc" ] || { echo "$doc is missing"; exit 1; }

# rows prints "local<TAB>upstream<TAB>blob" for each table row, without backticks.
rows() {
  awk -F'|' '
    /^\|/ && !header { header = 1; next }
    /^\|[ :|-]+$/    { next }
    /^\|/ && header {
      out = ""
      for (i = 2; i <= 4; i++) { c = $i; gsub(/`|^[ \t]+|[ \t]+$/, "", c); out = out (i > 2 ? "\t" : "") c }
      print out
    }' "$doc"
}

if [ "${1:-}" = --record ]; then
  shift
  tmp=$(mktemp)
  trap 'rm -f "$tmp"' EXIT
  while IFS= read -r line; do
    if [[ $line == \|* ]] && IFS='|' read -r _ local upstream blob rest <<< "$line"; then
      l=$(tr -d '` ' <<< "$local") u=$(tr -d '` ' <<< "$upstream")
      want=1
      if [ $# -gt 0 ]; then want=0; for f in "$@"; do [ "$f" = "$l" ] && want=1; done; fi
      if [ "$want" = 1 ] && [ -f "$u" ] && [ "$u" != "Upstream file" ] && [[ $u != -* ]]; then
        line="|$local|$upstream| \`$(git hash-object "$u")\` |$rest"
      fi
    fi
    printf '%s\n' "$line"
  done < "$doc" > "$tmp"
  cat "$tmp" > "$doc"
  exit 0
fi

fail=0
listed=$(rows | cut -f1)
while IFS=$'\t' read -r local upstream blob; do
  [ -n "$local" ] || continue
  if [ ! -f "$local" ]; then echo "FAIL $local: listed but missing"; fail=1; fi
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

while IFS= read -r f; do
  grep -qxF "$f" <<< "$listed" || { echo "FAIL $f: override not listed in $doc"; fail=1; }
done < <(find custom/templates -type f 2>/dev/null | sort)

if [ "$fail" = 1 ]; then
  echo "Update the override (or in-place edit), then run: tools/check-upstream-overrides.sh --record <local file>"
  exit 1
fi
echo "upstream overrides: ok"
