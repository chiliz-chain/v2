#!/usr/bin/env bash
#
# delivery-gate.sh — decide whether a BSC sync run delivered what it detected.
#
# Exit 0 when a draft PR holds every detected tag; otherwise print one
# ::error:: line per reason and exit 1, which turns the job red. The workflow
# runs it last, after the report, artifacts and Slack have all happened.
#
# Why this exists: run-sync.sh exits 0 when the agent errors or a tag cannot be
# merged (so the report, artifacts and Slack still happen), which left the
# v1.8.1 retry GREEN while Slack said FAILED, and let partial syncs pass
# (COR-380). It is a script, not inline YAML, so every case is tested
# (tests/delivery-gate.bats).
#
# Inputs (env, from run-sync.sh and the PR step via GITHUB_ENV):
#   preflight_error agent_error errored_tags agent_error_msg incomplete
#   not_synced_tags stop_reason pr_url
#   HANDOFF_MISSING  "true" when the sync job's results could not be loaded:
#                    every flag above is then unknown, so the run cannot be
#                    called delivered even with a PR URL
set -euo pipefail

reasons=()
if [ "${HANDOFF_MISSING:-false}" = "true" ]; then
  reasons+=("the sync job's results (handoff) could not be loaded, so the sync cannot be confirmed complete${pr_url:+ — check $pr_url by hand}")
fi
if [ -n "${preflight_error:-}" ]; then
  reasons+=("the Claude API check failed before any merge: ${preflight_error}")
fi
if [ "${agent_error:-0}" != "0" ]; then
  reasons+=("the conflict-resolution agent failed on: ${errored_tags:-?} (${agent_error_msg:-see the agent log})")
fi
# Partial = some detected tag never made it into a commit, whatever the cause
# (unrecoverable merge, conflicts with no agent). Not keyed on `unresolved`:
# conflict markers committed for a human are a complete sync with work left in
# the PR, not a missing tag. Skipped on agent error, which is reported above.
if [ "${incomplete:-false}" = "true" ] && [ "${agent_error:-0}" = "0" ]; then
  reasons+=("partial sync — not synced: ${not_synced_tags:-?} (${stop_reason:-see the report})")
fi
if [ -z "${pr_url:-}" ]; then
  reasons+=("no draft PR was opened")
fi

if [ "${#reasons[@]}" -eq 0 ]; then
  echo "Sync delivered: ${pr_url}"
  exit 0
fi
for r in "${reasons[@]}"; do echo "::error::BSC sync incomplete — $r"; done
exit 1
