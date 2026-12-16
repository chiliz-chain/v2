#!/usr/bin/env bash
#
# open-sync-prs.sh — which open PRs are BSC sync PRs.
#
# Usage: gh pr list --state open --base develop --json url,headRefName \
#          | open-sync-prs.sh [--exclude-prefix <branch-prefix>]
#
# Prints the URLs of PRs whose head branch starts with bsc-sync/, space-
# separated, on one line (empty when there are none).
#
#   --exclude-prefix  leave out this run's own branches
#                     (bsc-sync/run-<run_id>-): `gh pr create` can open the PR
#                     and still exit non-zero, and the retry advice must not
#                     then call this run's PR "an earlier one". The re-run
#                     guard does NOT exclude them — an earlier attempt of this
#                     same run is exactly what it must find.
#
# A script rather than inline YAML so the filter is tested
# (tests/open-sync-prs.bats); the workflow glue around it is not.
set -euo pipefail

prefix=""
case "${1:-}" in
  --exclude-prefix) prefix="${2:?--exclude-prefix needs a value}" ;;
  "") ;;
  *) echo "usage: open-sync-prs.sh [--exclude-prefix <prefix>] < gh-json" >&2; exit 2 ;;
esac

# shellcheck disable=SC2016 # $own is a jq variable
jq -r --arg own "$prefix" '
  [ .[]
    | select(.headRefName | startswith("bsc-sync/"))
    | select($own == "" or (.headRefName | startswith($own) | not))
    | .url ]
  | join(" ")'
