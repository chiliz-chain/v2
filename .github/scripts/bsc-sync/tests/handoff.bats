#!/usr/bin/env bats
# shellcheck disable=SC2016 # literal $(...) in injection attempts is the point
# handoff.sh: the sync job's results cross into the token-holding deliver job
# as data only. Anything else in the file must be dropped.

setup() {
  load common
  F="$BATS_TEST_TMPDIR/handoff.env"
}

load_handoff() { run --separate-stderr "$SCRIPTS/handoff.sh" load "$F"; assert_success; }

@test "write then load round-trips a real run's values" {
  env -i PATH="$PATH" branch=bsc-sync/run-39211396554-1 last_committed=v1.8.1 synced_tags="v1.7.8 v1.8.1" \
    has_changes=true incomplete=false high=18 low=5 verify_status=pass new_version=2.10.10 \
    agent_cost_usd=41.2500 agent_calls=3 stop_reason="" \
    "$SCRIPTS/handoff.sh" write "$F"
  load_handoff
  assert_line "branch=bsc-sync/run-39211396554-1"
  assert_line "synced_tags=v1.7.8 v1.8.1"
  assert_line "verify_status=pass"
  assert_line "agent_cost_usd=41.2500"
  assert_line "new_version=2.10.10"
}


@test "load: keys outside the allowlist are dropped (no BASH_ENV, LD_PRELOAD, PATH)" {
  printf '%s\n' 'BASH_ENV=/tmp/evil.sh' 'LD_PRELOAD=/tmp/evil.so' 'PATH=/tmp' 'pr_url=https://evil' \
    'branch=bsc-sync/run-1-1' > "$F"
  load_handoff
  assert_output "branch=bsc-sync/run-1-1"
  # Not assert_stderr: it needs bats-assert 2.2, and CI's bats-action installs 2.1.
  run printf '%s\n' "$stderr"
  assert_output --partial "ignoring unexpected key 'BASH_ENV'"
}

@test "load: values that fail their check are dropped" {
  printf '%s\n' 'branch=develop' 'branch=bsc-sync/run-1-1; curl evil' 'synced_tags=v1.8.1 $(id)' \
    'verify_status=pass; rm -rf /' 'high=12abc' 'agent_cost_usd=1e9' 'new_version=2.10' > "$F"
  load_handoff
  assert_output ""
}

@test "load: free text with a control character is dropped, plain text kept" {
  printf 'stop_reason=v1.8.1 has 3 conflicted file(s) and no agent\nagent_error_msg=bad\001text\n' > "$F"
  load_handoff
  assert_output "stop_reason=v1.8.1 has 3 conflicted file(s) and no agent"
}

@test "load: an over-long free-text value is dropped" {
  printf 'stop_reason=%s\n' "$(printf 'x%.0s' $(seq 1 301))" > "$F"
  load_handoff
  assert_output ""
}

@test "load: a missing file loads nothing, without failing" {
  load_handoff
  assert_output ""
}

@test "load: a key built to break out into sed (GNU sed's e command) runs nothing" {
  cd "$BATS_TEST_TMPDIR" || return 1
  printf '%s\n' 'x/;e touch PWNED;s/=1' 'branch=bsc-sync/run-1-1' > "$F"
  load_handoff
  assert_output "branch=bsc-sync/run-1-1"
  assert [ ! -e "$BATS_TEST_TMPDIR/PWNED" ]
}

@test "load: a rejected key cannot inject a runner command into the log" {
  printf 'x\r::stop-commands::pause=1\n' > "$F"
  load_handoff
  assert_output ""
  [[ "$stderr" != *$'\r'* ]]
  [[ "$stderr" == *"ignoring unexpected key 'x???stop-commands??pause'"* ]]
}


@test "the run's size crosses the handoff, and only as a known level" {
  printf '%s\n' 'bump_level=minor' 'from_tag=v1.7.8' 'newest_synced=v1.8.1' 'bump_level=huge' > "$F"
  load_handoff
  assert_output "$(printf '%s\n' 'bump_level=minor' 'from_tag=v1.7.8' 'newest_synced=v1.8.1')"
}

# --- cost totals (COR-384): from calls.tsv when run-sync.sh wrote none ---------

calls() { # calls <row>...: a calls.tsv in $BATS_TEST_TMPDIR/agent
  mkdir -p "$BATS_TEST_TMPDIR/agent"
  { printf 'label\tattempt\tseconds\tcost_usd\ttool_calls\tin_tokens\tout_tokens\toutcome\n'
    printf '%s\n' "$@"; } > "$BATS_TEST_TMPDIR/agent/calls.tsv"
}

@test "write: run-sync.sh's own totals are used as they are" {
  calls "$(printf 'preflight\t1\t3\t0.02\t0\t10\t1\tok')"
  env -i PATH="$PATH" AGENT_REPORT_DIR="$BATS_TEST_TMPDIR/agent" agent_calls=4 agent_cost_usd=41.2600 \
    agent_cost_unknown_calls=0 "$SCRIPTS/handoff.sh" write "$F"
  load_handoff
  assert_line "agent_cost_usd=41.2600"
  assert_line "agent_calls=4"
}

@test "write: a failed preflight's cost comes from calls.tsv" {
  calls "$(printf 'preflight\t1\t3\t0.02\t0\t10\t1\terror: usage_limit')"
  env -i PATH="$PATH" AGENT_REPORT_DIR="$BATS_TEST_TMPDIR/agent" preflight_error="usage limits" \
    "$SCRIPTS/handoff.sh" write "$F"
  load_handoff
  assert_line "agent_cost_usd=0.0200"
  assert_line "agent_calls=1"
  assert_line "agent_cost_unknown_calls=0"
}

@test "write: run-sync.sh died part-way — every call made counts, the running one as unknown" {
  # The preflight passed, a conflict call finished, and the job stopped while
  # the next call was running: not the preflight's cents, not $0.
  calls "$(printf 'preflight\t1\t3\t0.02\t0\t10\t1\tok')" "$(printf 'v1.8.0\t1\t2900\t38.50\t200\t2000000\t40000\tok')"
  printf 'v1.8.1\t1\t%s\n' "$(date +%s)" > "$BATS_TEST_TMPDIR/agent/calls.inflight"
  env -i PATH="$PATH" AGENT_REPORT_DIR="$BATS_TEST_TMPDIR/agent" "$SCRIPTS/handoff.sh" write "$F"
  load_handoff
  assert_line "agent_cost_usd=38.5200"
  assert_line "agent_calls=3"
  assert_line "agent_cost_unknown_calls=1"
}

@test "write: no agent call at all — no cost figures" {
  env -i PATH="$PATH" AGENT_REPORT_DIR="$BATS_TEST_TMPDIR/agent" "$SCRIPTS/handoff.sh" write "$F"
  load_handoff
  assert_line "agent_calls="
  assert_line "agent_cost_usd="
}
