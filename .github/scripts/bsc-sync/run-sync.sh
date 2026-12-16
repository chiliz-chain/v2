#!/usr/bin/env bash
#
# run-sync.sh — merge upstream BSC tags one by one, delegating conflict
# resolution to a headless Claude Code agent, and emit a report.
#
# Usage:
#   run-sync.sh <tag> [<tag> ...]
#
# The tags must be passed in ascending (merge) order — see detect-new-tags.sh.
# This script assumes it runs on a dedicated sync branch that the caller has
# already checked out; it commits each merge onto the current HEAD.
#
# Per tag the merge has three outcomes:
#   clean        -> committed automatically
#   conflicts    -> Claude agent resolves; merge is committed even if some
#                   files are left with raw markers (those surface in the PR)
#   unrecoverable -> merge aborted, remaining tags not attempted
#
# Outputs (paths overridable via env):
#   REPORT_MD         human-readable markdown report  (default: bsc-sync-report.md)
#   OUTPUTS_ENV       key=value summary for the workflow (default: bsc-sync.env)
#   AGENT_REPORT_DIR  per-tag agent logs & JSON reports (default: .bsc-sync-agent/)
#
# The defaults land in the repo root, where `git add -A` below would sweep them
# into a merge commit, so they are gitignored; CI points all three outside the
# checkout entirely (see the workflow's "Prepare scratch paths" step, COR-169).
#
# Agent invocation:
#   SKIP_AGENT=1     never call the agent; treat every conflict as 🔴 and stop
#   CLAUDE_BIN       agent binary (default: claude)
#   CLAUDE_MODEL     optional model override passed as --model
#   KEEP_AGENT_CALLS=1  keep the calls.tsv already in AGENT_REPORT_DIR (the
#                    workflow: it holds the preflight's row). Otherwise a run
#                    starts a fresh one, so a local re-run doesn't add up the
#                    last run's calls.
#   RUN_URL          optional link to the workflow run, for the report's
#                    pointer to the per-call cost breakdown
#   IMPACT_TIMEOUT   per-call limit for the release-impact report (default:
#                    30m). It has its own, short limit: checked against the
#                    full AGENT_TIMEOUT, a raised BSC_SYNC_AGENT_TIMEOUT made
#                    the report the first thing skipped for "no time left".
#   IMPACT_MODEL     optional model for the release-impact report only
#                    (defaults to CLAUDE_MODEL; the report needs less than
#                    conflict resolution does)
# If the agent binary is missing, behaviour is the same as SKIP_AGENT=1.
# Timeouts, transient-failure retries and cost accounting live in agent-lib.sh
# (AGENT_TIMEOUT, AGENT_MAX_ATTEMPTS, AGENT_RETRY_DELAY, AGENT_MAX_BUDGET_USD).
#
set -euo pipefail

REPO_ROOT="$(git rev-parse --show-toplevel)"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROMPT_TEMPLATE="$SCRIPT_DIR/resolve-prompt.md"
IMPACT_TEMPLATE="$SCRIPT_DIR/impact-prompt.md"

REPORT_MD="${REPORT_MD:-$REPO_ROOT/bsc-sync-report.md}"
OUTPUTS_ENV="${OUTPUTS_ENV:-$REPO_ROOT/bsc-sync.env}"
AGENT_REPORT_DIR="${AGENT_REPORT_DIR:-$REPO_ROOT/.bsc-sync-agent}"
CLAUDE_BIN="${CLAUDE_BIN:-claude}"
# shellcheck source=SCRIPTDIR/agent-lib.sh
. "$SCRIPT_DIR/agent-lib.sh"

[ "$#" -ge 1 ] || { echo "usage: run-sync.sh <tag> [<tag> ...]" >&2; exit 2; }
TAGS=("$@")

mkdir -p "$AGENT_REPORT_DIR"
IMPACT_TIMEOUT="${IMPACT_TIMEOUT:-30m}"
if ! valid_duration "$IMPACT_TIMEOUT"; then
  echo "::warning::IMPACT_TIMEOUT=$IMPACT_TIMEOUT is not a positive duration like 90, 30s or 30m — using 30m" >&2
  IMPACT_TIMEOUT=30m
fi
[ "${KEEP_AGENT_CALLS:-}" = 1 ] || rm -f "$AGENT_REPORT_DIR/calls.tsv" "$AGENT_REPORT_DIR/calls.inflight"

# --- counters & report state ------------------------------------------------
n_clean=0; n_high=0; n_low=0; n_unresolved=0; n_skipped=0; n_failed=0
n_agent_error=0           # tags where the agent failed to run (API error, etc.)
n_unverified=0            # tags committed but with no machine-readable agent report
n_no_agent=0              # tags with conflicts that stopped the run: no agent to resolve them
stop_reason=""            # why the run stopped before the last tag (single line, for Slack/gate)
agent_hard_error=false    # a runtime agent failure occurred (fatal for the run)
declare -a ROWS=()        # markdown table rows
declare -a NOTES=()       # free-form notes for the PR body
synced_tags=()            # tags actually committed (clean or resolved)
errored_tags=()           # tags the agent failed to resolve at runtime
agent_error_msg=""        # last line of the first failing agent log (for Slack)
last_committed=""
base_commit="$(git rev-parse HEAD)"   # our tree before any merge (for the impact report)
# The last-synced tag before this run: what the run's size is measured from.
from_tag="${FROM_TAG:-$(tr -d '[:space:]' < "$REPO_ROOT/.github/bsc-sync/last-synced-tag" 2>/dev/null || true)}"

log()  { printf '\033[0;36m[bsc-sync]\033[0m %s\n' "$*" >&2; }
warn() { printf '\033[0;33m[bsc-sync]\033[0m %s\n' "$*" >&2; }

agent_available() {
  [ -z "${SKIP_AGENT:-}" ] && command -v "$CLAUDE_BIN" >/dev/null 2>&1
}

# Build the per-tag prompt by substituting the conflicted file list and paths
# into the template.
build_prompt() {
  local tag="$1" report_path="$2" files="$3"
  local tpl; tpl="$(cat "$PROMPT_TEMPLATE")"
  tpl="${tpl//'{{TAG}}'/$tag}"
  tpl="${tpl//'{{REPORT_PATH}}'/$report_path}"
  tpl="${tpl//'{{FILES}}'/$files}"
  printf '%s' "$tpl"
}

# Files still carrying conflict markers (i.e. 🔴 left for humans).
files_with_markers() {
  git -c core.quotepath=false diff --name-only --diff-filter=U 2>/dev/null
  # also catch markers committed into otherwise-staged files
  git grep -lE '^(<{7}|={7}|>{7})( |$)' -- . 2>/dev/null || true
}

# Undo everything since the current tag's merge started, whatever state an
# interrupted agent left: a merge in progress, half-edited or staged files, new
# files, even a commit of its own. `git merge --abort` alone handles only the
# first; if the agent had committed, there is nothing to abort and the tree
# would keep its partial work.
# Safe only because the run refuses to start on a checkout with local changes
# (see the check before the main loop): everything this removes was created by
# the run itself.
#
# If the checkout cannot be restored (an index.lock left by a killed agent, a
# broken worktree), nothing after this point can be trusted: a retry would work
# on the half-done tree, and a later commit could carry the agent's partial
# work into the PR. So it is fatal — the run exits, and nothing is delivered.
# These run inside `if ! invoke_agent`, where set -e does not apply, hence the
# explicit checks.
reset_to_pre_merge() {
  git merge --abort 2>/dev/null || true
  if ! git reset -q --hard "$pre_merge_head" || ! git clean -fdq; then
    # (git clean: untracked, not ignored — the scratch dir and build output stay)
    echo "run-sync.sh: FATAL: could not restore the checkout to $pre_merge_head — stopping; nothing from this run is safe to deliver" >&2
    exit 3
  fi
}

# Before retrying a transient agent failure: back to <tag>'s pristine conflict
# state, then merge it again (deterministic: the same conflicts come back).
remerge_tag() {
  local tag="$1"
  reset_to_pre_merge
  rm -f "$AGENT_REPORT_DIR/report-$tag.json"
  # Expected to stop on conflicts (non-zero): what matters is that the same
  # conflict state is back, or the retry would resolve something else.
  git merge --no-ff --no-edit "$tag" >/dev/null 2>>"$AGENT_REPORT_DIR/merge-$tag.err" || true
  if [ -z "$(git ls-files --unmerged)" ]; then
    echo "run-sync.sh: FATAL: re-merging $tag for a retry did not recreate its conflicts — stopping" >&2
    exit 3
  fi
}

invoke_agent() {
  local tag="$1" report_path="$2"
  local conflicted; conflicted="$(git diff --name-only --diff-filter=U | sed 's/^/- /')"
  local prompt; prompt="$(build_prompt "$tag" "$report_path" "$conflicted")"
  local model_args=(); [ -n "${CLAUDE_MODEL:-}" ] && model_args=(--model "$CLAUDE_MODEL")
  log "Invoking agent ($CLAUDE_BIN) to resolve $(printf '%s' "$conflicted" | grep -c . ) file(s)..."
  # ${arr[@]+"${arr[@]}"} keeps empty-array expansion safe under `set -u` (bash 3.2).
  run_agent_retrying "$AGENT_REPORT_DIR/agent-$tag" "remerge_tag $(printf '%q' "$tag")" \
    ${model_args[@]+"${model_args[@]}"} <<<"$prompt"
}

# Build the release-impact prompt: base ref, synced tags, output path.
build_impact_prompt() {
  local base="$1" tags="$2" impact_path="$3"
  local tpl; tpl="$(cat "$IMPACT_TEMPLATE")"
  tpl="${tpl//'{{BASE}}'/$base}"
  tpl="${tpl//'{{TAGS}}'/$tags}"
  tpl="${tpl//'{{IMPACT_PATH}}'/$impact_path}"
  printf '%s' "$tpl"
}

# The release-impact report is one short pass: it runs, and is checked against
# the deadline, with its own limit (IMPACT_TIMEOUT), not the conflict calls'.
# `local` is dynamic in bash, so agent-lib.sh sees it for this call and its
# retries.
invoke_impact_agent() {
  local base="$1" tags="$2" impact_path="$3"
  local AGENT_TIMEOUT="$IMPACT_TIMEOUT"
  local prompt; prompt="$(build_impact_prompt "$base" "$tags" "$impact_path")"
  local model="${IMPACT_MODEL:-${CLAUDE_MODEL:-}}"
  local model_args=(); [ -n "$model" ] && model_args=(--model "$model")
  log "Invoking agent ($CLAUDE_BIN) to write the release-impact report..."
  run_agent_retrying "$AGENT_REPORT_DIR/impact" "" ${model_args[@]+"${model_args[@]}"} <<<"$prompt"
}

# --- refuse a checkout with local changes ----------------------------------
# Every merge is committed with `git add -A`, and a failed agent attempt is
# rolled back with `reset --hard` + `clean`. On a checkout with local work —
# tracked edits, or untracked files the agent could stage — the first would
# sweep that work into a merge commit and the second would destroy it. CI's
# checkout is always clean; a local run must start from one too.
if [ -n "$(git status --porcelain)" ]; then
  echo "run-sync.sh: the checkout has local changes — commit or stash them first:" >&2
  git status --short >&2
  exit 2
fi

# An AGENT_TIMEOUT longer than the whole merge step leaves no room for even
# one call: every conflicting tag would stop as "out of time". Say why, up
# front, rather than leave that to be worked out from the report.
if [ -n "${RUN_DEADLINE:-}" ] && ! time_for_a_call; then
  echo "::warning::AGENT_TIMEOUT ($AGENT_TIMEOUT) is longer than the merge step has left ($(human_duration $(( RUN_DEADLINE - $(date +%s) )))): no agent call can start. Lower BSC_SYNC_AGENT_TIMEOUT." >&2
fi

# --- main loop --------------------------------------------------------------
aborted=false
for tag in "${TAGS[@]}"; do
  if $aborted; then
    log "Skipping $tag (a previous tag could not be merged)."
    ROWS+=("| \`$tag\` | ⏭️ not attempted | — | prior tag blocked the chain |")
    n_skipped=$((n_skipped+1))
    continue
  fi

  log "Merging $tag ..."
  pre_merge_head="$(git rev-parse HEAD)"
  if git merge --no-ff --no-edit "$tag" >/dev/null 2>"$AGENT_REPORT_DIR/merge-$tag.err"; then
    log "$tag merged cleanly."
    ROWS+=("| \`$tag\` | ✅ clean | 0 | merged without conflicts |")
    n_clean=$((n_clean+1))
    synced_tags+=("$tag"); last_committed="$tag"
    continue
  fi

  # merge returned non-zero: conflicts, or an error that left no merge state.
  if [ -z "$(git ls-files --unmerged)" ]; then
    warn "$tag could not be merged (no conflict state — unrecoverable)."
    git merge --abort 2>/dev/null || true
    ROWS+=("| \`$tag\` | ❌ unrecoverable | — | merge failed to start; see merge-$tag.err |")
    NOTES+=("**$tag** failed to merge (unrecoverable). Remaining tags were not attempted.")
    n_failed=$((n_failed+1))
    stop_reason="$tag could not be merged at all (unrecoverable; see merge-$tag.err)"
    aborted=true
    continue
  fi

  conflict_count="$(git diff --name-only --diff-filter=U | grep -c . || true)"
  warn "$tag has conflicts in $conflict_count file(s)."

  if ! agent_available; then
    warn "Agent unavailable (SKIP_AGENT set or '$CLAUDE_BIN' not found). Aborting at $tag."
    git merge --abort 2>/dev/null || true
    ROWS+=("| \`$tag\` | 🔴 conflicts (agent unavailable) | $conflict_count | no API key / agent; needs human merge |")
    NOTES+=("**$tag** has $conflict_count conflicted file(s) but no agent was available to resolve them. Remaining tags were not attempted.")
    # Not counted as 🔴 unresolved: that bucket means markers COMMITTED for a
    # human to fix in the PR, whereas this tag was aborted and is not in it.
    n_no_agent=$((n_no_agent+1))
    stop_reason="$tag has $conflict_count conflicted file(s) and no agent was available to resolve them"
    aborted=true
    continue
  fi

  # Not enough time left for a full agent call before the step limit: stop
  # cleanly now, with outputs written, rather than be killed mid-call by GitHub
  # and lose every tag already merged (no report, no bundle, no push).
  if ! time_for_a_call; then
    warn "Not enough time left for an agent call on $tag before the step limit — stopping."
    reset_to_pre_merge
    ROWS+=("| \`$tag\` | ⏳ out of time | $conflict_count | not attempted: less than one agent call left before the step limit |")
    NOTES+=("**$tag** was not attempted: the run had less time left than one agent call (\`AGENT_TIMEOUT\`) before the merge step's limit. Remaining tags were skipped; re-run to continue.")
    stop_reason="the merge step ran out of time before $tag (less than one agent call left)"
    aborted=true
    continue
  fi

  agent_report="$AGENT_REPORT_DIR/report-$tag.json"
  rm -f "$agent_report"
  if ! invoke_agent "$tag" "$agent_report"; then
    # The agent FAILED to run (e.g. Claude API error / usage limit). The
    # conflicts are NOT resolved, and the agent almost certainly won't recover
    # within this run. Abort BEFORE staging: committing the untouched conflict
    # tree here would look like a rosy "resolved" result (the real bug behind
    # the misleading green Slack message). Do not commit, do not attempt
    # further tags.
    # Already one line, control characters stripped, 200 chars (agent-lib.sh).
    err_line="$AGENT_ERROR"
    warn "Agent invocation FAILED for $tag — aborting run (see agent-$tag.log)."
    reset_to_pre_merge
    ROWS+=("| \`$tag\` | 🛑 agent error | $conflict_count | agent failed to run — NOT resolved; see agent-$tag.log |")
    NOTES+=("**$tag** — the resolution agent **failed to run** (\`${err_line:-see agent-$tag.log}\`). Its $conflict_count conflict(s) were not resolved and the tag was **not committed**. Remaining tags were skipped. Re-run once the agent is available again.")
    n_agent_error=$((n_agent_error+1))
    errored_tags+=("$tag")
    [ -z "$agent_error_msg" ] && agent_error_msg="$err_line"
    stop_reason="the conflict-resolution agent failed on $tag"
    agent_hard_error=true
    aborted=true
    continue
  fi

  # Stage whatever the agent produced.
  git add -A

  # Tally per-file confidence from the agent report (best effort).
  t_high=0; t_low=0; t_unres=0; unverified=false
  if [ -f "$agent_report" ] && command -v jq >/dev/null 2>&1 && jq -e . "$agent_report" >/dev/null 2>&1; then
    t_high=$(jq '[.resolutions[]?|select(.confidence=="high")]|length' "$agent_report")
    t_low=$(jq '[.resolutions[]?|select(.confidence=="low")]|length' "$agent_report")
    t_unres=$(jq '[.resolutions[]?|select(.confidence=="unresolved")]|length' "$agent_report")
  else
    # Agent returned success but produced no machine-readable report — we
    # cannot confirm the resolutions. Don't report a silent 🟢; flag for review.
    warn "No parseable agent report for $tag; resolutions unverified (relying on marker scan)."
    unverified=true
  fi

  # Authoritative check: any conflict markers actually left in tracked files.
  remaining_markers="$(files_with_markers | sort -u | sed '/^$/d')"
  marker_files=0; [ -n "$remaining_markers" ] && marker_files="$(printf '%s\n' "$remaining_markers" | grep -c .)"
  if [ "$marker_files" -gt 0 ]; then
    # markers win the classification regardless of what the report claimed
    t_unres="$marker_files"
    NOTES+=("**$tag** — $marker_files file(s) left with raw conflict markers (🔴), commit them and resolve by hand:")
    while IFS= read -r f; do [ -n "$f" ] && NOTES+=("  - \`$f\`"); done <<<"$remaining_markers"
  fi

  # If the agent gave no report and left no detectable markers, we still can't
  # be sure it resolved everything correctly (e.g. non-textual conflicts) —
  # surface it as needs-review rather than a silent 🟢.
  if [ "$unverified" = true ] && [ "$t_unres" -eq 0 ]; then
    n_unverified=$((n_unverified+1))
    NOTES+=("**$tag** — agent produced no machine-readable report; its $conflict_count resolution(s) are **unverified**. Please review the diff for this tag.")
  fi

  n_high=$((n_high+t_high)); n_low=$((n_low+t_low)); n_unresolved=$((n_unresolved+t_unres))

  status_emoji="🟢"
  { [ "$t_low" -gt 0 ] || [ "$unverified" = true ]; } && status_emoji="🟡"
  [ "$t_unres" -gt 0 ] && status_emoji="🔴"
  ROWS+=("| \`$tag\` | $status_emoji agent-resolved | $conflict_count | 🟢$t_high / 🟡$t_low / 🔴$t_unres |")

  # Commit the merge. We commit even with 🔴 markers so they appear in the
  # PR diff for mandatory human resolution (the safety property from COR-37).
  git commit --no-edit >/dev/null 2>&1 || git commit --no-edit -m "merge bsc $tag (conflicts resolved by agent)" >/dev/null
  synced_tags+=("$tag"); last_committed="$tag"
  log "$tag committed (🟢$t_high 🟡$t_low 🔴$t_unres)."
done

# --- version bump (COR-195) ---------------------------------------------------
# The release workflows name releases from the git tag while the binary
# self-reports from version/version.go — a sync that ships without a bump
# produces a release that misreports its own version (PR #65 needed a manual
# last-minute bump commit). If this run committed anything and the compiled-in
# version is already released (a bare `X.Y.Z` tag exists), bump the patch
# component in BOTH version files. Never auto-pick a side when the two files
# disagree (CLAUDE.md §4) — flag it for a human instead.

# Print "MAJOR.MINOR.PATCH" from a version const block, or nothing on failure.
read_version() { # $1=file $2=const prefix ("Version" or "")
  local maj min pat
  maj="$(sed -nE "s/^[[:space:]]*${2}Major[[:space:]]*=[[:space:]]*([0-9]+).*/\1/p" "$1" | head -1)"
  min="$(sed -nE "s/^[[:space:]]*${2}Minor[[:space:]]*=[[:space:]]*([0-9]+).*/\1/p" "$1" | head -1)"
  pat="$(sed -nE "s/^[[:space:]]*${2}Patch[[:space:]]*=[[:space:]]*([0-9]+).*/\1/p" "$1" | head -1)"
  [ -n "$maj" ] && [ -n "$min" ] && [ -n "$pat" ] && printf '%s.%s.%s' "$maj" "$min" "$pat"
}

# Chiliz release tags are bare X.Y.Z. Local tags may be absent in a shallow CI
# checkout, so fall back to asking origin; a network failure counts as "not
# released" and the report says the version was left alone, so a human sees it.
version_released() { # $1=X.Y.Z
  git tag -l "$1" | grep -qx "$1" && return 0
  # `|| return 1` keeps the failure explicit: this helper is currently only
  # called in a condition context (where set -e is suppressed anyway), but a
  # future non-conditional caller must not abort the whole run on a missing
  # tag, absent origin, or transient network error — all mean "not released".
  git ls-remote --exit-code --tags origin "refs/tags/$1" >/dev/null 2>&1 || return 1
}

version_note=""
new_version=""
if [ "${#synced_tags[@]}" -gt 0 ]; then
  v_params="$(read_version "$REPO_ROOT/params/version.go" "Version" || true)"
  v_version="$(read_version "$REPO_ROOT/version/version.go" "" || true)"
  # Marker check first: the merge loop deliberately commits unresolved conflict
  # markers for humans, read_version's head -1 would "successfully" parse the
  # HEAD side of a conflicted const block, and the unanchored seds below would
  # rewrite the upstream side of the hunk too — never touch a conflicted file.
  if grep -qE '^(<{7}|={7}|>{7})' "$REPO_ROOT/params/version.go" "$REPO_ROOT/version/version.go" 2>/dev/null; then
    version_note="⚠️ **Version:** unresolved conflict markers in the version files — resolve them and bump the patch version by hand before release."
  elif [ -z "$v_params" ] || [ -z "$v_version" ]; then
    version_note="⚠️ **Version:** could not parse \`params/version.go\` / \`version/version.go\` — bump the patch version by hand before release."
  elif [ "$v_params" != "$v_version" ]; then
    version_note="⚠️ **Version:** \`params/version.go\` says \`$v_params\` but \`version/version.go\` says \`$v_version\` — the two files must carry the same Chiliz version (CLAUDE.md §4). Fix and bump by hand before release."
  elif version_released "$v_params"; then
    # Target = max(current, latest released 2.*) + 1, then walk past any tag
    # that already exists: if develop's version lags the newest release tag
    # (hotfix tagged off a release branch and not merged back), a blind +1
    # would land on an already-published tag — the exact invariant this step
    # protects. Local tags are just an accelerator; the version_released loop
    # also asks origin, so a shallow checkout still converges on a free number.
    latest_tag="$(git tag -l '2.*' | sort -V | tail -1)"
    base="$(printf '%s\n%s\n' "$v_params" "${latest_tag:-$v_params}" | sort -V | tail -1)"
    new_patch=$(( ${base##*.} + 1 ))
    while version_released "${base%.*}.$new_patch"; do new_patch=$(( new_patch + 1 )); done
    new_version="${base%.*}.$new_patch"
    skip_suffix=""
    [ "$new_version" != "${v_params%.*}.$(( ${v_params##*.} + 1 ))" ] && skip_suffix="; skipped past already-released tag(s)"
    sed -i.bak -E "s/(VersionPatch[[:space:]]*=[[:space:]]*)[0-9]+/\1$new_patch/" "$REPO_ROOT/params/version.go"
    sed -i.bak -E "s/(^[[:space:]]*Patch[[:space:]]*=[[:space:]]*)[0-9]+/\1$new_patch/" "$REPO_ROOT/version/version.go"
    rm -f "$REPO_ROOT/params/version.go.bak" "$REPO_ROOT/version/version.go.bak"
    # Guarded: a failing gofmt as the tail of an `&&` list would kill the
    # whole run under set -e — after the merges but before the reports are
    # written, throwing the sync's work away. Unformatted is recoverable.
    if command -v gofmt >/dev/null 2>&1; then
      gofmt -w "$REPO_ROOT/params/version.go" "$REPO_ROOT/version/version.go" || warn "gofmt failed on the version files; committing them unformatted"
    fi
    git -C "$REPO_ROOT" add params/version.go version/version.go
    git -C "$REPO_ROOT" commit -m "chore(bsc-sync): bump version to $new_version" >/dev/null
    version_note="**Version:** bumped \`$v_params\` → \`$new_version\` in both \`params/version.go\` and \`version/version.go\` (\`$v_params\` is already released$skip_suffix)."
    log "Version bumped $v_params -> $new_version."
  else
    version_note="**Version:** left at \`$v_params\` — no \`$v_params\` release tag found, so the current version is assumed unreleased."
  fi
fi

# --- write reports ----------------------------------------------------------
{
  echo "## Upstream BSC sync report"
  echo
  # Loud banner when the run did not complete, so nobody mistakes a partial
  # sync for a clean one.
  if [ "$agent_hard_error" = true ]; then
    echo "> 🛑 **This sync did NOT complete.** The resolution agent failed to run"
    echo "> (e.g. Claude API error / usage limit) on: $(printf '\`%s\` ' "${errored_tags[@]}")."
    echo "> Those tag(s) and any after them were **not** synced. Re-run once the"
    echo "> agent is available; only the tags listed as synced below were committed."
    echo
  elif [ "$aborted" = true ]; then
    # Unrecoverable merge, or conflicts with no agent: the PR (if any) holds
    # only the tags listed as synced, so say it is partial up front.
    echo "> ⚠️ **This sync did not complete — this PR is partial.** It stopped because ${stop_reason}."
    echo "> See the table below; that tag and any after it are **not** in this PR."
    echo
  fi
  echo "Attempted tags (in order): $(printf '\`%s\` ' "${TAGS[@]}")"
  echo
  echo "| Tag | Result | Conflicts | Detail |"
  echo "|-----|--------|-----------|--------|"
  for r in "${ROWS[@]}"; do echo "$r"; done
  echo
  echo "**Totals:** 🟢 $n_high high-confidence · 🟡 $n_low needs-review · ❔ $n_unverified unverified · 🔴 $n_unresolved unresolved · ✅ $n_clean clean · 🛑 $n_agent_error agent-errored · ⛔ $n_no_agent blocked (no agent) · ❌ $n_failed unrecoverable · ⏭️ $n_skipped not attempted"
  echo
  if [ -n "$version_note" ]; then
    echo "$version_note"
    echo
  fi
  if [ "$n_low" -gt 0 ] || [ "$n_unresolved" -gt 0 ] || [ "$aborted" = true ] || [ "$n_unverified" -gt 0 ]; then
    echo "### Items needing human attention"
    echo
    if [ "$n_low" -gt 0 ]; then
      echo "- 🟡 Search the diff for \`TODO: Claude flagged, please review\` — $n_low low-confidence resolution(s) to audit."
    fi
    for note in "${NOTES[@]}"; do echo "- $note"; done
    echo
  fi
  echo "_Per-tag agent logs and JSON reports are attached to the workflow run as the \`${ARTIFACT_NAME:-bsc-sync-agent-logs}\` artifact._"
} > "$REPORT_MD"

# --- release-impact report (prepended, so it leads the PR body) -------------
# A one-shot agent pass over the whole merged range: what the release does,
# which config/constants moved, and whether any Chiliz invariant was touched.
if [ "${#synced_tags[@]}" -gt 0 ]; then
  impact_md="$AGENT_REPORT_DIR/impact.md"
  rm -f "$impact_md"
  # Skip the impact agent if the agent already hard-errored this run — it would
  # just fail again with the same API error.
  if agent_available && [ "$agent_hard_error" != true ] \
     && ! AGENT_TIMEOUT="$IMPACT_TIMEOUT" time_for_a_call; then
    warn "Not enough time left for the release-impact report before the step limit — skipping it."
    impact_skipped_for_time=true
  elif agent_available && [ "$agent_hard_error" != true ]; then
    if ! invoke_impact_agent "$base_commit" "${synced_tags[*]}" "$impact_md"; then
      warn "Release-impact agent invocation failed (see impact.log)."
    fi
  fi
  if [ -s "$impact_md" ]; then
    log "Release-impact report generated; prepending to $REPORT_MD."
    cat "$impact_md" "$REPORT_MD" > "$REPORT_MD.tmp" && mv "$REPORT_MD.tmp" "$REPORT_MD"
  else
    # Be honest in the report when the summary could not be produced.
    note="_Release-impact summary not generated"
    if [ "${impact_skipped_for_time:-false}" = true ]; then note="$note (skipped — no time left before the merge step's limit)."
    elif [ "$agent_hard_error" = true ]; then note="$note (skipped — agent errored during the sync)."
    elif agent_available; then note="$note (agent produced no output — see impact.log)."
    else note="$note (agent unavailable: no API key)."; fi
    note="$note Review the diff manually._"
    printf '%s\n\n%s\n' "$note" "$(cat "$REPORT_MD")" > "$REPORT_MD"
  fi
fi

# What the agent cost, after every call including the impact report. One sync
# spent the whole monthly budget with nothing showing it coming (COR-381).
# The total comes from calls.tsv (cost-summary.sh), so it includes the
# preflight and every retry; the per-call breakdown is in the run summary.
cost_line="$("$SCRIPT_DIR/cost-summary.sh" --total "$AGENT_REPORT_DIR" || true)"
if [ -n "$cost_line" ]; then
  printf '\n**Agent cost** (all agent calls, retries included): %s%s.\n' "$cost_line" \
    "${RUN_URL:+ — per-call breakdown in the [run summary](${RUN_URL})}" >> "$REPORT_MD"
fi

# Decide the highest-priority review state for the Slack message.
review_state="clean"
if [ "$n_low" -gt 0 ] || [ "$n_unverified" -gt 0 ]; then review_state="needs-review"; fi
if [ "$n_unresolved" -gt 0 ] || [ "$aborted" = true ]; then review_state="needs-human"; fi
if [ "$agent_hard_error" = true ]; then review_state="agent-error"; fi

newest_synced=""; bump_level=""
if [ "${#synced_tags[@]}" -gt 0 ]; then
  newest_synced="$("$SCRIPT_DIR/newest-tag.sh" "${synced_tags[@]}")"
  [ -n "$from_tag" ] && bump_level="$("$SCRIPT_DIR/bump-level.sh" "$from_tag" "$newest_synced")"
fi

# Tags handed to this run that did not make it into a commit, in order. This,
# not any one counter, is what makes a sync partial: an unrecoverable merge or a
# no-agent abort leaves agent_error=0, and a later partial PR used to read as a
# clean "merged, review & merge" sync (COR-380 review).
not_synced=()
for t in "${TAGS[@]}"; do
  case " ${synced_tags[*]:-} " in *" $t "*) ;; *) not_synced+=("$t") ;; esac
done

{
  echo "synced_count=${#synced_tags[@]}"
  echo "synced_tags=${synced_tags[*]:-}"
  echo "last_committed=${last_committed}"
  # The size of what this run merged, computed ONCE here for the PR, Slack and
  # Linear. From the newest tag actually merged — not the last one processed
  # (an explicit list in the wrong order would size v1.7.8 -> v1.7.9 "patch"
  # after merging v1.8.1), and not the newest detected (a partial run may not
  # contain it).
  echo "from_tag=${from_tag}"
  echo "newest_synced=${newest_synced}"
  echo "bump_level=${bump_level}"
  echo "clean=$n_clean"
  echo "high=$n_high"
  echo "low=$n_low"
  echo "unresolved=$n_unresolved"
  echo "unverified=$n_unverified"
  echo "failed=$n_failed"
  echo "agent_error=$n_agent_error"
  echo "errored_tags=${errored_tags[*]:-}"
  # Single line by construction (agent-lib.sh: first line, control characters
  # stripped, 200 chars): this file is appended to GITHUB_ENV, where a newline
  # would start a bogus variable.
  echo "agent_error_msg=${agent_error_msg}"
  # agent_calls / agent_cost_usd / agent_cost_unknown_calls, from calls.tsv.
  "$SCRIPT_DIR/cost-summary.sh" --env "$AGENT_REPORT_DIR" || true
  echo "not_synced_tags=${not_synced[*]:-}"
  echo "incomplete=$([ "${#not_synced[@]}" -gt 0 ] && echo true || echo false)"
  echo "stop_reason=${stop_reason}"
  echo "skipped=$n_skipped"
  echo "review_state=$review_state"
  echo "new_version=${new_version}"
  echo "has_changes=$([ "${#synced_tags[@]}" -gt 0 ] && echo true || echo false)"
} > "$OUTPUTS_ENV"

log "Report written to $REPORT_MD"
log "Outputs written to $OUTPUTS_ENV"
cat "$REPORT_MD" >&2
