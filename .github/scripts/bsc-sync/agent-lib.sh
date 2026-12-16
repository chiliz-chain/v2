#!/usr/bin/env bash
#
# agent-lib.sh — how the BSC sync scripts call the Claude Code CLI (COR-381,
# COR-384). Sourced by run-sync.sh, agent-preflight.sh, slack-text.sh and
# cost-summary.sh; not run directly.
#
# Every call goes through run_agent, which:
#   - bounds it with `timeout` (AGENT_TIMEOUT), so one stuck call is an agent
#     error for that tag instead of a job held for GitHub's 6-hour maximum;
#   - asks for --output-format stream-json, so the call's events arrive while
#     it runs: a heartbeat line goes to the job log every AGENT_HEARTBEAT (the
#     step used to be silent for up to an hour), and a call killed by the
#     timeout still leaves its token usage behind (with plain json it left
#     nothing, and was reported as "$0");
#   - records the call as one row of calls.tsv next to its log (see
#     record_call): cost-summary.sh turns that file into the run summary's cost
#     table and every total shown elsewhere, so the preflight, every retry and
#     a run that died part-way are all counted the same way;
#   - keeps a human-readable log (the agent's final message, or its narration so
#     far if it was killed, then stderr) at the path the job summary and the
#     artifact already publish.
# run_agent_retrying adds bounded retries for TRANSIENT failures only
# (overloaded, 5xx, network). A usage limit, auth or model error is never
# retried: it cannot recover within the run, and retrying burns time.
#
# Env:
#   CLAUDE_BIN           agent binary (default: claude)
#   AGENT_TIMEOUT        per-call limit, `timeout` syntax: 90, 30s, 120m, 2h
#                        (default: 120m; the workflow reads the repo variable
#                        BSC_SYNC_AGENT_TIMEOUT). Anything else falls back to
#                        the default, with a warning.
#   AGENT_HEARTBEAT      how often a running call logs a progress line, same
#                        syntax (default: 5m)
#   AGENT_MAX_ATTEMPTS   attempts per call, transient failures only (default: 3)
#   AGENT_RETRY_DELAY    seconds between attempts (default: 60)
#   AGENT_MAX_BUDGET_USD optional per-call spending cap (--max-budget-usd)
#   RUN_DEADLINE         optional epoch seconds the caller must finish by (the
#                        step's own limit, minus a margin). No call or retry is
#                        started that could not complete before it.
#
# State left for the caller after each call:
#   AGENT_RC        exit status (124 = timed out, including a call that had to
#                   be SIGKILLed after ignoring the timeout's SIGTERM)
#   AGENT_ERROR     one-line error message, empty on success

# A caller with its own limit (the preflight: 3m) sets both before sourcing,
# so a malformed value falls back to ITS default and the warning names ITS
# variable — not 120m and AGENT_TIMEOUT.
AGENT_TIMEOUT_DEFAULT="${AGENT_TIMEOUT_DEFAULT:-120m}"
AGENT_TIMEOUT_NAME="${AGENT_TIMEOUT_NAME:-AGENT_TIMEOUT}"
CLAUDE_BIN="${CLAUDE_BIN:-claude}"
AGENT_TIMEOUT="${AGENT_TIMEOUT:-$AGENT_TIMEOUT_DEFAULT}"
AGENT_HEARTBEAT="${AGENT_HEARTBEAT:-5m}"
AGENT_MAX_ATTEMPTS="${AGENT_MAX_ATTEMPTS:-3}"
AGENT_RETRY_DELAY="${AGENT_RETRY_DELAY:-60}"
AGENT_RC=0
AGENT_ERROR=""

# valid_duration <value>: a positive `timeout`-style duration (90, 30s, 120m,
# 2h). Zero is refused: to `timeout` it means "no limit at all", and a zero
# heartbeat would log on every poll.
valid_duration() {
  case "$1" in ''|*[!0-9smh]*|*[smh]*[0-9smh]*|[smh]*) return 1 ;; esac
  case "${1%[smh]}" in *[1-9]*) return 0 ;; *) return 1 ;; esac
}

# A repo variable is free text: a typo ("2 hours", "90min") would make every
# `timeout` call fail and read like an agent error. Validate once, here.
if ! valid_duration "$AGENT_TIMEOUT"; then
  printf '::warning::%s=%s is not a positive duration like 90, 30s, 120m or 2h — using %s\n' \
    "$AGENT_TIMEOUT_NAME" "$AGENT_TIMEOUT" "$AGENT_TIMEOUT_DEFAULT" >&2
  AGENT_TIMEOUT="$AGENT_TIMEOUT_DEFAULT"
fi
valid_duration "$AGENT_HEARTBEAT" || AGENT_HEARTBEAT=5m

# with_timeout <cmd...>: GNU timeout when available (CI); plain call otherwise
# (stock macOS has none — local runs just lose the bound). SIGTERM first, then
# SIGKILL a minute later: a CLI or child that ignores TERM must still end.
with_timeout() {
  if command -v timeout >/dev/null 2>&1; then
    timeout --kill-after=60s "$AGENT_TIMEOUT" "$@"
  else
    "$@"
  fi
}

# duration_seconds <30s|45m|2h|90>: `timeout`-style duration to seconds.
# 10#: read as decimal — bash arithmetic takes a leading zero as octal, so a
# repo variable of "08m" would otherwise abort with "value too great for base".
duration_seconds() {
  local d="$1"
  case "$d" in
    *s) echo $(( 10#${d%s} )) ;;
    *m) echo $(( 10#${d%m} * 60 )) ;;
    *h) echo $(( 10#${d%h} * 3600 )) ;;
    *)  echo $(( 10#$d )) ;;
  esac
}

# human_duration <seconds>: "47s", "12m 05s", "1h 02m".
human_duration() {
  local s="$1"
  if [ "$s" -lt 60 ]; then printf '%ds' "$s"
  elif [ "$s" -lt 3600 ]; then printf '%dm %02ds' $((s / 60)) $((s % 60))
  else printf '%dh %02dm' $((s / 3600)) $((s % 3600 / 60)); fi
}

# time_for_a_call: true when no RUN_DEADLINE is set, or when a full agent call
# (AGENT_TIMEOUT, plus <extra> seconds) still fits before it.
time_for_a_call() {
  [ -n "${RUN_DEADLINE:-}" ] || return 0
  local need; need=$(( $(duration_seconds "$AGENT_TIMEOUT") + ${1:-0} ))
  [ $(( $(date +%s) + need )) -le "$RUN_DEADLINE" ]
}

# agent_error_cause <message> [exit-code]: what went wrong, as one word —
#   timeout      our own per-call limit (AGENT_TIMEOUT) stopped the call
#   usage_limit  the Anthropic workspace's usage limit is reached (it resets
#                on a date the error gives)
#   billing      out of credits, or a billing problem: nothing resets it,
#                someone has to add credits or fix billing
#   auth         the API key was rejected
#   model        the configured model was rejected
#   transient    overloaded, rate-limited, 5xx, network
#   other        anything else
# It decides the Slack advice (slack-text.sh) and whether a retry is worth it
# (agent_error_kind). Works from the message alone, since Slack only has the
# message; our own timeout is recognised by its fixed wording.
agent_error_cause() {
  local msg rc="${2:-}"
  msg="$(printf '%s' "$1" | tr '[:upper:]' '[:lower:]')"
  if [ "$rc" = "124" ]; then echo timeout; return; fi
  case "$msg" in
    "agent timed out after "*)                                        echo timeout ;;
    *"usage limit"*)                                                  echo usage_limit ;;
    *"credit balance"*|*"billing"*)                                   echo billing ;;
    # permission_error is the API's error type; a bare "permission" would also
    # catch a filesystem "permission denied" and blame the API key for it.
    *"invalid x-api-key"*|*"authentication"*|*"permission_error"*|*" 401"*|*" 403"*) echo auth ;;
    *"selected model"*|*"unrecognized model"*|*"not_found"*)          echo model ;;
    *overloaded*|*" 429"*|*"rate limit"*|*" 500"*|*" 502"*|*" 503"*|*" 504"*|*" 529"*|\
    *"internal server error"*|*"timed out"*|*"timeout"*|*econnreset*|*"socket hang up"*|\
    *"network"*|*"connection"*)                                       echo transient ;;
    *)                                                                echo other ;;
  esac
}

# agent_error_kind <message> <exit-code>: prints "transient" or "fatal".
# Fatal is the default: an unknown failure is not worth an hour of retries,
# and neither is our own timeout (a retry would take just as long).
agent_error_kind() {
  if [ "$(agent_error_cause "$1" "${2:-}")" = transient ]; then echo transient; else echo fatal; fi
}

# stream_summary <stream-json file>: everything the caller needs from a call's
# event stream, as one compact JSON object:
#   events    how many lines parsed as JSON (0: not stream-json at all — a crash)
#   tools     tool calls made
#   in, out   tokens; "in" includes cache writes and reads (cost-summary.sh
#             labels it so)
#   result    the final message, or the agent's narration so far if it was killed
#   final     the result event's message only, null without one — what a
#             failure is diagnosed from (narration is not an error message)
#   is_error  the result event's flag
#   cost      total_cost_usd, or null when the call reported none
#   parse_error  true when jq itself failed: nothing above is known
# Read line by line (`inputs`, never slurped): a long call's stream is mostly
# tool results and can reach hundreds of MB, and this runs on every heartbeat.
# Lines that are not JSON are skipped (a call killed mid-write leaves a
# truncated last line). The `result` event has the call's real usage; without
# one (killed), usage is summed from the assistant messages seen so far — each
# message id counted once, at its last reported value, since the CLI repeats a
# message's event per content block.
stream_summary() {
  jq -R -n -c '
    def tokens: { i: ((.input_tokens // 0) + (.cache_creation_input_tokens // 0) + (.cache_read_input_tokens // 0)),
                  o: (.output_tokens // 0) };
    reduce (inputs | fromjson? | objects) as $e
      ({ events: 0, tools: {}, usage: {}, text: [], res: null };
       .events += 1
       | if $e.type == "assistant" then
           reduce ($e.message.content[]? | select(.type == "tool_use") | .id | strings) as $id (.; .tools[$id] = true)
           | (if ($e.message.usage | type) == "object"
              then .usage[($e.message.id // "" | tostring)] = ($e.message.usage | tokens) else . end)
           | .text += [ $e.message.content[]? | select(.type == "text") | .text ]
         elif $e.type == "result" then .res = $e
         else . end)
    | (if .res != null and (.res.usage | type) == "object" then (.res.usage | tokens)
       else { i: ([ .usage[].i ] | add // 0), o: ([ .usage[].o ] | add // 0) } end) as $t
    | { events, tools: (.tools | length), in: $t.i, out: $t.o,
        result: ((.res // {}).result // (.text | join("\n"))),
        final: ((.res // {}).result),
        is_error: ((.res // {}).is_error == true),
        cost: ((.res // {}).total_cost_usd | if type == "number" then . else null end),
        parse_error: false }
  ' "$1" 2>/dev/null \
  || echo '{"events":0,"tools":0,"in":0,"out":0,"result":"","final":null,"is_error":false,"cost":null,"parse_error":true}'
}

# stream_stats <stream-json file>: one line, "<tool-calls> <in-tokens> <out-tokens>".
stream_stats() {
  stream_summary "$1" | jq -r '"\(.tools) \(.in) \(.out)"'
}

# compact_stream <stream-json file>: shrink the kept stream in place. Tool
# results (whole files the agent read, test output) are most of its size and
# go into an artifact the deliver job downloads; the agent's own messages and
# tool inputs (what it ran, what it edited) are kept whole, each tool result
# is cut to its first 2000 characters, and lines that are not JSON are kept.
compact_stream() {
  local f="$1" tmp
  tmp="$f.tmp"
  if jq -R -c '. as $line | (fromjson? // $line)
    | if type == "object" and .type == "user" and (.message.content | type) == "array" then
        .message.content |= map(if .type == "tool_result" then
          .content |= (if type == "string" then . else tojson end | .[0:2000]) else . end)
      else . end
    | if type == "string" then . else tojson end' -r "$f" > "$tmp" 2>/dev/null; then
    mv "$tmp" "$f"
  else
    rm -f "$tmp"   # keep the stream as it was
  fi
}

# noun <n> <word> [plural-form]: the word alone, agreeing with n: "release", "releases".
noun() { if [ "$1" = 1 ]; then printf '%s' "$2"; else printf '%s' "${3:-${2}s}"; fi; }
# plural <n> <word> [plural-form]: "1 tool call", "3 tool calls".
plural() { printf '%s %s' "$1" "$(noun "$@")"; }

# cost_total <calls> <known-usd> <unknown-calls> [md]: the one wording of a
# run's agent cost, used by the run summary, the PR report, the Linear issue
# and Slack — so the lower-bound rule lives in one place. A call that
# reported no cost (stopped by the timeout, crashed) is never counted as $0:
#   "$1.2000 over 3 calls"
#   "at least $1.2000 over 3 calls — 1 reported no cost"
#   "unknown — the only call reported no cost"
#   "unknown — none of the 3 calls reported a cost"
# Prints nothing for 0 calls. Counts that are not plain numbers count as 0.
# With "md", the qualifier ("at least", "unknown") is bold.
cost_total() {
  local n="${1:-0}" known="${2:-0}" unknown="${3:-0}" b=""
  case "$n" in ''|*[!0-9]*) n=0 ;; esac
  case "$unknown" in ''|*[!0-9]*) unknown=0 ;; esac
  [ "${4:-}" = md ] && b="**"
  [ "$n" -gt 0 ] || return 0
  if [ "$unknown" -eq 0 ]; then
    printf '$%s over %s' "$known" "$(plural "$n" call)"
  elif [ "$unknown" -lt "$n" ]; then
    printf '%sat least%s $%s over %s — %s reported no cost' "$b" "$b" "$known" "$(plural "$n" call)" "$unknown"
  elif [ "$n" -eq 1 ]; then
    printf '%sunknown%s — the only call reported no cost' "$b" "$b"
  else
    printf '%sunknown%s — none of the %s calls reported a cost' "$b" "$b" "$n"
  fi
}

# calls_file <log-base>: the calls.tsv next to a call's logs.
calls_file() { printf '%s/calls.tsv' "$(dirname "$1")"; }

# record_call <log-base> <label> <attempt> <seconds> <cost|?> <tools> <in> <out> <outcome>
# One tab-separated row per call, header first. "?" is an unknown cost: a call
# that reported none (killed, crashed) may still have spent tokens, so totals
# built on this file are lower bounds whenever one appears.
record_call() {
  local file; file="$(calls_file "$1")"; shift
  [ -s "$file" ] || printf 'label\tattempt\tseconds\tcost_usd\ttool_calls\tin_tokens\tout_tokens\toutcome\n' > "$file"
  printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$@" >> "$file"
}

# run_agent <log-base> [extra CLI args...] < prompt
# Writes <log-base>.json (the raw event stream), <log-base>.log (readable) and
# a calls.tsv row. While the call runs, <dir>/calls.inflight names it, so a job
# killed mid-call still shows a call with unknown cost (cost-summary.sh).
run_agent() {
  local base="$1"; shift
  local out="$base.json" log="$base.log" err="$base.stderr" inflight
  local label attempt prompt start pid hb next t0 elapsed poll tools in_tok out_tok
  inflight="$(dirname "$base")/calls.inflight"
  label="$(basename "$base")"; label="${label#agent-}"
  attempt="${AGENT_ATTEMPT:-1}"
  prompt="$(cat)"
  local budget_args=()
  [ -n "${AGENT_MAX_BUDGET_USD:-}" ] && budget_args=(--max-budget-usd "$AGENT_MAX_BUDGET_USD")
  AGENT_RC=0
  start="$(date +%s)" t0=$SECONDS
  printf '%s\t%s\t%s\n' "$label" "$attempt" "$start" > "$inflight"

  # In the background, so this shell can log a heartbeat while it runs. The
  # prompt is redirected explicitly: a background job's stdin is /dev/null.
  # ${arr[@]+"${arr[@]}"}: empty-array expansion safe under `set -u` (bash 3.2).
  with_timeout "$CLAUDE_BIN" --print --output-format stream-json --verbose --dangerously-skip-permissions \
    ${budget_args[@]+"${budget_args[@]}"} "$@" >"$out" 2>"$err" <<<"$prompt" &
  pid=$!
  # $SECONDS, not `date`, and a 1 s poll once the call is past its first
  # seconds (short calls, the tests' fakes, still return promptly): this loop
  # runs for hours. Each pass also stamps the time into calls.inflight, with a
  # builtin printf (no fork), so a job killed mid-call leaves the time it was
  # last seen alive — cost-summary.sh then shows the call's real duration, not
  # "until whenever the summary was built".
  hb="$(duration_seconds "$AGENT_HEARTBEAT")"; next=$hb; poll=0.2
  while kill -0 "$pid" 2>/dev/null; do
    sleep "$poll"
    elapsed=$((SECONDS - t0))
    [ "$elapsed" -ge 2 ] && poll=1
    printf '%s\t%s\t%s\t%s\n' "$label" "$attempt" "$start" "$((start + elapsed))" > "$inflight"
    if [ "$elapsed" -ge "$next" ]; then
      read -r tools _ _ <<<"$(stream_stats "$out")"
      printf '[bsc-sync] %s: agent still working — %s, %s so far\n' \
        "$label" "$(human_duration "$elapsed")" "$(plural "$tools" "tool call")" >&2
      next=$((next + hb))
    fi
  done
  wait "$pid" || AGENT_RC=$?
  local seconds=$((SECONDS - t0))
  # Exit 137 = SIGKILL. When the timeout is what sent it (the CLI ignored the
  # TERM at the limit and got the KILL a minute later), it is still our
  # timeout — not an unexplained crash.
  if [ "$AGENT_RC" = "137" ] && command -v timeout >/dev/null 2>&1 \
     && [ "$seconds" -ge "$(duration_seconds "$AGENT_TIMEOUT")" ]; then
    AGENT_RC=124
  fi

  # One jq over the summary, shell-quoted (@sh) for eval: every field at once.
  local result final is_error cost events parse_error
  eval "$(stream_summary "$out" | jq -r '@sh "result=\(.result // "") final=\(.final // "") is_error=\(.is_error) cost=\(.cost // "") events=\(.events) parse_error=\(.parse_error) tools=\(.tools) in_tok=\(.in) out_tok=\(.out)"')"
  if [ "$parse_error" = true ]; then
    # jq itself failed (killed, out of memory): that says nothing about the
    # call. Don't mistake the stream for a crash's plain-text output, and
    # keep it whole for inspection.
    result="(could not parse the agent's event stream — see $(basename "$out") in the artifact)"
    final="" tools="?" in_tok="?" out_tok="?"
  elif [ "$events" = 0 ]; then
    result="$(head -n 2000 "$out")"   # not JSON at all (crash, old CLI)
    final="$result"
  else
    compact_stream "$out"
  fi
  # The CLI can exit 0 with is_error=true; treat that as the failure it is.
  [ "$AGENT_RC" = "0" ] && [ "$is_error" = "true" ] && AGENT_RC=1

  { printf '%s\n' "$result"; cat "$err"; } > "$log"
  AGENT_ERROR=""
  local outcome=ok
  if [ "$AGENT_RC" = "124" ]; then
    AGENT_ERROR="agent timed out after $AGENT_TIMEOUT"
    printf '%s\n' "$AGENT_ERROR" >> "$log"
    outcome="timed out"
  elif [ "$AGENT_RC" != "0" ]; then
    # First non-empty line of the final result (the CLI puts the API error
    # there), else of stderr. Never the narration of a call that died without
    # a result: "Resolving parlia.go…" would hide an ECONNRESET on stderr, and
    # the cause decides both the retry and the Slack advice. One line, no
    # control characters, 200 chars: it ends up in GITHUB_ENV and in Slack.
    AGENT_ERROR="$( { printf '%s\n' "$final"; cat "$err"; } | sed '/^[[:space:]]*$/d' | head -n 1 \
      | tr -d '[:cntrl:]' | cut -c1-200)"
    [ -n "$AGENT_ERROR" ] || AGENT_ERROR="agent exited with status $AGENT_RC"
    outcome="error: $(agent_error_cause "$AGENT_ERROR" "$AGENT_RC")"
  fi

  record_call "$base" "$label" "$attempt" "$seconds" "${cost:-?}" "$tools" "$in_tok" "$out_tok" "$outcome"
  rm -f "$inflight"
  return "$AGENT_RC"
}

# run_agent_retrying <log-base> <reset-cmd> [extra CLI args...] < prompt
# Call it with a redirection or here-string, never at the end of a pipe (the
# AGENT_* state would stay in the pipe's subshell).
# Retries transient failures up to AGENT_MAX_ATTEMPTS. <reset-cmd> (may be "")
# runs before each retry to restore the starting state — e.g. re-create the
# merge conflict an interrupted agent may have half-edited. Earlier attempts'
# logs, event streams and stderr are kept as <log-base>.try<N>.{log,json,stderr}.
run_agent_retrying() {
  local base="$1" reset="$2"; shift 2
  local prompt attempt=1 kind rc
  prompt="$(cat)"
  while :; do
    # A here-string, not a pipe: a piped function runs in a subshell and its
    # AGENT_* state (error, exit status) would be lost.
    rc=0
    AGENT_ATTEMPT="$attempt" run_agent "$base" "$@" <<<"$prompt" || rc=$?
    [ "$rc" -eq 0 ] && return 0
    kind="$(agent_error_kind "$AGENT_ERROR" "$AGENT_RC")"
    if [ "$kind" != "transient" ] || [ "$attempt" -ge "$AGENT_MAX_ATTEMPTS" ]; then
      return "$AGENT_RC"
    fi
    if ! time_for_a_call "$AGENT_RETRY_DELAY"; then
      printf '[bsc-sync] transient agent failure (%s), but no time left for a retry before the step limit\n' \
        "$AGENT_ERROR" >&2
      return "$AGENT_RC"
    fi
    printf '[bsc-sync] transient agent failure (%s), attempt %d/%d — retrying in %ss\n' \
      "$AGENT_ERROR" "$attempt" "$AGENT_MAX_ATTEMPTS" "$AGENT_RETRY_DELAY" >&2
    # The event stream and stderr too: they are the only record of a crashed
    # attempt's tool calls and token use, and the next attempt overwrites them.
    local ext
    for ext in log json stderr; do
      mv "$base.$ext" "$base.try$attempt.$ext" 2>/dev/null || true
    done
    # A reset that fails must not be followed by a retry on whatever state it
    # left (set -e does not apply here: callers test this function's status).
    if [ -n "$reset" ] && ! eval "$reset"; then
      printf '[bsc-sync] could not restore the starting state for a retry — giving up\n' >&2
      return "$AGENT_RC"
    fi
    sleep "$AGENT_RETRY_DELAY"
    # Again, now: the reset (a re-merge) and the pause took time of their own,
    # and the next call must still fit before the deadline.
    if ! time_for_a_call; then
      printf '[bsc-sync] no time left for the retry after the reset and pause — giving up\n' >&2
      return "$AGENT_RC"
    fi
    attempt=$((attempt + 1))
  done
}
