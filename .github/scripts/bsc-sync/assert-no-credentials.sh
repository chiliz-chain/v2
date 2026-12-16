#!/usr/bin/env bash
#
# assert-no-credentials.sh — fail if git would hand a stored credential to
# anything running in this checkout (COR-381).
#
# The sync runs untrusted code in its checkout: the conflict-resolution agent
# (with --dangerously-skip-permissions) and `go test` on freshly merged upstream
# code. Before COR-381, actions/checkout persisted the bot's contents:write
# token in .git/config, where either could read it and push. The checkout now
# uses persist-credentials: false and the push step passes a fresh token on its
# own command line; this check keeps a later edit (or an actions/checkout
# upgrade that stores credentials differently) from quietly undoing that.
#
# Looks for:
#   http.<url>.extraheader   how actions/checkout v4 stores the token — in ANY
#                            scope, since a header is always sent
#   includeIf.*.path         how newer checkouts point at a credentials file —
#                            in the repo's own config
#   credential.helper        a helper configured for this repo
# A global/system credential.helper is not flagged: with nothing stored it
# answers nothing, and a developer machine always has one.
# Prints which keys are set — never their values — and exits 1 if any is.
#
# Usage: assert-no-credentials.sh [repo-dir]   (default: current directory)
set -euo pipefail

cd "${1:-.}"
found=0
while IFS= read -r key; do
  [ -n "$key" ] || continue
  echo "::error::git config sets '$key' — a stored credential is readable inside the sync checkout"
  found=1
done < <(
  git config --name-only --get-regexp '^http\..*\.extraheader$' 2>/dev/null || true
  git config --local --name-only --get-regexp '^(includeif\..*\.path|credential\..*helper|credential\.helper)$' 2>/dev/null || true
)

if [ "$found" -ne 0 ]; then
  exit 1
fi
echo "No stored git credentials in this checkout."
