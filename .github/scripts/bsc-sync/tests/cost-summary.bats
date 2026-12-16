#!/usr/bin/env bats
# cost-summary.sh: every cost figure the sync shows, from calls.tsv.

setup() {
  load common
  DIR="$BATS_TEST_TMPDIR/agent"; mkdir -p "$DIR"
}

calls() {
  { printf 'label\tattempt\tseconds\tcost_usd\ttool_calls\tin_tokens\tout_tokens\toutcome\n'
    printf '%s\n' "$@"; } > "$DIR/calls.tsv"
}
summary() { run "$SCRIPTS/cost-summary.sh" "$@"; assert_success; }

@test "no agent call: nothing at all" {
  summary --total "$DIR";    assert_output ""
  summary --markdown "$DIR"; assert_output ""
  summary --env "$DIR";      assert_output ""
}

@test "all known: a plain total" {
  calls "$(printf 'preflight\t1\t4\t0.0226\t0\t33216\t183\tok')" "$(printf 'v1.8.1\t1\t2994\t38.5100\t212\t2100000\t41000\tok')"
  summary --total "$DIR"; assert_output '$38.5326 over 2 calls'
  summary --env "$DIR"
  assert_line "agent_calls=2"; assert_line "agent_cost_usd=38.5326"; assert_line "agent_cost_unknown_calls=0"
}

@test "partly unknown: at least, and how many reported nothing" {
  calls "$(printf 'preflight\t1\t4\t0.0226\t0\t33216\t183\tok')" "$(printf 'v1.8.1\t1\t3600\t?\t230\t2400000\t52000\ttimed out')"
  summary --total "$DIR"; assert_output 'at least $0.0226 over 2 calls — 1 reported no cost'
}

@test "the only call unknown: unknown, never \$0" {
  calls "$(printf 'v1.8.1\t1\t3600\t?\t230\t2400000\t52000\ttimed out')"
  summary --total "$DIR"; assert_output 'unknown — the only call reported no cost'
}

@test "markdown: one row per call, durations, partial tokens marked, total, the caveat" {
  calls "$(printf 'preflight\t1\t4\t0.0226\t0\t33216\t183\tok')" "$(printf 'v1.8.1\t1\t3600\t?\t230\t2400000\t52000\ttimed out')"
  summary --markdown "$DIR"
  assert_line "## Agent cost"
  assert_line '| preflight | 1 | 4s | $0.0226 | 33.2k / 183 | 0 | ok |'
  assert_line '| v1.8.1 | 1 | 1h 00m | unknown | 2.4M / 52.0k (so far) | 230 | timed out |'
  assert_line '**Total:** at least $0.0226 over 2 calls — 1 reported no cost.'
  assert_output --partial "the real total is higher"
}

@test "a call still running when the job stopped is counted, as unknown" {
  calls "$(printf 'preflight\t1\t4\t0.0226\t0\t33216\t183\tok')"
  printf 'v1.8.1\t1\t%s\n' "$(( $(date +%s) - 125 ))" > "$DIR/calls.inflight"
  summary --env "$DIR"
  assert_line "agent_calls=2"; assert_line "agent_cost_unknown_calls=1"
  summary --markdown "$DIR"
  assert_output --partial "| v1.8.1 | 1 | 2m 0"
  assert_output --partial "still running when the job stopped |"
}

@test "a stopped call's duration runs to when it was last seen alive, not to now" {
  now="$(date +%s)"
  printf 'v1.8.1\t1\t%s\t%s\n' "$(( now - 7800 ))" "$(( now - 600 ))" > "$DIR/calls.inflight"
  summary --markdown "$DIR"
  # 7200 s, shown like the heartbeat shows it (agent-lib human_duration).
  assert_output --partial "| v1.8.1 | 1 | 2h 00m |"
}

@test "bad usage is an error" {
  run "$SCRIPTS/cost-summary.sh" --nope "$DIR"
  assert_failure 2
}
