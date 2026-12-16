#!/usr/bin/env bash
#
# bump-level.sh — classify the jump between two upstream BSC tags.
#
# Usage: bump-level.sh <from-tag> <to-tag>
#
# Prints exactly one word on stdout:
#   major    the major version increases       (v1.8.1 -> v2.0.0)
#   minor    a new minor line on the same major (v1.7.8 -> v1.8.1)
#   patch    same minor line, newer patch      (v1.7.7 -> v1.7.8)
#   none     <to> is not newer than <from>
#   unknown  either tag is not vX.Y.Z[-suffix]
#
# The comparison is against the LAST-SYNCED tag, not the tag's own digits: a
# v1.8.1 reached from v1.7.8 starts a new minor line even though its patch
# component is non-zero. Judging a tag by its own patch digit is what labelled
# the v1.7.8 -> v1.8.1 sync (533 commits, a go-ethereum minor absorbed) a
# "maintenance / bug-fix — patch" release (COR-380).
#
# BSC never moves its major (1.x), so "minor" is the level that marks a large
# upstream release in practice. Majors stay held by detect-new-tags.sh; minor
# lines still auto-sync but are flagged as high-risk in Slack, the PR and the
# per-run Linear issue.
set -euo pipefail

[ "$#" -eq 2 ] || { echo "usage: bump-level.sh <from-tag> <to-tag>" >&2; exit 2; }

# "vX.Y.Z[-anything]" -> "X Y Z"; empty when the tag does not parse.
parse() { printf '%s\n' "$1" | sed -nE 's/^v?([0-9]+)\.([0-9]+)\.([0-9]+).*/\1 \2 \3/p'; }

from="$(parse "$1")"
to="$(parse "$2")"
if [ -z "$from" ] || [ -z "$to" ]; then
  echo unknown
  exit 0
fi
read -r f_major f_minor f_patch <<<"$from"
read -r t_major t_minor t_patch <<<"$to"

if [ "$t_major" -gt "$f_major" ]; then
  echo major
elif [ "$t_major" -lt "$f_major" ]; then
  echo none
elif [ "$t_minor" -gt "$f_minor" ]; then
  echo minor
elif [ "$t_minor" -lt "$f_minor" ]; then
  echo none
elif [ "$t_patch" -gt "$f_patch" ]; then
  echo patch
elif [ "$t_patch" -lt "$f_patch" ]; then
  echo none
else
  # Same X.Y.Z. A pre-release -> its release (v1.8.0-alpha -> v1.8.0), or a
  # later pre-release of it (-alpha -> -beta, by version sort), is a step
  # forward; an identical tag or a release -> one of its own pre-releases is not.
  if [ "$1" = "$2" ]; then
    echo none
  else
    case "$1" in
      *-*) case "$2" in
             *-*) if [ "$(printf '%s\n%s\n' "$1" "$2" | sort -V | tail -n 1)" = "$2" ]; then
                    echo patch
                  else
                    echo none
                  fi ;;
             *)   echo patch ;;
           esac ;;
      *)   echo none ;;
    esac
  fi
fi
