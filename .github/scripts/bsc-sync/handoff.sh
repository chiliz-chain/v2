#!/usr/bin/env bash
#
# handoff.sh — pass the sync job's results to the jobs that push and report.
#
#   handoff.sh write <file>   from the environment, write the allowlisted keys
#   handoff.sh load  <file>   print the valid key=value lines (for GITHUB_ENV);
#                             drop, with a warning, any key that fails its check
#
# Why the push and the PR run in another job (COR-381): the sync job runs
# untrusted code — the agent with --dangerously-skip-permissions, and `go test`
# on freshly merged upstream code. Keeping the token out of .git/config is not
# enough inside one job: that code can also plant a git hook, rewrite
# .git/config (core.fsmonitor, …) or append BASH_ENV/LD_PRELOAD to
# $GITHUB_ENV, and the push step would run it with the token in its
# environment. So the sync job gets no token at all, and hands over only data:
# the merged branch as a bundle, the PR report, and this file.
#
# This file was written on that untrusted runner, so `load` treats it as data:
# a fixed set of keys, each checked against what it may contain, one line per
# key. Nothing in it can name another variable or span lines, so it cannot
# smuggle anything into the GITHUB_ENV of the job that holds the push token.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# key:type, one per line. Types are checked in valid().
KEYS='
branch:branch
last_committed:tag
synced_tags:tags
not_synced_tags:tags
errored_tags:tags
synced_count:count
incomplete:bool
has_changes:bool
agent_error:count
failed:count
high:count
low:count
unresolved:count
unverified:count
clean:count
skipped:count
agent_calls:count
agent_cost_unknown_calls:count
agent_cost_usd:money
verify_status:verify
bump_level:bump
from_tag:tag
newest_synced:tag
new_version:version
stop_reason:text
agent_error_msg:text
preflight_error:text
'

TAG_RE='v[0-9][0-9A-Za-z.+-]*'

# type_of <key>: the key's type from KEYS, or nothing. Plain string comparison
# only — the key comes from the untrusted file, so it must never reach a regex
# or a sed script (GNU sed's `e` command would run it as shell).
type_of() {
  local k t
  while IFS=: read -r k t; do
    [ -n "$k" ] && [ "$k" = "$1" ] && { printf '%s' "$t"; return 0; }
  done <<<"$KEYS"
  return 0   # unknown key: empty output, not a failure (set -e)
}

valid() { # valid <type> <value>
  local type="$1" v="$2"
  case "$type" in
    branch)  [[ "$v" =~ ^bsc-sync/run-[0-9]+-[0-9]+$ ]] || [ -z "$v" ] ;;
    tag)     [[ "$v" =~ ^($TAG_RE)?$ ]] ;;
    tags)    [[ "$v" =~ ^($TAG_RE( $TAG_RE)*)?$ ]] ;;
    count)   [[ "$v" =~ ^[0-9]{0,6}$ ]] ;;
    bool)    [[ "$v" =~ ^(true|false)?$ ]] ;;
    money)   [[ "$v" =~ ^([0-9]{1,7}(\.[0-9]{1,6})?)?$ ]] ;;
    verify)  [[ "$v" =~ ^(pass|fail|unverified)?$ ]] ;;
    bump)    [[ "$v" =~ ^(major|minor|patch|none|unknown)?$ ]] ;;
    version) [[ "$v" =~ ^([0-9]+\.[0-9]+\.[0-9]+)?$ ]] ;;
    # Free text: printable, one line, bounded. Shown in Slack and annotations.
    text)    [ "${#v}" -le 300 ] && ! [[ "$v" =~ [[:cntrl:]] ]] ;;
    *)       return 1 ;;
  esac
}

cmd="${1:-}"; file="${2:-}"
[ -n "$cmd" ] && [ -n "$file" ] || { echo "usage: handoff.sh write|load <file>" >&2; exit 2; }

case "$cmd" in
  write)
    : > "$file"
    # run-sync.sh writes the agent cost keys from calls.tsv. If it never did (a
    # failed preflight, or a run that died part-way), they come from calls.tsv
    # here: it holds every call that was made — including run-sync.sh's
    # completed ones, and one still running when the job stopped (as unknown
    # cost) — so the figure is right, or an honest lower bound. Read once.
    calls_env=""
    [ -n "${AGENT_REPORT_DIR:-}" ] && calls_env="$("$SCRIPT_DIR/cost-summary.sh" --env "$AGENT_REPORT_DIR" 2>/dev/null || true)"
    while IFS=: read -r key type; do
      [ -n "$key" ] || continue
      val="${!key:-}"
      case "$key" in
        agent_calls|agent_cost_usd|agent_cost_unknown_calls)
          [ -n "$val" ] || val="$(printf '%s\n' "$calls_env" | sed -n "s/^$key=//p")" ;;
      esac
      [ "$type" = text ] && val="$(printf '%s' "$val" | tr -d '[:cntrl:]' | cut -c1-300)"
      printf '%s=%s\n' "$key" "$val" >> "$file"
    done <<<"$KEYS"
    ;;
  load)
    [ -f "$file" ] || { echo "::warning::handoff file $file not found — nothing loaded" >&2; exit 0; }
    while IFS= read -r line || [ -n "$line" ]; do
      key="${line%%=*}"; val="${line#*=}"
      [ "$key" != "$line" ] || continue          # not key=value
      type=""
      [[ "$key" =~ ^[a-z_]{1,40}$ ]] && type="$(type_of "$key")"
      if [ -z "$type" ]; then
        # The rejected key is untrusted: printed raw, a carriage return in it
        # could start a runner command (::stop-commands::, …) of its own. Show
        # only a sanitised form.
        shown="$(printf '%s' "${key:0:40}" | tr -c 'A-Za-z0-9_.-' '?')"
        echo "::warning::handoff: ignoring unexpected key '$shown'" >&2
        continue
      fi
      if ! valid "$type" "$val"; then
        echo "::warning::handoff: ignoring '$key' — its value is not a valid $type" >&2
        continue
      fi
      printf '%s=%s\n' "$key" "$val"
    done < "$file"
    ;;
  *)
    echo "usage: handoff.sh write|load <file>" >&2; exit 2 ;;
esac
