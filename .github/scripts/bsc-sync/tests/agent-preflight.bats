#!/usr/bin/env bats
# agent-preflight.sh: the one-word API check before any merge.

setup() {
  load common
  make_fake_claude
  export CLAUDE_BIN="$FAKE_CLAUDE" AGENT_RETRY_DELAY=0 AGENT_REPORT_DIR="$BATS_TEST_TMPDIR/agent"
}

preflight() { run --separate-stderr "$SCRIPTS/agent-preflight.sh"; }

@test "a working API: ok, one cheap call with the configured model" {
  fake_answer 1 0 false 0.001 "OK"
  CLAUDE_MODEL=claude-x preflight
  assert_success
  assert_output ok
  assert_equal "$(fake_calls)" 1
  run cat "$FAKE_DIR/1.args"
  assert_output --partial "--model claude-x"
}

@test "a usage limit (the v1.8.1 retry): fails at once with the real error, no retry" {
  fake_answer 1 1 true 0 "API Error: 400 You have reached your specified workspace API usage limits. You will regain access on 2026-11-01 at 00:00 UTC."
  preflight
  assert_failure
  assert_output --partial "regain access on 2026-11-01"
  assert_equal "$(fake_calls)" 1
}

@test "a transient failure is retried before giving up" {
  fake_answer 1 1 true 0 "API Error: 529 Overloaded"
  fake_answer 2 0 false 0 "OK"
  preflight
  assert_success
  assert_equal "$(fake_calls)" 2
}

@test "its call is recorded in calls.tsv as 'preflight', so the run's totals include it" {
  fake_answer 1 1 true 0.02 "API Error: 400 usage limits"
  preflight
  assert_failure
  run "$SCRIPTS/cost-summary.sh" --env "$AGENT_REPORT_DIR"
  assert_line "agent_cost_usd=0.0200"
  assert_line "agent_calls=1"
  assert_equal "$(sed -n 2p "$AGENT_REPORT_DIR/calls.tsv" | cut -f1)" "preflight"
}

@test "a preflight that times out blames the API, not BSC_SYNC_AGENT_TIMEOUT" {
  mkdir -p "$BATS_TEST_TMPDIR/tbin"
  printf '#!/usr/bin/env bash\nexit 124\n' > "$BATS_TEST_TMPDIR/tbin/timeout"
  chmod +x "$BATS_TEST_TMPDIR/tbin/timeout"
  PATH="$BATS_TEST_TMPDIR/tbin:$PATH" preflight
  assert_failure
  assert_output "the Claude API did not answer a one-word request within 3m (connection or service problem)"
  # ... which Slack reads as an API problem ("try again later").
  . "$SCRIPTS/agent-lib.sh"
  assert_equal "$(agent_error_cause "$output")" transient
}

@test "a malformed PREFLIGHT_TIMEOUT falls back to 3m, not agent-lib's 120m, and is named" {
  mkdir -p "$BATS_TEST_TMPDIR/tbin"
  # A `timeout` that records the limit it was given, then runs the command.
  printf '#!/usr/bin/env bash\necho "$2" > "%s/limit"\nshift 2\nexec "$@"\n' "$BATS_TEST_TMPDIR" \
    > "$BATS_TEST_TMPDIR/tbin/timeout"
  chmod +x "$BATS_TEST_TMPDIR/tbin/timeout"
  fake_answer 1 0 false 0.001 "OK"
  PATH="$BATS_TEST_TMPDIR/tbin:$PATH" PREFLIGHT_TIMEOUT='3 min' preflight
  assert_success
  assert_equal "$(cat "$BATS_TEST_TMPDIR/limit")" 3m
  [[ "$stderr" == *"::warning::PREFLIGHT_TIMEOUT=3 min is not a positive duration"*"using 3m"* ]]
}
