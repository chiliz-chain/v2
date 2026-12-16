#!/usr/bin/env bash
#
# check-sync-branch.sh — may the deliver job push this branch? (COR-381)
#
# Usage: check-sync-branch.sh <base-commit> <branch>
#
# The branch comes out of the sync job, where untrusted code ran (the agent,
# `go test` on merged upstream code). The deliver job pushes it with the bot
# App token, so before that:
#
#   1. it must descend from <base-commit>, the commit the run started from —
#      a branch built on anything else is not this run's sync;
#   2. it must not change anything under .github/workflows/. A workflow added
#      or edited there runs IN THIS REPO, with its secrets, as soon as it is
#      pushed (an `on: push` trigger needs no merge) — the escalation the job
#      split exists to block. Upstream workflows that merge in silently (see
#      CLAUDE.md, "Ours-entirely areas") take the same path, and a human has to
#      drop them anyway.
#
# Exit 0 when the branch may be pushed. Otherwise exit 1, with one line on
# stdout saying why (for Slack) and the details on stderr. Nothing is changed.
set -euo pipefail

[ "$#" -eq 2 ] || { echo "usage: check-sync-branch.sh <base-commit> <branch>" >&2; exit 2; }
base="$1" branch="$2"

if ! git merge-base --is-ancestor "$base" "$branch" 2>/dev/null; then
  echo "the sync branch does not descend from the run's start commit (${base:0:12})"
  exit 1
fi

touched="$(git diff --name-only "$base" "$branch" -- .github/workflows/)"
if [ -n "$touched" ]; then
  n="$(printf '%s\n' "$touched" | grep -c .)"
  echo "the sync branch changes ${n} file(s) under .github/workflows/ — refused, since a pushed workflow runs with the repo's secrets; drop them from the bundle by hand"
  printf '%s\n' "$touched" | sed 's/^/  workflow change: /' >&2
  exit 1
fi
echo "ok"
