#!/usr/bin/env bash
#
# slack-text.sh — build the end-of-run Slack message for the BSC upstream sync.
#
# Prints the Slack mrkdwn text on stdout; the workflow hands it to
# slack-notify.sh. It lives in a script, rather than inline in the workflow, so
# every outcome can be rendered locally (tests/slack-text.bats) instead of only
# being seen when a real run takes that path.
#
# The message is chosen from what the run DELIVERED, not just from what it
# merged. The 2026-10-19 v1.8.1 run merged and verified fine, then failed to
# push on an expired token, and Slack still said "ready for review" for a PR
# that did not exist (COR-380). So "ready for review" now requires a PR URL,
# and a merge that never reached GitHub gets its own message.
#
# Inputs (all optional; unset means "did not happen"):
#   from the run-sync.sh outputs (via GITHUB_ENV):
#     synced_tags errored_tags last_committed agent_error agent_error_msg
#     bump_level from_tag newest_synced (the run's size, computed once)
#     not_synced_tags incomplete stop_reason
#     failed has_changes high low unresolved unverified
#   from later steps (via GITHUB_ENV): verify_status pr_url branch sync_issue_ref
#   from the step env:
#     DETECT_COUNT   syncable tags detected ("0" = nothing to do)
#     RERUN_BLOCKED_BY  URL of an open sync PR that made this run (typically a
#                    "Re-run failed jobs") skip everything
#     MAJOR_COUNT    major releases held back, MAJOR_TAGS their names
#     FROM_TAG       last-synced tag before this run
#     RUN_URL        link to the workflow run
#     TOKEN_OUTCOME / PUSH_OUTCOME / PR_OUTCOME
#                    steps.<id>.outcome of the token refresh, push and PR steps
#                    (success | failure | cancelled | skipped | empty)
#     REFUSAL        why the deliver job refused to push the branch
#                    (check-sync-branch.sh), if it did
#     STATE_OUTCOME  the sync job's state-commit step: "failure" means nothing
#                    was delivered, since the PR would not advance last-synced-tag
#     BUNDLE_OUTCOME steps.bundle.outcome: "success" when the merged branch was
#                    saved as sync.bundle in the run artifact (COR-381)
#     ARTIFACT_NAME  that artifact's name
#     COST_WARN_USD  optional: warn when the run's agent cost exceeds this
#     HANDOFF_MISSING "true" when tags were detected but the sync job's results
#                    could not be loaded: everything below is then unknown
#   from run-sync.sh / the preflight step (via GITHUB_ENV):
#     agent_cost_usd agent_calls agent_cost_unknown_calls (only for the cost
#     alerts) preflight_error
#     OPEN_SYNC_PRS  URLs of OTHER open bsc-sync/* PRs, space-separated, as
#                    looked up at notify time; "unknown" if the lookup failed
set -euo pipefail


# Slack mrkdwn treats &, < and > as control characters; anything we did not
# write ourselves (an API error message) must be escaped or it can swallow the
# rest of the line as a broken link.
# Backticks become quotes: the value is shown inside a `code span`, which a
# literal backtick would close early.
slack_escape() { printf '%s' "$1" | sed -e 's/&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g' -e "s/\`/'/g"; }

# agent_error_cause, plural (agent-lib.sh).
# shellcheck source=SCRIPTDIR/agent-lib.sh
. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/agent-lib.sh"


# cause_fix <error-message>: the first thing to do about it, as one sentence.
# The advice used to assume every failure was an API outage ("once the Claude
# API is available again"), which was wrong for our own timeout (COR-384).
cause_fix() {
  case "$(agent_error_cause "$1")" in
    timeout)     printf 'The agent hit its per-call time limit: raise the `BSC_SYNC_AGENT_TIMEOUT` repo variable first.' ;;
    usage_limit) printf "The Anthropic workspace's usage limit is reached: wait until the reset date in the error above." ;;
    billing)     printf 'The Anthropic account is out of credits or has a billing problem, which does not reset by itself: add credits or fix billing in the Anthropic console first.' ;;
    auth)        printf 'The API key was rejected: fix the `ANTHROPIC_API_KEY` secret first.' ;;
    model)       printf 'The model was rejected: fix the `BSC_SYNC_CLAUDE_MODEL` repo variable first.' ;;
    transient)   printf 'The API was unavailable (temporary errors, or no answer): try again later.' ;;
    *)           printf 'Check the agent log in the `%s` artifact and fix the cause first.' "${ARTIFACT_NAME:-bsc-sync-agent-logs}" ;;
  esac
}

# "v1.7.8" -> "v1.7"
minor_line() { printf '%s' "$1" | sed -nE 's/^(v?[0-9]+\.[0-9]+)\..*/\1/p'; }

# Default everything FIRST: on a no-new-tags / early-failure run the merge step
# never exports these, and `${var// /, }` on an unset var under `set -u` aborts
# the script on bash 4.4+ (the CI runner) — which would silently drop the
# notification.
synced_tags="${synced_tags:-}"; errored_tags="${errored_tags:-}"
last_committed="${last_committed:-}"; FROM_TAG="${FROM_TAG:-}"
pr_url="${pr_url:-}"; branch="${branch:-}"; sync_issue_ref="${sync_issue_ref:-}"
RUN_URL="${RUN_URL:-}"

tags_disp="${synced_tags// /, }"
errored_disp="${errored_tags// /, }"
synced_n="$(printf '%s' "$synced_tags" | wc -w | tr -d ' ')"

# Slack mrkdwn links (fall back to plain text if a URL is missing).
run_link="the workflow run"; [ -n "$RUN_URL" ] && run_link="<${RUN_URL}|the workflow run>"
pr_link="draft PR"; [ -n "$pr_url" ] && pr_link="<${pr_url}|draft PR>"

# How many releases were detected. Empty means the sync job's output was lost,
# not zero: then say so rather than print a confident, wrong "0".
case "${DETECT_COUNT:-}" in
  ''|*[!0-9]*) detected_disp="the detected releases"; detected_n_disp="? releases" ;;
  *)           detected_disp="$(plural "$DETECT_COUNT" "detected release")"
               detected_n_disp="$(plural "$DETECT_COUNT" release)" ;;
esac

# --- release type: judged against the last-synced tag ------------------------
# The run's size was computed ONCE, by run-sync.sh, from the newest tag it
# merged (bump_level / from_tag / newest_synced); never re-derived here.
bump="${bump_level:-}"
from="${from_tag:-$FROM_TAG}"; to="${newest_synced:-}"
from_line="$(minor_line "$from")"; to_line="$(minor_line "$to")"
case "$bump" in
  major) kind="*major release* (${from_line} → ${to_line}) — merged on explicit request" ;;
  minor) kind="*new minor line* (${from_line} → ${to_line}) — feature release, high-risk" ;;
  patch) kind="maintenance / bug-fix $(noun "$synced_n" release) — patch (${from} → ${to})" ;;
  *)     kind="release(s)" ;;
esac

# Major-release note (appended to whatever the run produced).
major_line=""
if [ -n "${MAJOR_COUNT:-}" ] && [ "${MAJOR_COUNT}" != "0" ]; then
  major_line=":mega: *Heads up — major release(s) NOT auto-merged* (too risky for the bot): ${MAJOR_TAGS:-}. A human needs to sync these manually."
fi

# Which delivery step broke, in pipeline order. Only consulted when a merge
# produced changes but no PR exists.
failed_step=""
if [ -n "${REFUSAL:-}" ]; then
  failed_step="the safety check before the push ($(slack_escape "$REFUSAL"))"
elif [ "${STATE_OUTCOME:-}" = "failure" ]; then
  failed_step="committing the sync state (last-synced-tag)"
elif [ "${TOKEN_OUTCOME:-}" = "failure" ]; then
  failed_step="refreshing the bot token"
elif [ "${PUSH_OUTCOME:-}" = "failure" ]; then
  failed_step="pushing the sync branch"
elif [ "${PR_OUTCOME:-}" = "failure" ]; then
  failed_step="opening the draft PR"
elif [ "${PUSH_OUTCOME:-}" != "success" ]; then
  failed_step="a step before the push (see the run)"
fi

# Where merged-but-unPR'd work ended up. This decides the recovery: a pushed
# branch can still become a PR, an un-pushed merge is gone. Empty when there is
# a PR, or nothing merged.
# An un-pushed merge is saved as a bundle in the run artifact when the bundle
# step succeeded; only otherwise is it really lost.
artifact="${ARTIFACT_NAME:-bsc-sync-agent-logs}"
if [ "${BUNDLE_OUTCOME:-}" = "success" ]; then
  saved_or_lost="but it is *saved* as \`sync.bundle\` in the \`${artifact}\` artifact"
  recover="Recover it with \`git fetch sync.bundle ${branch:-<branch>}:${branch:-<branch>}\`, push it and open the PR by hand — or"
else
  saved_or_lost="so the merge is *lost*"
  recover=""
fi

undelivered=""
if [ "${has_changes:-false}" = "true" ] && [ -z "$pr_url" ]; then
  if [ "${PUSH_OUTCOME:-}" = "success" ]; then
    undelivered="pushed to \`${branch:-unknown}\`, but ${failed_step:-a delivery step} failed, so there is no PR"
  else
    undelivered="merged in the runner but NOT delivered (${failed_step:-a delivery step} failed), ${saved_or_lost}"
  fi
fi

# Retry advice when THIS run opened no PR. An empty pr_url only means this run
# opened none: a forced run gets past the duplicate-PR guard with an earlier
# sync PR still open, and that PR would then make a plain re-run (and the
# Monday schedule) skip. So the advice depends on what is open right now.
OPEN_SYNC_PRS="${OPEN_SYNC_PRS:-}"
if [ "$OPEN_SYNC_PRS" = "unknown" ]; then
  retry="If an earlier sync PR is still open, close it first or re-run ${run_link} with the *force* option; otherwise a normal re-run is enough."
elif [ -n "$OPEN_SYNC_PRS" ]; then
  open_links=""
  for u in $OPEN_SYNC_PRS; do open_links="${open_links:+$open_links, }<${u}|#${u##*/}>"; done
  retry="An earlier sync PR is still open (${open_links}), so a normal re-run would be skipped by the duplicate-PR guard: close it first, or re-run ${run_link} with the *force* option."
else
  retry="No sync PR is open, so a normal re-run of ${run_link} — or next Monday's scheduled run — picks this up. No *force* needed."
fi

# A partial sync: some of the tags handed to run-sync.sh never made it into a
# commit (agent error, unrecoverable merge, conflicts with no agent).
not_synced_tags="${not_synced_tags:-}"
not_synced_disp="${not_synced_tags// /, }"
# Untrusted (written on the sync runner): escaped like every other free-text
# value, so it cannot ping the channel (<!channel>) or show a forged link.
stop_reason="$(slack_escape "${stop_reason:-}")"
partial=false
[ "${incomplete:-false}" = "true" ] && partial=true

# Plain-language conflict summary from the non-zero buckets, plus the build +
# smoke-test verdict (COR-176) — surfaced in Slack because a red verification
# buried in the PR body is a red flag nobody reads.
cs=""
add() { [ -n "$cs" ] && cs="$cs; "; cs="$cs$1"; }
[ "${high:-0}" != "0" ] && add "Claude auto-resolved $(plural "$high" file)"
[ "${low:-0}" != "0" ] && add ":large_yellow_circle: $(plural "$low" file) flagged as low-confidence (search the diff for \`TODO: Claude flagged\`)"
[ "${unresolved:-0}" != "0" ] && add ":red_circle: $(plural "$unresolved" file) could NOT be resolved (raw conflict markers left in place)"
[ "${unverified:-0}" != "0" ] && add ":large_yellow_circle: $(plural "$unverified" tag) resolved but unverified — please eyeball"
[ -z "$cs" ] && cs="no conflicts in the synced release(s) :white_check_mark:"
case "${verify_status:-}" in
  pass)       add ":white_check_mark: build + smoke tests passed" ;;
  fail)       add ":red_circle: *build or smoke tests FAILED* — see the Verification section of the PR" ;;
  unverified) add ":red_circle: *no test signal* — a test binary never completed; those packages are untested (not a known failure)" ;;
  *)          add ":red_circle: *verification did not run to completion* — no build/test signal at all" ;;
esac

if [ -n "${RERUN_BLOCKED_BY:-}" ]; then
  # A re-run of a finished run found the sync PR it (or another run) opened.
  # Nothing was done; saying "nothing to do" would hide that PR.
  text=$(printf '%s\n' \
    ":hourglass_flowing_sand: *BSC upstream sync — skipped: a sync PR is still open* (<${RERUN_BLOCKED_BY}|#${RERUN_BLOCKED_BY##*/}>)" \
    "This run synced nothing: re-running a run never opens a second sync PR next to an open one." \
    "*What to do:* review & merge (or close) that PR. To sync anyway, run the workflow with the *force* option.")
elif [ "${HANDOFF_MISSING:-false}" = "true" ]; then
  # Without the results every flag would read as "fine"; claim nothing.
  text=$(printf '%s\n' \
    ":warning: *BSC upstream sync — results unavailable*" \
    "The sync job's results could not be read, so this message cannot say what was merged or whether it is complete." \
    "${pr_url:+• A ${pr_link} was opened — check it against ${run_link} before trusting it.}" \
    "*What to do:* check ${run_link}.")
  [ -n "$major_line" ] && text=$(printf '%s\n' "$text" "$major_line")
elif [ -n "${preflight_error:-}" ]; then
  # The pre-merge API check failed (agent-preflight.sh): nothing was merged or
  # spent. Say exactly why — "usually a usage limit" told nobody when access
  # would come back.
  text=$(printf '%s\n' \
    ":rotating_light: *BSC upstream sync FAILED — the Claude API check failed before any merge*" \
    "Checked before merging anything: \`$(slack_escape "$preflight_error")\`" \
    "• *Not synced:* ${detected_disp} — nothing was merged" \
    "*What to do:* $(cause_fix "$preflight_error") ${retry}")
  [ -n "$major_line" ] && text=$(printf '%s\n' "$text" "$major_line")
elif [ "${agent_error:-0}" != "0" ] && [ -n "${agent_error:-}" ]; then
  # Highest severity: the AI stopped working mid-run — the sync is INCOMPLETE.
  # Quote the real error: "usually a usage limit" told nobody that access was
  # back only on the 1st of next month.
  err=""
  [ -n "${agent_error_msg:-}" ] && err=": \`$(slack_escape "$agent_error_msg")\`"
  synced_line="• *Synced OK:* ${tags_disp:-none}"
  # The tags before the failing one merged but never reached a PR: say where
  # they are, so "Synced OK" can't read as delivered.
  [ -n "$undelivered" ] && synced_line="• *Synced, but not in a PR:* ${tags_disp:-none} — ${undelivered}"
  fix="$(cause_fix "${agent_error_msg:-}")"
  if [ -z "$pr_url" ] && [ -n "$recover" ] && [ "${PUSH_OUTCOME:-}" != "success" ]; then
    todo="${recover} start over. ${fix} ${retry}"
  elif [ -n "$pr_url" ]; then
    todo="A partial ${pr_link} was opened for the releases that did sync. ${fix} Then re-run ${run_link} with the *force* option (the open partial PR would otherwise trip the duplicate-PR guard), and close the partial PR."
  else
    todo="${fix} ${retry}"
  fi
  text=$(printf '%s\n' \
    ":rotating_light: *BSC upstream sync FAILED — incomplete*" \
    "The AI that resolves merge conflicts failed on ${errored_disp:-a tag}${err}" \
    "$synced_line" \
    "• *NOT synced (need a re-run):* ${not_synced_disp:-${errored_disp:-unknown}}" \
    "*What to do:* ${todo}")
  [ -n "$major_line" ] && text=$(printf '%s\n' "$text" "$major_line")
elif [ "${DETECT_COUNT:-}" = "0" ]; then
  if [ -n "$major_line" ]; then
    text=$(printf '%s\n' ":information_source: *BSC upstream sync*" "No standard releases to auto-merge this week." "$major_line")
  else
    text=$(printf '%s\n' ":white_check_mark: *BSC upstream sync — nothing to do*" "No new upstream BSC releases this week; our fork is already up to date.")
  fi
elif [ "$partial" = true ] && [ -n "$pr_url" ]; then
  # A PR exists but holds only some of the detected releases. It must never
  # get the "review & merge" call to action of a complete sync.
  text=$(printf '%s\n' \
    ":warning: *BSC upstream sync — PARTIAL: ${synced_n} of ${detected_n_disp} in the draft PR*" \
    "The sync stopped because ${stop_reason:-a tag could not be merged (see the run)}." \
    "• *In the ${pr_link}:* ${tags_disp:-none}" \
    "• *NOT synced:* ${not_synced_disp:-unknown}" \
    "• *Type:* ${kind}" \
    "• *Conflicts:* ${cs}" \
    ":red_circle: *Action required:* don't merge this as a complete sync. Either finish the missing release(s) by hand on its branch, or fix the cause above and re-run ${run_link} with the *force* option, then close this partial PR.")
  [ -n "$major_line" ] && text=$(printf '%s\n' "$text" "$major_line")
elif [ -n "$undelivered" ]; then
  # Merged in the runner, never delivered.
  if [ "${PUSH_OUTCOME:-}" = "success" ]; then
    left="Branch \`${branch:-unknown}\` *was pushed* — open the draft PR from it by hand, or re-run. ${retry}"
  else
    if [ -n "$recover" ]; then
      left="Nothing reached GitHub, but the merge is *saved* as \`sync.bundle\` in the \`${artifact}\` artifact. ${recover} start over: ${retry}"
    else
      left="Nothing reached GitHub, so the merge result is *lost*. ${retry}"
    fi
  fi
  text=$(printf '%s\n' \
    ":x: *BSC upstream sync — merged but NOT delivered*" \
    "${tags_disp:-The new release(s)} merged in the runner, but *${failed_step:-a delivery step}* failed, so no PR was opened." \
    "• *Releases:* ${tags_disp:-none}" \
    "• *Type:* ${kind}")
  if [ "$partial" = true ]; then
    text=$(printf '%s\n' "$text" "• *NOT synced either:* ${not_synced_disp:-unknown} — ${stop_reason:-see the run}")
  fi
  text=$(printf '%s\n' "$text" "*What to do:* ${left}")
  if [ -n "$sync_issue_ref" ]; then
    text=$(printf '%s\n' "$text" "_Linear issue ${sync_issue_ref} was created for this run — reuse it for the re-run or close it._")
  fi
  [ -n "$major_line" ] && text=$(printf '%s\n' "$text" "$major_line")
elif [ "${has_changes:-false}" = "true" ]; then
  # Call to action scales with severity. A red verification outranks the
  # resolution-confidence buckets: a clean merge that does not build is
  # exactly the COR-37 shape, and the CTA must never say "merge" for it.
  # An empty verify_status counts as red — the step is gated on the same
  # condition as this branch, so blank means it did not complete.
  verify_red=false
  case "${verify_status:-}" in pass) ;; *) verify_red=true ;; esac
  if [ "${unresolved:-0}" != "0" ] && [ "$verify_red" = "true" ]; then
    action=":red_circle: *Action required:* unresolved conflicts AND the merged tree did not verify — fix both before merging the ${pr_link}."
  elif [ "$verify_red" = "true" ]; then
    action=":red_circle: *Action required:* the merged tree did NOT verify — investigate the Verification section of the ${pr_link}; do not merge until it is green."
  elif [ "${unresolved:-0}" != "0" ]; then
    action=":red_circle: *Action required:* fix the unresolved conflicts, then review & merge the ${pr_link}."
  elif [ "${low:-0}" != "0" ] || [ "${unverified:-0}" != "0" ]; then
    action=":eyes: *Action:* double-check the flagged/unverified resolutions, then review & merge the ${pr_link}."
  else
    action=":white_check_mark: *Action:* sanity-check the resolutions, then review & merge the ${pr_link}."
  fi

  case "$bump" in
    minor|major)
      headline=":warning: *BSC upstream sync — ${from_line} → ${to_line} (new ${bump} line) ready for review*"
      risk=":warning: *High-risk upstream release.* A new ${bump} line usually refactors the files the Chiliz invariants live in, often with no conflict to show for it. Audit the PR's Release impact section and run a multi-validator devnet (\`dc.yaml\`) before release." ;;
    *)
      headline=":arrows_counterclockwise: *BSC upstream sync — $(plural "$synced_n" "new release") ready for review*"
      risk="" ;;
  esac

  text=$(printf '%s\n' \
    "$headline" \
    "• *Releases:* ${tags_disp:-none}" \
    "• *Type:* ${kind}" \
    "• *Conflicts:* ${cs}" \
    "$action")
  [ -n "$risk" ] && text=$(printf '%s\n' "$text" "$risk")
  [ -n "$major_line" ] && text=$(printf '%s\n' "$text" "$major_line")
else
  # New releases found but nothing could be committed (e.g. AI unavailable, or
  # a merge that couldn't even start).
  text=$(printf '%s\n' \
    ":warning: *BSC upstream sync — could not complete*" \
    "New upstream release(s) were found but none could be merged automatically, so no PR was opened.")
  [ -n "$stop_reason" ] && text=$(printf '%s\n' "$text" "It stopped because ${stop_reason}.")
  if [ "${BUNDLE_OUTCOME:-}" = "success" ]; then
    # run-sync.sh died before writing its results, after merging something.
    text=$(printf '%s\n' "$text" "• The branch as far as it got is saved as \`sync.bundle\` in the \`${artifact}\` artifact. It may end in a half-done merge: check it before using it.")
  fi
  text=$(printf '%s\n' "$text" "*What to do:* check ${run_link} and sync manually.")
  [ -n "$major_line" ] && text=$(printf '%s\n' "$text" "$major_line")
fi

# Cost: no routine line — the per-call breakdown is in the run summary
# (cost-summary.sh), and in a normal week a cost line here is noise. Only the
# two things someone has to act on reach the channel (COR-384): a run above the
# warning threshold, and a run whose cost is partly or wholly unknown. One sync
# spent the whole monthly budget with nothing showing it (COR-381).
calls_n="${agent_calls:-0}"; unknown_n="${agent_cost_unknown_calls:-0}"
case "$calls_n" in ''|*[!0-9]*) calls_n=0 ;; esac
case "$unknown_n" in ''|*[!0-9]*) unknown_n=0 ;; esac
if [ "$calls_n" -gt 0 ]; then
  summary_link="<${RUN_URL:-}|the run summary>"; [ -n "${RUN_URL:-}" ] || summary_link="the run summary"
  # Only a plain number counts as a threshold: awk would read "$100" as 0 and
  # flag every run.
  case "${COST_WARN_USD:-}" in
    ''|*[!0-9.]*|*.*.*|.) warn_at="" ;;
    *) warn_at="$COST_WARN_USD" ;;
  esac
  if [ -n "$warn_at" ] && \
     awk -v c="${agent_cost_usd:-0}" -v w="$warn_at" 'BEGIN { exit !(c + 0 > w + 0) }'; then
    text=$(printf '%s\n' "$text" ":moneybag: *Expensive run:* \$${agent_cost_usd} over $(plural "$calls_n" "agent call"), above the \$${warn_at} warning threshold (\`BSC_SYNC_COST_WARN_USD\`). Breakdown in ${summary_link}.")
  fi
  if [ "$unknown_n" -gt 0 ]; then
    # A call that reported no cost (stopped by the timeout, crashed) may still
    # have spent tokens: don't let a missing figure read as "cheap". Same
    # wording as the run summary and the PR (agent-lib.sh cost_total).
    text=$(printf '%s\n' "$text" ":moneybag: *Cost unclear:* agent cost $(cost_total "$calls_n" "${agent_cost_usd:-0}" "$unknown_n") (e.g. stopped by the timeout). Breakdown in ${summary_link}; the exact figure is in the Anthropic console.")
  fi
fi

printf '%s\n' "$text"
