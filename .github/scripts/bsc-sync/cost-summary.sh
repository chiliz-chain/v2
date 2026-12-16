#!/usr/bin/env bash
#
# cost-summary.sh — what the agent calls of a sync run cost (COR-384).
#
# Usage: cost-summary.sh --env      <agent-report-dir>
#        cost-summary.sh --total    <agent-report-dir>
#        cost-summary.sh --markdown <agent-report-dir> [run-url]
#
# Reads <dir>/calls.tsv, one row per agent call written by agent-lib.sh
# (preflight, each conflict-resolution attempt, the release-impact report), and
# <dir>/calls.inflight, present only when a call was still running when the job
# stopped. Every cost total shown anywhere comes from here, so the preflight,
# the retries and a run that died part-way are all counted the same way.
#
#   --env       key=value lines for run-sync.sh's outputs and the handoff:
#               agent_calls, agent_cost_usd (sum of the known costs) and
#               agent_cost_unknown_calls (calls that reported no cost)
#   --total     one line: "$X over N calls", "at least $X over N calls — K
#               reported no cost", or "unknown — none of the N calls reported
#               a cost" ("the only call" when there was one)
#   --markdown  the "Agent cost" section for the GitHub Actions run summary:
#               one row per call, then the total
#
# A call that reported no cost — killed by the timeout, crashed, or still
# running when the job was stopped — is NOT a cost of zero: it may have spent
# tokens. Totals are then lower bounds, and say so. Prints nothing (and exits
# 0) when no agent call was made.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=SCRIPTDIR/agent-lib.sh
# For cost_total and human_duration only: its AGENT_TIMEOUT warning was already given by the steps
# that call the agent, so it is not repeated from here.
. "$SCRIPT_DIR/agent-lib.sh" 2>/dev/null

mode="${1:-}" dir="${2:-}" run_url="${3:-}"
case "$mode" in --env|--total|--markdown) ;; *)
  echo "usage: cost-summary.sh --env|--total|--markdown <agent-report-dir> [run-url]" >&2; exit 2 ;;
esac
[ -n "$dir" ] || { echo "cost-summary.sh: missing <agent-report-dir>" >&2; exit 2; }

calls="$dir/calls.tsv" inflight="$dir/calls.inflight"
rows=""
[ -s "$calls" ] && rows="$(tail -n +2 "$calls")"
# A call that was still running when the job stopped: unknown cost, by name.
if [ -s "$inflight" ]; then
  IFS=$'\t' read -r i_label i_attempt i_start i_seen < "$inflight" || true
  # Until it was last seen running (agent-lib.sh stamps that every second),
  # not until now: this runs minutes after the job stopped, once per step.
  [[ "${i_seen:-}" =~ ^[0-9]+$ ]] || i_seen="$(date +%s)"
  i_secs=""
  [[ "${i_start:-}" =~ ^[0-9]+$ ]] && i_secs=$(( i_seen - i_start ))
  rows="${rows:+$rows
}${i_label:-?}	${i_attempt:-?}	${i_secs:-?}	?	?	?	?	still running when the job stopped"
fi
[ -n "$rows" ] || exit 0

# n, known cost sum, unknown count — in one pass.
read -r n known unknown <<<"$(printf '%s\n' "$rows" | awk -F'\t' '
  { n++; if ($4 == "?") u++; else k += $4 }
  END { printf "%d %.4f %d\n", n, k, u }')"

total_line() { cost_total "$n" "$known" "$unknown"; }

# 1234567 -> 1.2M, 45600 -> 45.6k
tokens() {
  awk -v t="$1" 'BEGIN { if (t !~ /^[0-9]+$/) { print "?"; exit }
    if (t >= 1000000) printf "%.1fM", t / 1000000
    else if (t >= 1000) printf "%.1fk", t / 1000
    else printf "%d", t }'
}

case "$mode" in
  --env)
    printf 'agent_calls=%s\nagent_cost_usd=%s\nagent_cost_unknown_calls=%s\n' "$n" "$known" "$unknown"
    ;;
  --total)
    total_line; echo
    ;;
  --markdown)
    echo "## Agent cost"
    echo
    # "In" counts cache writes and reads too — on a long call mostly cache
    # reads, billed at a fraction of the input price — so it is labelled as such
    # and is not a cost estimate.
    echo "| Call | Attempt | Duration | Cost | Tokens in (incl. cache) / out | Tool calls | Outcome |"
    echo "|------|---------|----------|------|-------------------------------|------------|---------|"
    printf '%s\n' "$rows" | while IFS=$'\t' read -r label attempt secs cost tools tin_r tout_r outcome; do
      dur="?"
      [[ "$secs" =~ ^[0-9]+$ ]] && dur="$(human_duration "$secs")"
      if [ "$cost" = "?" ]; then
        c="unknown"
        # Tokens seen before the call ended are a partial count, not the bill.
        tok="$(tokens "$tin_r") / $(tokens "$tout_r") (so far)"
        [ "$tin_r" = "?" ] && tok="?"
      else
        c="\$$(awk -v c="$cost" 'BEGIN { printf "%.4f", c }')"
        tok="$(tokens "$tin_r") / $(tokens "$tout_r")"
      fi
      printf '| %s | %s | %s | %s | %s | %s | %s |\n' "$label" "$attempt" "$dur" "$c" "$tok" "${tools:-?}" "$outcome"
    done
    echo
    echo "**Total:** $(total_line)."
    if [ "$unknown" -gt 0 ]; then
      echo
      echo "_A call with no reported cost (stopped by the timeout, crashed, or still running when the job stopped) may still have spent tokens: the real total is higher. The Anthropic console has the exact figure._"
    fi
    if [ -n "$run_url" ]; then
      echo
      echo "_Run: ${run_url}_"
    fi
    ;;
esac
