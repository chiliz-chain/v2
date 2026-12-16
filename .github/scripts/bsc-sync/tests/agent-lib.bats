#!/usr/bin/env bats
# agent-lib.sh: how agent calls are bounded, retried and costed.

setup() {
  load common
  make_fake_claude
  export CLAUDE_BIN="$FAKE_CLAUDE" AGENT_RETRY_DELAY=0 AGENT_MAX_ATTEMPTS=3
  # shellcheck source=SCRIPTDIR/../agent-lib.sh
  . "$SCRIPTS/agent-lib.sh"
  BASE="$BATS_TEST_TMPDIR/agent-v1.8.1"
}

# totals: the run totals cost-summary.sh derives from calls.tsv, as key=value.
totals() { "$SCRIPTS/cost-summary.sh" --env "$BATS_TEST_TMPDIR"; }
# row <n>: the n-th call recorded in calls.tsv (1 = first call).
row() { sed -n "$(( $1 + 1 ))p" "$BATS_TEST_TMPDIR/calls.tsv"; }

# --- classification ------------------------------------------------------------

kind() { run agent_error_kind "$1" "${2:-1}"; assert_success; }

@test "usage limit (the 2026-10-19 error) is fatal" {
  kind "API Error: 400 You have reached your specified workspace API usage limits. You will regain access on 2026-11-01 at 00:00 UTC."
  assert_output fatal
}
@test "auth errors are fatal"                  { kind "API Error: 401 invalid x-api-key"; assert_output fatal; }
@test "a bad model is fatal"                   { kind "There's an issue with the selected model (x)."; assert_output fatal; }
@test "overloaded is transient"                { kind "API Error: 529 Overloaded"; assert_output transient; }
@test "a 5xx is transient"                     { kind "API Error: 503 Service Unavailable"; assert_output transient; }
@test "a dropped connection is transient"      { kind "Error: socket hang up (ECONNRESET)"; assert_output transient; }
@test "our own timeout is fatal (retry would take as long)" { kind "anything" 124; assert_output fatal; }
@test "an unknown error is fatal by default"   { kind "something odd happened"; assert_output fatal; }

# --- run_agent -----------------------------------------------------------------

@test "success: readable log, cost and call counted, JSON output requested" {
  fake_answer 1 0 false 0.42 "Resolved 3 files."
  run_agent "$BASE" --model m <<<"prompt"
  assert_equal "$AGENT_RC" 0
  assert_equal "$AGENT_ERROR" ""
  run totals
  assert_line "agent_cost_usd=0.4200"
  assert_line "agent_calls=1"
  assert_equal "$(head -n 1 "$BASE.log")" "Resolved 3 files."
  run cat "$FAKE_DIR/1.args"
  assert_output --partial "--output-format stream-json --verbose"
  assert_output --partial "--model m"
}

@test "is_error=true with exit 0 is still a failure, error taken from the result" {
  fake_answer 1 0 true 0.01 "API Error: 400 You have reached your specified workspace API usage limits."
  run_agent "$BASE" <<<"prompt" || true
  assert_equal "$AGENT_RC" 1
  assert_equal "$AGENT_ERROR" "API Error: 400 You have reached your specified workspace API usage limits."
}

@test "output that is not JSON is kept, and its first line is the error" {
  printf 'Error: boom\nstack trace\n' > "$FAKE_DIR/1.out"; echo 2 > "$FAKE_DIR/1.rc"
  run_agent "$BASE" <<<"prompt" || true
  assert_equal "$AGENT_RC" 2
  assert_equal "$AGENT_ERROR" "Error: boom"
  run totals
  assert_line "agent_cost_unknown_calls=1"
}

@test "a per-call budget cap is passed through" {
  AGENT_MAX_BUDGET_USD=5 run_agent "$BASE" <<<"prompt"
  run cat "$FAKE_DIR/1.args"
  assert_output --partial "--max-budget-usd 5"
}

@test "a call that outlives AGENT_TIMEOUT is stopped and reported as timed out" {
  command -v timeout >/dev/null || skip "no GNU timeout here (stock macOS); CI has it"
  echo 'sleep 5' > "$FAKE_DIR/1.sh"
  AGENT_TIMEOUT=1 run_agent "$BASE" <<<"prompt" || true
  assert_equal "$AGENT_RC" 124
  assert_equal "$AGENT_ERROR" "agent timed out after 1"
}

# --- run_agent_retrying --------------------------------------------------------

@test "a transient failure is retried; costs add up; the failed attempt's log is kept" {
  fake_answer 1 1 true 0.10 "API Error: 529 Overloaded"
  fake_answer 2 0 false 1.50 "Resolved."
  run_agent_retrying "$BASE" "echo reset >> $BATS_TEST_TMPDIR/resets" <<<"prompt"
  assert_equal "$(fake_calls)" 2
  run totals
  assert_line "agent_cost_usd=1.6000"
  assert_line "agent_calls=2"
  # Each attempt is its own row, numbered.
  assert_equal "$(row 1 | cut -f1,2,4,8)" "$(printf 'v1.8.1\t1\t0.10\terror: transient')"
  assert_equal "$(row 2 | cut -f1,2,4,8)" "$(printf 'v1.8.1\t2\t1.50\tok')"
  assert_equal "$(cat "$BATS_TEST_TMPDIR/resets")" "reset"
  assert [ -f "$BASE.try1.log" ]
  assert_equal "$(head -n 1 "$BASE.log")" "Resolved."
  # The prompt reaches every attempt intact.
  assert_equal "$(cat "$FAKE_DIR/2.prompt")" "prompt"
}

@test "a usage limit is not retried" {
  fake_answer 1 1 true 0.01 "API Error: 400 You have reached your specified workspace API usage limits."
  run_agent_retrying "$BASE" "" <<<"prompt" || true
  assert_equal "$(fake_calls)" 1
  assert_equal "$AGENT_RC" 1
}

@test "transient failures stop after AGENT_MAX_ATTEMPTS" {
  for n in 1 2 3 4; do fake_answer "$n" 1 true 0 "API Error: 529 Overloaded"; done
  run_agent_retrying "$BASE" "" <<<"prompt" || true
  assert_equal "$(fake_calls)" 3
  assert_equal "$AGENT_ERROR" "API Error: 529 Overloaded"
}

# --- the run deadline ------------------------------------------------------------

@test "duration_seconds reads timeout-style durations" {
  assert_equal "$(duration_seconds 90)" 90
  assert_equal "$(duration_seconds 30s)" 30
  assert_equal "$(duration_seconds 45m)" 2700
  assert_equal "$(duration_seconds 2h)" 7200
}

@test "a leading zero is decimal, not octal: 08m is 8 minutes, and a call can start" {
  assert_equal "$(duration_seconds 08s)" 8
  assert_equal "$(duration_seconds 08m)" 480
  assert_equal "$(duration_seconds 09h)" 32400
  assert_equal "$(duration_seconds 010)" 10
  # The path Copilot found: AGENT_TIMEOUT=08m used to abort time_for_a_call.
  RUN_DEADLINE=$(( $(date +%s) + 3600 )) AGENT_TIMEOUT=08m run time_for_a_call
  assert_success
}

@test "no retry starts that could not finish before RUN_DEADLINE" {
  fake_answer 1 1 true 0 "API Error: 529 Overloaded"
  fake_answer 2 0 false 0 "Resolved."
  RUN_DEADLINE=$(( $(date +%s) + 10 )) AGENT_TIMEOUT=60m
  run_agent_retrying "$BASE" "" <<<"prompt" || true
  assert_equal "$(fake_calls)" 1
  assert_equal "$AGENT_ERROR" "API Error: 529 Overloaded"
}

@test "time_for_a_call: true without a deadline, false when a call would overrun it" {
  unset RUN_DEADLINE
  time_for_a_call
  RUN_DEADLINE=$(( $(date +%s) + 120 )) AGENT_TIMEOUT=1m
  time_for_a_call
  RUN_DEADLINE=$(( $(date +%s) + 30 ))
  run time_for_a_call
  assert_failure
}

@test "the deadline is checked again after the retry's reset and pause" {
  fake_answer 1 1 true 0 "API Error: 529 Overloaded"
  fake_answer 2 0 false 0 "Resolved."
  # Room for a call when the failure is classified, none once the (slow)
  # reset has run.
  RUN_DEADLINE=$(( $(date +%s) + 62 )) AGENT_TIMEOUT=1m
  run_agent_retrying "$BASE" "sleep 5" <<<"prompt" || true
  assert_equal "$(fake_calls)" 1
}

@test "a reset that fails stops the retries (no attempt on an unrestored tree)" {
  fake_answer 1 1 true 0 "API Error: 529 Overloaded"
  run_agent_retrying "$BASE" "false" <<<"prompt" || true
  assert_equal "$(fake_calls)" 1
  assert_equal "$AGENT_ERROR" "API Error: 529 Overloaded"
}

# --- calls that report no cost ---------------------------------------------------

@test "a JSON answer with a cost: known, not counted as unknown" {
  fake_answer 1 0 false 0.30 "done"
  run_agent "$BASE" <<<"prompt"
  run totals
  assert_line "agent_cost_unknown_calls=0"
}

@test "a JSON answer without total_cost_usd: counted as unknown, not as \$0" {
  printf '{"type":"result","is_error":false,"result":"done"}\n' > "$FAKE_DIR/1.out"
  run_agent "$BASE" <<<"prompt"
  run totals
  assert_line "agent_cost_unknown_calls=1"
  assert_equal "$(row 1 | cut -f4)" "?"
}

@test "a call that dies without JSON (crash, kill) is counted as unknown" {
  printf 'Killed\n' > "$FAKE_DIR/1.out"; echo 137 > "$FAKE_DIR/1.rc"
  run_agent "$BASE" <<<"prompt" || true
  run totals
  assert_line "agent_cost_unknown_calls=1"
}

@test "a call killed by the timeout is counted as unknown" {
  command -v timeout >/dev/null || skip "no GNU timeout here (stock macOS); CI has it"
  echo 'sleep 5' > "$FAKE_DIR/1.sh"
  AGENT_TIMEOUT=1 run_agent "$BASE" <<<"prompt" || true
  assert_equal "$AGENT_RC" 124
  run totals
  assert_line "agent_cost_unknown_calls=1"
  assert_equal "$(row 1 | cut -f8)" "timed out"
}

# --- COR-384 ---------------------------------------------------------------------

cause() { run agent_error_cause "$1" "${2:-}"; assert_success; }
@test "cause: our own timeout"               { cause "agent timed out after 60m"; assert_output timeout; }
@test "cause: exit 124 is a timeout"         { cause "anything" 124; assert_output timeout; }
@test "cause: usage limit"                   { cause "API Error: 400 You have reached your specified workspace API usage limits."; assert_output usage_limit; }
@test "cause: no credit is billing, not a usage limit (it does not reset)" {
  cause "Credit balance is too low to access the Anthropic API. Please go to Plans & Billing to upgrade or purchase credits."
  assert_output billing
  kind "Credit balance is too low"; assert_output fatal
}
@test "cause: auth"                          { cause "API Error: 401 invalid x-api-key"; assert_output auth; }
@test "cause: model"                         { cause "There's an issue with the selected model (x)."; assert_output model; }
@test "cause: an API-side timeout is transient, not ours" { cause "Request timed out"; assert_output transient; }
@test "cause: anything else"                 { cause "something odd"; assert_output other; }
@test "cause: a file permission error is not an API key problem" { cause "Error: EACCES: permission denied, open '/x'"; assert_output other; }
@test "cause: the API's permission_error is auth" {
  cause 'API Error: 403 {"type":"error","error":{"type":"permission_error"}}'
  assert_output auth
}

@test "AGENT_TIMEOUT from a repo variable: a malformed value falls back to 120m, with a warning" {
  run bash -c 'export AGENT_TIMEOUT="2 hours"; . "$1"; echo "$AGENT_TIMEOUT"' _ "$SCRIPTS/agent-lib.sh"
  assert_line --partial "::warning::AGENT_TIMEOUT=2 hours is not a positive duration"
  assert_line "120m"
  run bash -c 'export AGENT_TIMEOUT=150m; . "$1"; echo "$AGENT_TIMEOUT"' _ "$SCRIPTS/agent-lib.sh"
  assert_output "150m"
  run bash -c 'unset AGENT_TIMEOUT; . "$1"; echo "$AGENT_TIMEOUT"' _ "$SCRIPTS/agent-lib.sh"
  assert_output "120m"
}

@test "AGENT_TIMEOUT=0 is refused: to timeout(1) it means no limit at all" {
  for v in 0 0m 00s; do
    run bash -c 'export AGENT_TIMEOUT="$2"; . "$1"; echo "$AGENT_TIMEOUT"' _ "$SCRIPTS/agent-lib.sh" "$v"
    assert_line --partial "::warning::AGENT_TIMEOUT=$v is not a positive duration"
    assert_line "120m"
  done
}

# fake_timeout <exit-code> [sleep-seconds]: a `timeout` on PATH that plays a call
# stopped by the limit, so these paths run on macOS too (no GNU timeout there).
fake_timeout() {
  mkdir -p "$BATS_TEST_TMPDIR/tbin"
  printf '#!/usr/bin/env bash\nsleep %s\nexit %s\n' "${2:-0}" "$1" > "$BATS_TEST_TMPDIR/tbin/timeout"
  chmod +x "$BATS_TEST_TMPDIR/tbin/timeout"
  PATH="$BATS_TEST_TMPDIR/tbin:$PATH"
}

@test "SIGKILLed at the limit (exit 137, the CLI ignored TERM): still our timeout" {
  fake_timeout 137 1
  AGENT_TIMEOUT=1 run_agent "$BASE" <<<"prompt" || true
  assert_equal "$AGENT_RC" 124
  assert_equal "$AGENT_ERROR" "agent timed out after 1"
  assert_equal "$(row 1 | cut -f8)" "timed out"
}

@test "exit 137 well before the limit (OOM, outside kill): an error, not our timeout" {
  fake_timeout 137 0
  AGENT_TIMEOUT=60m run_agent "$BASE" <<<"prompt" || true
  assert_equal "$AGENT_RC" 137
  assert_equal "$(row 1 | cut -f8)" "error: other"
}

@test "the kept stream is compacted: tool results cut, the agent's own messages whole" {
  big="$(head -c 5000 /dev/zero | tr '\0' x)"
  jq -nc --arg big "$big" '{type: "user", message: {content: [{type: "tool_result", tool_use_id: "t1", content: $big}]}}' \
    > "$FAKE_DIR/1.out"
  jq -nc --arg big "$big" '{type: "assistant", message: {id: "m1", content: [{type: "text", text: $big}]}}' >> "$FAKE_DIR/1.out"
  printf '%s\n' '{"type":"result","is_error":false,"result":"done","total_cost_usd":0.01}' >> "$FAKE_DIR/1.out"
  run_agent "$BASE" <<<"prompt"
  assert_equal "$(sed -n 1p "$BASE.json" | jq -r '.message.content[0].content | length')" 2000
  assert_equal "$(sed -n 2p "$BASE.json" | jq -r '.message.content[0].text | length')" 5000
  assert_equal "$(row 1 | cut -f4)" "0.01"
}

@test "a long call logs a heartbeat with its elapsed time and tool calls so far" {
  # The fake streams one tool call, then keeps working for ~3 s.
  cat > "$FAKE_DIR/1.sh" <<'SH'
printf '%s\n' '{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use","id":"t1"}],"usage":{"input_tokens":100,"output_tokens":5}}}'
sleep 3
SH
  AGENT_HEARTBEAT=1 run --separate-stderr run_agent "$BASE" <<<"prompt"
  [[ "$stderr" == *"[bsc-sync] v1.8.1: agent still working — "*", 1 tool call so far"* ]]
}

@test "narration then a crash with a transient error on stderr: diagnosed from stderr, and retried" {
  # Call 1 narrates, then dies with no result event and ECONNRESET on stderr.
  printf '%s\n' '{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"Resolving parlia.go"}]}}' > "$FAKE_DIR/1.out"
  printf 'Error: read ECONNRESET\n' > "$FAKE_DIR/1.err"; echo 1 > "$FAKE_DIR/1.rc"
  run_agent_retrying "$BASE" "" <<<"prompt"
  assert_equal "$(fake_calls)" 2
  assert_equal "$(row 1 | cut -f8)" "error: transient"
  # The narration is still in the earlier attempt's readable log.
  run cat "$BASE.try1.log"
  assert_line "Resolving parlia.go"
  assert_line "Error: read ECONNRESET"
}

@test "a retry keeps the failed attempt's event stream and stderr, not only its log" {
  printf '%s\n' '{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use","id":"t1"}]}}' > "$FAKE_DIR/1.out"
  printf 'Error: read ECONNRESET\n' > "$FAKE_DIR/1.err"; echo 1 > "$FAKE_DIR/1.rc"
  run_agent_retrying "$BASE" "" <<<"prompt"
  for ext in log json stderr; do assert [ -s "$BASE.try1.$ext" ]; done
  run cat "$BASE.try1.stderr"
  assert_output "Error: read ECONNRESET"
  run cat "$BASE.try1.json"
  assert_output --partial '"tool_use"'
}

@test "the stream could not be parsed (jq failed): not mistaken for a crash, stream kept" {
  stream_summary() { echo '{"events":0,"tools":0,"in":0,"out":0,"result":"","final":null,"is_error":false,"cost":null,"parse_error":true}'; }
  printf '%s\n' '{"type":"result","is_error":false,"result":"done","total_cost_usd":0.01}' > "$FAKE_DIR/1.out"
  run_agent "$BASE" <<<"prompt"
  run cat "$BASE.log"
  assert_line --partial "could not parse the agent's event stream"
  refute_line '{"type":"result","is_error":false,"result":"done","total_cost_usd":0.01}'
  assert_equal "$(row 1 | cut -f4-7)" "$(printf '?\t?\t?\t?')"
}

@test "the stream is read line by line, not slurped: a summary of a long stream" {
  for i in $(seq 1 300); do
    printf '{"type":"assistant","message":{"id":"m%s","content":[{"type":"tool_use","id":"t%s"}],"usage":{"input_tokens":10,"output_tokens":1}}}\n' "$i" "$i"
  done > "$BATS_TEST_TMPDIR/s.json"
  run stream_stats "$BATS_TEST_TMPDIR/s.json"
  assert_output "300 3000 300"
  run grep -c -- '-s' <<<"$(declare -f stream_summary | grep 'jq ')"
  assert_output 0
}

@test "cost_total: one wording everywhere, and never \$0 for an unknown cost" {
  assert_equal "$(cost_total 3 1.2000 0)" '$1.2000 over 3 calls'
  assert_equal "$(cost_total 1 1.2000 0)" '$1.2000 over 1 call'
  assert_equal "$(cost_total 3 1.2000 1)" 'at least $1.2000 over 3 calls — 1 reported no cost'
  assert_equal "$(cost_total 1 0.0000 1)" 'unknown — the only call reported no cost'
  assert_equal "$(cost_total 3 0.0000 3)" 'unknown — none of the 3 calls reported a cost'
  assert_equal "$(cost_total 3 1.2000 1 md)" '**at least** $1.2000 over 3 calls — 1 reported no cost'
  assert_equal "$(cost_total 0 0 0)" ''
  assert_equal "$(cost_total x 0 0)" ''
}

@test "a killed call still leaves its token usage (from the stream), and an unknown cost" {
  command -v timeout >/dev/null || skip "no GNU timeout here (stock macOS); CI has it"
  cat > "$FAKE_DIR/1.sh" <<'SH'
printf '%s\n' '{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use","id":"t1"},{"type":"text","text":"Resolving parlia.go"}],"usage":{"input_tokens":1000,"cache_read_input_tokens":20000,"output_tokens":50}}}'
printf '%s\n' '{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use","id":"t1"}],"usage":{"input_tokens":1000,"cache_read_input_tokens":20000,"output_tokens":80}}}'
sleep 5
SH
  AGENT_TIMEOUT=1 run_agent "$BASE" <<<"prompt" || true
  assert_equal "$AGENT_RC" 124
  # label, cost, tool calls, tokens in/out, outcome — the repeated message counted once.
  assert_equal "$(row 1 | cut -f1,4,5,6,7,8)" "$(printf 'v1.8.1\t?\t1\t21000\t80\ttimed out')"
  # The readable log keeps what the agent had said so far.
  run cat "$BASE.log"
  assert_line "Resolving parlia.go"
}

@test "a call in progress is marked in calls.inflight, and the marker is gone after" {
  echo 'cat "$(dirname "$0")/../calls.inflight" > "$FAKE_DIR/seen" 2>/dev/null || true' > "$FAKE_DIR/1.sh"
  sed -i.bak 's#"$(dirname "$0")/../calls.inflight"#"'"$BATS_TEST_TMPDIR"'/calls.inflight"#' "$FAKE_DIR/1.sh"
  run_agent "$BASE" <<<"prompt"
  assert_equal "$(cut -f1,2 "$FAKE_DIR/seen")" "$(printf 'v1.8.1\t1')"
  assert [ ! -e "$BATS_TEST_TMPDIR/calls.inflight" ]
}
