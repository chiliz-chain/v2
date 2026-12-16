#!/usr/bin/env bash
#
# save-bundle.sh — keep the sync branch when the run cannot deliver it (COR-381).
#
# Usage: save-bundle.sh <bundle-file> <branch> <base-commit>
#
# Writes a git bundle holding <branch>'s commits on top of <base-commit> (the
# commit the run started from), checks it, and prints how to recover it. The
# workflow runs this before uploading the scratch dir as the run artifact, so a
# merge that never reached GitHub is not lost: the v1.8.1 run's attempt 1 lost
# ~59 minutes of verified agent work when its push failed.
#
# Recover from a clone that has <base-commit> (any clone of develop does):
#   git fetch sync.bundle <branch>:<branch>
#
# Exits 0 without writing anything when <branch> has no commits beyond
# <base-commit> (nothing was merged).
set -euo pipefail

[ "$#" -eq 3 ] || { echo "usage: save-bundle.sh <bundle-file> <branch> <base-commit>" >&2; exit 2; }
out="$1" branch="$2" base="$3"

ahead="$(git rev-list --count "$base..$branch")"
if [ "$ahead" -eq 0 ]; then
  echo "Nothing to save: $branch has no commits beyond ${base:0:12}."
  exit 0
fi

git bundle create "$out" "$branch" "^$base" 2>/dev/null
git bundle verify -q "$out" >/dev/null
echo "Saved $branch ($ahead commit(s) on top of ${base:0:12}) to $(basename "$out")."
echo "Recover: git fetch $(basename "$out") $branch:$branch"
