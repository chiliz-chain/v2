#!/usr/bin/env bats
# delivery-gate.sh: when a sync run goes red.

setup() { load common; }

gate() { run_clean delivery-gate.sh "$@"; }

@test "delivered: a PR with every detected tag passes" {
  gate pr_url=https://pr/1 incomplete=false agent_error=0
  assert_success
  assert_output "Sync delivered: https://pr/1"
}

@test "committed conflict markers are still a complete sync" {
  gate pr_url=https://pr/1 incomplete=false agent_error=0 unresolved=3
  assert_success
}

@test "no PR (the 2026-10-19 attempt-1 shape): red" {
  gate incomplete=false agent_error=0
  assert_failure
  assert_output "::error::BSC sync incomplete — no draft PR was opened"
}

@test "agent error (the attempt-2 shape): red, quotes the error, no duplicate partial line" {
  gate agent_error=1 errored_tags=v1.8.1 agent_error_msg="usage limit" incomplete=true not_synced_tags=v1.8.1
  assert_failure
  assert_line "::error::BSC sync incomplete — the conflict-resolution agent failed on: v1.8.1 (usage limit)"
  assert_line "::error::BSC sync incomplete — no draft PR was opened"
  refute_output --partial "partial sync"
}

@test "partial PR without an agent error (unrecoverable / no agent): red" {
  gate pr_url=https://pr/5 agent_error=0 incomplete=true not_synced_tags=v1.8.1 stop_reason="v1.8.1 has 3 conflicted file(s) and no agent"
  assert_failure
  assert_output "::error::BSC sync incomplete — partial sync — not synced: v1.8.1 (v1.8.1 has 3 conflicted file(s) and no agent)"
}

@test "empty environment: red (no PR), not a crash" {
  gate
  assert_failure 1
  assert_output --partial "no draft PR was opened"
}

@test "preflight failed: red, says why" {
  gate preflight_error="API Error: 400 usage limits"
  assert_failure
  assert_line "::error::BSC sync incomplete — the Claude API check failed before any merge: API Error: 400 usage limits"
}

@test "handoff missing: red even with a PR URL (its flags are unknown)" {
  gate HANDOFF_MISSING=true pr_url=https://pr/7
  assert_failure
  assert_output --partial "could not be loaded"
  assert_output --partial "https://pr/7"
}
