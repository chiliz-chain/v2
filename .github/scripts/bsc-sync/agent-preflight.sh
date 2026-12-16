#!/usr/bin/env bash
#
# agent-preflight.sh — one tiny agent call before any merge (COR-381).
#
# The v1.8.1 retry spent ~30 minutes in the merge step before failing on
# "workspace API usage limits … regain access on 2026-11-01". This asks the
# configured model for one word first, so an unusable API (usage limit, auth,
# bad model) is reported in seconds, before anything is merged or spent.
# Transient failures are retried like any other agent call (agent-lib.sh).
#
# Exit 0 and print "ok" when the agent answers; exit 1 and print the one-line
# error otherwise.
#
# Env: CLAUDE_BIN, CLAUDE_MODEL, and the agent-lib.sh knobs. Writes its log to
# $AGENT_REPORT_DIR/preflight.* (default: a temp dir), and its row to
# $AGENT_REPORT_DIR/calls.tsv like every other agent call — so the run's cost
# totals include it, and a failed preflight still reports what it cost.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# A one-word answer does not need the long per-call timeout. A malformed
# PREFLIGHT_TIMEOUT falls back to 3m, not to agent-lib's 120m (a hung API
# would then hold the preflight for two hours), and the warning names it.
AGENT_TIMEOUT="${PREFLIGHT_TIMEOUT:-3m}"
AGENT_TIMEOUT_DEFAULT=3m
AGENT_TIMEOUT_NAME=PREFLIGHT_TIMEOUT
# shellcheck source=SCRIPTDIR/agent-lib.sh
. "$SCRIPT_DIR/agent-lib.sh"

dir="${AGENT_REPORT_DIR:-$(mktemp -d)}"
mkdir -p "$dir"
model_args=(); [ -n "${CLAUDE_MODEL:-}" ] && model_args=(--model "$CLAUDE_MODEL")

rc=0
run_agent_retrying "$dir/preflight" "" ${model_args[@]+"${model_args[@]}"} \
  <<<"Reply with the single word OK and nothing else." || rc=$?
if [ "$rc" -eq 0 ]; then
  echo ok
  exit 0
fi
# A one-word answer that takes minutes means the API is not answering: say so.
# "agent timed out after 3m" would read as our per-call limit, and send people
# to raise BSC_SYNC_AGENT_TIMEOUT, which does not govern this call.
if [ "$AGENT_RC" = 124 ]; then
  AGENT_ERROR="the Claude API did not answer a one-word request within $AGENT_TIMEOUT (connection or service problem)"
fi
printf '%s\n' "$AGENT_ERROR"
exit 1
