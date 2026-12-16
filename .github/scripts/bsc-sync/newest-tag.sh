#!/usr/bin/env bash
#
# newest-tag.sh — print the newest of the given BSC tags.
#
# Usage: newest-tag.sh <tag> [<tag> ...]
#
# "Newest" by bump-level.sh's ordering, not by position: an explicit dispatch
# list is in the order someone typed it, and `sort -V` ranks v1.8.0-alpha above
# v1.8.0. One helper for the detect step and run-sync.sh, so the release size a
# run is labelled with (patch / minor line / major) is computed one way only.
set -euo pipefail

[ "$#" -ge 1 ] || { echo "usage: newest-tag.sh <tag> [<tag> ...]" >&2; exit 2; }
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

newest="$1"; shift
for t in "$@"; do
  case "$("$SCRIPT_DIR/bump-level.sh" "$newest" "$t")" in
    patch|minor|major) newest="$t" ;;
  esac
done
printf '%s\n' "$newest"
