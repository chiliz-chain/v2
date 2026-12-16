#!/usr/bin/env bats
# shellcheck disable=SC2016 # literal $ and backticks in expected text and fake scripts
# slack-text.sh: one test per run outcome. The message must follow what the run
# DELIVERED, not just what it merged (COR-380).

setup() {
  load common
  # A delivered-looking v1.7.8 -> v1.8.1 run, before the delivery outcomes.
  BASE=(DETECT_COUNT=1 MAJOR_COUNT=0 FROM_TAG=v1.7.8 RUN_URL=https://run
        synced_tags=v1.8.1 last_committed=v1.8.1 has_changes=true agent_error=0
        from_tag=v1.7.8 newest_synced=v1.8.1 bump_level=minor
        high=18 low=5 unresolved=0 unverified=0 verify_status=pass
        branch=bsc-sync/run-1-1)
  # An agent error before anything merged, no PR from this run.
  AGENT_NOPR=(DETECT_COUNT=1 FROM_TAG=v1.7.8 RUN_URL=https://run synced_tags=
              errored_tags=v1.8.1 agent_error=1 has_changes=false)
  # A partial PR without an agent error.
  PARTIAL=(DETECT_COUNT=2 FROM_TAG=v1.7.7 RUN_URL=https://run synced_tags=v1.7.8 last_committed=v1.7.8
           has_changes=true agent_error=0 high=0 low=0 unresolved=0 verify_status=pass incomplete=true
           not_synced_tags=v1.8.1 PUSH_OUTCOME=success PR_OUTCOME=success pr_url=https://pr/5)
}

slack() { run_clean slack-text.sh "$@"; assert_success; }

# --- delivered ---------------------------------------------------------------

@test "delivered minor line: ready for review, flagged high-risk, never 'patch'" {
  slack "${BASE[@]}" TOKEN_OUTCOME=success PUSH_OUTCOME=success PR_OUTCOME=success pr_url=https://pr/1
  assert_output --partial "ready for review"
  assert_output --partial "new minor line* (v1.7 → v1.8)"
  assert_output --partial "High-risk upstream release"
  assert_output --partial "<https://pr/1|draft PR>"
  refute_output --partial "patch"
}

@test "delivered patch: typed as patch, no high-risk line" {
  slack DETECT_COUNT=1 FROM_TAG=v1.7.7 RUN_URL=https://run synced_tags=v1.7.8 last_committed=v1.7.8 \
    from_tag=v1.7.7 newest_synced=v1.7.8 bump_level=patch \
    has_changes=true high=0 low=0 unresolved=0 verify_status=pass PUSH_OUTCOME=success PR_OUTCOME=success pr_url=https://pr/2
  assert_output --partial "patch (v1.7.7 → v1.7.8)"
  refute_output --partial "High-risk"
}

@test "red verification: no merge call to action" {
  slack "${BASE[@]}" verify_status=fail PUSH_OUTCOME=success PR_OUTCOME=success pr_url=https://pr/4
  assert_output --partial "do not merge until it is green"
}

# --- merged, not delivered ---------------------------------------------------

@test "push failed (the 2026-10-19 attempt-1 shape): NOT delivered, merge lost" {
  slack "${BASE[@]}" TOKEN_OUTCOME=success PUSH_OUTCOME=failure PR_OUTCOME=skipped
  assert_output --partial "merged but NOT delivered"
  assert_output --partial "pushing the sync branch"
  assert_output --partial "merge result is *lost*"
  refute_output --partial "ready for review"
  refute_output --partial "with the *force*"
}

@test "token refresh failed: names the step" {
  slack "${BASE[@]}" TOKEN_OUTCOME=failure PUSH_OUTCOME=skipped PR_OUTCOME=skipped
  assert_output --partial "refreshing the bot token"
}

@test "PR failed: branch was pushed, Linear issue mentioned" {
  slack "${BASE[@]}" TOKEN_OUTCOME=success PUSH_OUTCOME=success PR_OUTCOME=failure sync_issue_ref=COR-999
  assert_output --partial "opening the draft PR"
  assert_output --partial "\`bsc-sync/run-1-1\` *was pushed*"
  assert_output --partial "COR-999"
}

@test "push failed with an earlier sync PR open: close it or force" {
  slack "${BASE[@]}" TOKEN_OUTCOME=success PUSH_OUTCOME=failure PR_OUTCOME=skipped \
    OPEN_SYNC_PRS="https://github.com/o/r/pull/88"
  assert_output --partial "close it first, or re-run"
  refute_output --partial "No *force* needed"
}

# --- agent errors ------------------------------------------------------------

@test "agent error (the 2026-10-19 attempt-2 shape): quotes the real error, escaped" {
  slack "${AGENT_NOPR[@]}" agent_error_msg='API Error: 400 You have reached your specified workspace API usage limits. You will regain access on 2026-11-01 at 00:00 UTC. <x> & y'
  assert_output --partial "FAILED — incomplete"
  assert_output --partial "regain access on 2026-11-01"
  assert_output --partial "&lt;x&gt; &amp; y"
  assert_output --partial "No *force* needed"
  refute_output --partial "partial"
}

@test "agent error: backticks cannot close the code span" {
  # shellcheck disable=SC2016 # literal backticks are the point
  slack "${AGENT_NOPR[@]}" agent_error_msg='Error: `--model` x'
  assert_output --partial "\`Error: '--model' x\`"
}

@test "agent error with an earlier sync PR open (forced retry): close it or force" {
  slack "${AGENT_NOPR[@]}" OPEN_SYNC_PRS="https://github.com/o/r/pull/88"
  assert_output --partial "<https://github.com/o/r/pull/88|#88>"
  assert_output --partial "close it first, or re-run"
  refute_output --partial "No *force* needed"
}

@test "agent error, open-PR lookup failed: conditional advice" {
  slack "${AGENT_NOPR[@]}" OPEN_SYNC_PRS=unknown
  assert_output --partial "If an earlier sync PR is still open"
}

@test "agent error after a partial PR: force advice, links the PR" {
  slack DETECT_COUNT=2 FROM_TAG=v1.7.7 RUN_URL=https://run synced_tags=v1.7.8 last_committed=v1.7.8 \
    errored_tags=v1.8.1 agent_error=1 has_changes=true PUSH_OUTCOME=success PR_OUTCOME=success pr_url=https://pr/3
  assert_output --partial "with the *force* option"
  assert_output --partial "<https://pr/3|draft PR>"
}

@test "agent error after a merge whose push failed: marked lost, never 'Synced OK'" {
  slack DETECT_COUNT=2 FROM_TAG=v1.7.7 RUN_URL=https://run synced_tags=v1.7.8 last_committed=v1.7.8 \
    errored_tags=v1.8.1 agent_error=1 has_changes=true \
    TOKEN_OUTCOME=success PUSH_OUTCOME=failure PR_OUTCOME=skipped
  assert_output --partial "NOT delivered (pushing the sync branch failed"
  refute_output --partial "Synced OK"
}

@test "agent error after a pushed branch whose PR failed: recoverable, not lost" {
  slack DETECT_COUNT=2 FROM_TAG=v1.7.7 RUN_URL=https://run synced_tags=v1.7.8 last_committed=v1.7.8 \
    errored_tags=v1.8.1 agent_error=1 has_changes=true branch=bsc-sync/run-9-1 \
    incomplete=true not_synced_tags=v1.8.1 TOKEN_OUTCOME=success PUSH_OUTCOME=success PR_OUTCOME=failure
  assert_output --partial "pushed to \`bsc-sync/run-9-1\`, but opening the draft PR failed"
  refute_output --partial "lost"
}

# --- partial syncs without an agent error ------------------------------------

@test "partial PR (unrecoverable merge): PARTIAL, names the missing tag, no merge CTA" {
  slack "${PARTIAL[@]}" failed=1 stop_reason="v1.8.1 could not be merged at all (unrecoverable; see merge-v1.8.1.err)"
  assert_output --partial "PARTIAL: 1 of 2 releases"
  assert_output --partial "*NOT synced:* v1.8.1"
  assert_output --partial "could not be merged at all"
  refute_output --partial "review & merge"
  refute_output --partial "ready for review"
}

@test "partial PR (no agent): PARTIAL, says why, not ready for review" {
  slack "${PARTIAL[@]}" stop_reason="v1.8.1 has 3 conflicted file(s) and no agent was available to resolve them"
  assert_output --partial "PARTIAL: 1 of 2 releases"
  assert_output --partial "no agent was available"
  refute_output --partial "ready for review"
}

# --- nothing merged ------------------------------------------------------------

@test "nothing to do" {
  slack DETECT_COUNT=0 MAJOR_COUNT=0
  assert_output --partial "nothing to do"
}

@test "major held: alert" {
  slack DETECT_COUNT=0 MAJOR_COUNT=1 MAJOR_TAGS=v2.0.0
  assert_output --partial "major release(s) NOT auto-merged"
}

@test "nothing merged: could not complete" {
  slack DETECT_COUNT=1 RUN_URL=https://run has_changes=false agent_error=0
  assert_output --partial "could not complete"
}

@test "empty environment still renders (unset vars under set -u)" {
  slack
  assert_output --partial "could not complete"
}

# --- COR-381: preflight, saved bundle, cost -----------------------------------

@test "preflight failed (usage limit): quotes why, nothing merged, advice fits the cause" {
  slack DETECT_COUNT=1 RUN_URL=https://run has_changes=false \
    preflight_error='API Error: 400 You have reached your specified workspace API usage limits. You will regain access on 2026-11-01 at 00:00 UTC.'
  assert_output --partial "the Claude API check failed before any merge"
  assert_output --partial "regain access on 2026-11-01"
  assert_output --partial "*Not synced:* 1 detected release — nothing was merged"
  assert_output --partial "usage limit is reached: wait until the reset date"
  assert_output --partial "No *force* needed"
  refute_output --partial "could not complete"
}

@test "push failed but the bundle was saved: recoverable, never 'lost'" {
  slack "${BASE[@]}" TOKEN_OUTCOME=success PUSH_OUTCOME=failure PR_OUTCOME=skipped \
    BUNDLE_OUTCOME=success ARTIFACT_NAME=bsc-sync-agent-logs-attempt-1
  assert_output --partial "*saved* as \`sync.bundle\` in the \`bsc-sync-agent-logs-attempt-1\` artifact"
  assert_output --partial "git fetch sync.bundle bsc-sync/run-1-1:bsc-sync/run-1-1"
  refute_output --partial "lost"
}

@test "agent error after a merge whose push failed, bundle saved: saved, not lost" {
  slack DETECT_COUNT=2 FROM_TAG=v1.7.7 RUN_URL=https://run synced_tags=v1.7.8 last_committed=v1.7.8 \
    errored_tags=v1.8.1 agent_error=1 has_changes=true branch=bsc-sync/run-2-1 \
    TOKEN_OUTCOME=success PUSH_OUTCOME=failure PR_OUTCOME=skipped BUNDLE_OUTCOME=success
  assert_output --partial "*saved* as \`sync.bundle\`"
  assert_output --partial "git fetch sync.bundle bsc-sync/run-2-1:bsc-sync/run-2-1"
  refute_output --partial "lost"
}

@test "a cost threshold that is not a plain number is ignored, not read as 0" {
  slack "${BASE[@]}" PUSH_OUTCOME=success PR_OUTCOME=success pr_url=https://pr/1 \
    agent_cost_usd=5.0000 agent_calls=1 COST_WARN_USD='$100'
  refute_output --partial "Expensive run"
}

@test "no routine cost line: a normal run's cost is in the run summary, not Slack" {
  slack "${BASE[@]}" PUSH_OUTCOME=success PR_OUTCOME=success pr_url=https://pr/1 agent_cost_usd=12.3400 agent_calls=3
  refute_output --partial "Agent cost"
  refute_output --partial "12.3400"
  refute_output --partial ":moneybag:"
}

@test "agent cost above the warning threshold: Expensive run alert, with the run summary link" {
  slack "${BASE[@]}" PUSH_OUTCOME=success PR_OUTCOME=success pr_url=https://pr/1 \
    agent_cost_usd=150.0000 agent_calls=4 COST_WARN_USD=100
  assert_output --partial 'Expensive run:* $150.0000 over 4 agent calls, above the $100 warning threshold'
  assert_output --partial "<https://run|the run summary>"
}

@test "no agent call: no cost line" {
  slack DETECT_COUNT=0 MAJOR_COUNT=0 agent_calls=0
  refute_output --partial "Agent cost"
}

@test "handoff missing: claims nothing, links the PR if there is one" {
  slack DETECT_COUNT=1 RUN_URL=https://run HANDOFF_MISSING=true pr_url=https://pr/7
  assert_output --partial "results unavailable"
  assert_output --partial "<https://pr/7|draft PR>"
  refute_output --partial "ready for review"
  refute_output --partial "could not complete"
}

@test "state commit failed: names it, nothing delivered" {
  slack "${BASE[@]}" STATE_OUTCOME=failure BUNDLE_OUTCOME=success
  assert_output --partial "merged but NOT delivered"
  assert_output --partial "committing the sync state (last-synced-tag)"
  refute_output --partial "ready for review"
}

@test "some calls reported no cost: Cost unclear alert, even with no threshold set" {
  slack "${BASE[@]}" PUSH_OUTCOME=success PR_OUTCOME=success pr_url=https://pr/1 \
    agent_cost_usd=12.0000 agent_calls=3 agent_cost_unknown_calls=1
  assert_output --partial 'Cost unclear:* agent cost at least $12.0000 over 3 calls — 1 reported no cost'
}

@test "the only call reported no cost (the 60m timeout): unclear, never \$0" {
  slack "${AGENT_NOPR[@]}" agent_error_msg="agent timed out after 60m" agent_cost_usd=0.0000 agent_calls=1 agent_cost_unknown_calls=1
  assert_output --partial "Cost unclear:* agent cost unknown — the only call reported no cost"
  refute_output --partial '$0.0000'
}

@test "detect_count lost: '? releases', never a confident '0'" {
  local partial=("${PARTIAL[@]/DETECT_COUNT=2/DETECT_COUNT=}")
  slack "${partial[@]}"
  assert_output --partial "PARTIAL: 1 of ? releases in the draft PR"
  refute_output --partial "of 0 releases"
  slack DETECT_COUNT= FROM_TAG=v1.7.8 RUN_URL=https://run preflight_error="API Error: 401 invalid x-api-key"
  assert_output --partial "*Not synced:* the detected releases — nothing was merged"
  refute_output --partial "0 detected releases"
}

@test "under the warning threshold but with unknown cost: unclear, not expensive" {
  slack "${BASE[@]}" PUSH_OUTCOME=success PR_OUTCOME=success pr_url=https://pr/1 \
    agent_cost_usd=12.0000 agent_calls=3 agent_cost_unknown_calls=1 COST_WARN_USD=100
  assert_output --partial "Cost unclear:"
  refute_output --partial "Expensive run"
}

# --- Giorgi's review of #107 ----------------------------------------------------

@test "the size comes from the newest tag merged, not the last one processed" {
  # tags='v1.8.1 v1.7.9': v1.7.9 is processed last ("Already up to date").
  slack DETECT_COUNT=2 FROM_TAG=v1.7.8 RUN_URL=https://run synced_tags="v1.8.1 v1.7.9" last_committed=v1.7.9 \
    from_tag=v1.7.8 newest_synced=v1.8.1 bump_level=minor has_changes=true verify_status=pass \
    PUSH_OUTCOME=success PR_OUTCOME=success pr_url=https://pr/9
  assert_output --partial "new minor line* (v1.7 → v1.8)"
  refute_output --partial "patch"
}

@test "a re-run blocked by an open sync PR says so, and names the PR" {
  slack DETECT_COUNT=0 RERUN_BLOCKED_BY=https://github.com/o/r/pull/77
  assert_output --partial "skipped: a sync PR is still open"
  assert_output --partial "<https://github.com/o/r/pull/77|#77>"
  assert_output --partial "*force*"
  refute_output --partial "nothing to do"
}

# --- Giorgi's review of #108 ----------------------------------------------------

@test "stop_reason is escaped: no channel ping, no forged link" {
  slack "${PARTIAL[@]}" stop_reason='<!channel> see <https://evil.example|re-run here>'
  refute_output --partial "<!channel>"
  refute_output --partial "<https://evil.example|"
  assert_output --partial "&lt;!channel&gt;"
}

@test "deliver refused the branch: Slack names the safety check and why" {
  slack "${BASE[@]}" STATE_OUTCOME=success BUNDLE_OUTCOME=success \
    REFUSAL="the sync branch changes 1 file(s) under .github/workflows/ — refused"
  assert_output --partial "merged but NOT delivered"
  assert_output --partial "the safety check before the push (the sync branch changes 1 file(s) under .github/workflows/"
}

@test "run-sync died mid-run but a bundle was saved: the message says so" {
  slack DETECT_COUNT=2 RUN_URL=https://run has_changes= BUNDLE_OUTCOME=success ARTIFACT_NAME=bsc-sync-agent-logs-attempt-1
  assert_output --partial "could not complete"
  assert_output --partial "saved as \`sync.bundle\` in the \`bsc-sync-agent-logs-attempt-1\` artifact"
  assert_output --partial "half-done merge"
}

# --- COR-384: advice that matches the cause -------------------------------------

@test "agent timed out (run 39609744115): raise the timeout, not 'once the API is available'" {
  slack "${AGENT_NOPR[@]}" agent_error_msg="agent timed out after 60m"
  assert_output --partial "failed on v1.8.1: \`agent timed out after 60m\`"
  assert_output --partial "raise the \`BSC_SYNC_AGENT_TIMEOUT\` repo variable first. No sync PR is open"
  refute_output --partial "available again"
}

@test "out of credits: add credits, not 'wait for the reset date'" {
  slack "${AGENT_NOPR[@]}" agent_error_msg="Credit balance is too low to access the Anthropic API."
  assert_output --partial "add credits or fix billing in the Anthropic console first"
  refute_output --partial "reset date"
}

@test "auth error: fix the API key" {
  slack "${AGENT_NOPR[@]}" agent_error_msg="API Error: 401 invalid x-api-key"
  assert_output --partial "fix the \`ANTHROPIC_API_KEY\` secret first"
}

@test "model error: fix the model variable" {
  slack "${AGENT_NOPR[@]}" agent_error_msg="There's an issue with the selected model (x)."
  assert_output --partial "fix the \`BSC_SYNC_CLAUDE_MODEL\` repo variable first"
}

@test "temporary errors that outlasted the retries: try again later" {
  slack "${AGENT_NOPR[@]}" agent_error_msg="API Error: 529 Overloaded"
  assert_output --partial "The API was unavailable (temporary errors, or no answer): try again later."
}

@test "an error we don't recognise: check the agent log in the artifact" {
  slack "${AGENT_NOPR[@]}" agent_error_msg="something odd" ARTIFACT_NAME=bsc-sync-agent-logs-attempt-1
  assert_output --partial "Check the agent log in the \`bsc-sync-agent-logs-attempt-1\` artifact"
}

@test "partial PR after a timeout: the fix, then force, as separate sentences" {
  slack DETECT_COUNT=2 FROM_TAG=v1.7.7 RUN_URL=https://run synced_tags=v1.7.8 last_committed=v1.7.8 \
    errored_tags=v1.8.1 agent_error=1 agent_error_msg="agent timed out after 60m" has_changes=true \
    PUSH_OUTCOME=success PR_OUTCOME=success pr_url=https://pr/3
  assert_output --partial "repo variable first. Then re-run <https://run|the workflow run> with the *force* option"
}

@test "plurals: one release, one file" {
  slack DETECT_COUNT=1 FROM_TAG=v1.7.7 RUN_URL=https://run synced_tags=v1.7.8 last_committed=v1.7.8 \
    from_tag=v1.7.7 newest_synced=v1.7.8 bump_level=patch has_changes=true high=1 low=1 verify_status=pass \
    PUSH_OUTCOME=success PR_OUTCOME=success pr_url=https://pr/2
  assert_output --partial "1 new release ready for review"
  assert_output --partial "auto-resolved 1 file;"
  assert_output --partial "1 file flagged as low-confidence"
  assert_output --partial "bug-fix release — patch"
  refute_output --partial "(s)"
}
