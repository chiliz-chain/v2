#!/usr/bin/env bash
#
# linear-issue-payload.sh — build the GraphQL `issueCreate` payload for the
# per-run Linear issue of the BSC upstream sync.
#
# Prints the JSON request body on stdout; the workflow POSTs it to Linear.
#
# The issue used to be one sentence pointing at the workflow run, so nobody
# reading it in Linear could tell what was being synced, how risky it was, or
# where it stood (COR-379 / COR-380). It now carries the range, bump level,
# status buckets, release highlights and a reviewer checklist.
#
# Everything goes into the single issueCreate call: the API key is scoped to
# "Create issues" on one team (least privilege, see docs/bsc-upstream-sync.md),
# so there is no follow-up issueUpdate to patch things in later. The PR links
# itself through the identifier in its title.
#
# Inputs (env):
#   LINEAR_TEAM_ID       required — team UUID
#   LINEAR_PROJECT_ID    optional — project UUID
#   LINEAR_LABEL_ID      optional — label UUID
#   FROM_TAG             last-synced tag before this run
#   REPO_URL             https://github.com/<owner>/<repo>
#   RUN_URL              link to the workflow run
#   REPORT_MD            the PR body (release-impact report + sync report)
#   and the run-sync.sh / verify outputs: synced_tags last_committed new_version
#   bump_level from_tag newest_synced (the run's size, computed once)
#   branch high low unresolved unverified clean verify_status agent_error
#   errored_tags agent_cost_usd agent_calls agent_cost_unknown_calls MAJOR_TAGS
#   ARTIFACT_NAME
set -euo pipefail

# cost_total (agent-lib.sh). Its AGENT_TIMEOUT check is not this script's
# concern, so its warning is not repeated here.
# shellcheck source=SCRIPTDIR/agent-lib.sh
. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/agent-lib.sh" 2>/dev/null

: "${LINEAR_TEAM_ID:?LINEAR_TEAM_ID is required}"

synced_tags="${synced_tags:-}"; last_committed="${last_committed:-}"
FROM_TAG="${FROM_TAG:-}"; REPO_URL="${REPO_URL:-}"; RUN_URL="${RUN_URL:-}"
branch="${branch:-}"; new_version="${new_version:-}"

minor_line() { printf '%s' "$1" | sed -nE 's/^(v?[0-9]+\.[0-9]+)\..*/\1/p'; }

# The run's size was computed ONCE, by run-sync.sh, from the newest tag it
# merged (bump_level / from_tag / newest_synced); never re-derived here.
bump="${bump_level:-}"
from="${from_tag:-$FROM_TAG}"; to="${newest_synced:-$last_committed}"
from_line="$(minor_line "$from")"; to_line="$(minor_line "$to")"

# --- title -------------------------------------------------------------------
case "$bump" in
  major) suffix=" (major release)" ;;
  minor) suffix=" (minor line)" ;;
  *)     suffix="" ;;
esac
if [ -n "$from" ] && [ -n "$to" ]; then
  title="Sync upstream BSC ${from} → ${to}${suffix}"
else
  title="Sync upstream BSC ${synced_tags}${suffix}"
fi
[ "${incomplete:-false}" = "true" ] && title="${title} (partial)"

# --- priority: 2 = High, 3 = Medium ------------------------------------------
priority=3
case "$bump" in minor|major) priority=2 ;; esac
[ "${verify_status:-}" != "pass" ] && priority=2
[ "${unresolved:-0}" != "0" ] && priority=2
[ "${agent_error:-0}" != "0" ] && priority=2
[ "${incomplete:-false}" = "true" ] && priority=2

# --- summary -----------------------------------------------------------------
tag_links=""
for t in $synced_tags; do
  tag_links="${tag_links:+$tag_links, }[\`$t\`](https://github.com/bnb-chain/bsc/releases/tag/$t)"
done
range="${tag_links:-none}"
[ -n "$from" ] && range="\`$from\` → $range"

case "$bump" in
  major) bump_disp="**major release (${from_line} → ${to_line})** — merged on explicit request" ;;
  minor) bump_disp="**new minor line (${from_line} → ${to_line})** — high-risk; a multi-validator devnet run is required before release" ;;
  patch) bump_disp="patch (same ${to_line} line)" ;;
  *)     bump_disp="unknown" ;;
esac

ships="client \`$new_version\`"
[ -z "$new_version" ] && ships="version not bumped — see the PR's **Version** note"

# The shared wording (agent-lib.sh cost_total): a call that reported no cost
# makes the total a lower bound, or unknown — never "$0".
cost_disp="$(cost_total "${agent_calls:-0}" "${agent_cost_usd:-0}" "${agent_cost_unknown_calls:-0}" md)"
case "$cost_disp" in
  '')         cost_disp="none (no agent call)" ;;
  *unknown*)  cost_disp="$cost_disp; see the Anthropic console" ;;
esac

branch_disp="none"
[ -n "$branch" ] && branch_disp="[\`$branch\`](${REPO_URL}/tree/${branch})"

case "${verify_status:-}" in
  pass)       verify_disp="✅ build + smoke set passed" ;;
  fail)       verify_disp="🔴 build or smoke tests **failed** — see the PR's Verification section" ;;
  unverified) verify_disp="🔴 **no test signal** — a test binary never completed" ;;
  *)          verify_disp="🔴 verification did not run to completion" ;;
esac

agent_disp=""
if [ "${incomplete:-false}" = "true" ]; then
  # stop_reason is untrusted free text: shown inside a code span (backticks
  # turned into quotes) so it renders literally — no links, no formatting.
  reason="$(printf '%s' "${stop_reason:-see the PR report}" | tr '`' "'")"
  agent_disp="* **Partial sync:** \`${not_synced_tags:-?}\` **not** synced — \`${reason}\`."
  # The agent's own error carries what the reader needs next (e.g. when a
  # usage limit resets); stop_reason only names the tag.
  # Backticks become quotes, as in Slack: one inside the code span would close
  # it early and leave the rest of the line as stray Markdown.
  if [ -n "${agent_error_msg:-}" ]; then
    msg="$(printf '%s' "$agent_error_msg" | tr '`' "'")"
    agent_disp="${agent_disp} Agent error: \`${msg}\`."
  fi
fi

# --- release highlights: the first bullets of the impact report ---------------
# The release-impact agent writes "### What this release changes" as bold theme
# lines followed by "- " bullets wrapped onto indented continuation lines.
# Re-join each bullet, keep a theme line only when one of its bullets makes the
# cut, and stop at 10 bullets — the full report stays in the PR body.
highlights=""
if [ -n "${REPORT_MD:-}" ] && [ -s "${REPORT_MD}" ]; then
  highlights="$(awk -v max=10 '
    function out(line) {
      if (length(line) > 300) line = substr(line, 1, 297) "…"
      print line
    }
    function flush(   i) {
      if (item == "") return
      if (n < max) {
        # Blank line before a theme: directly under a list item, Markdown
        # would read it as a lazy continuation of that item.
        if (theme != "") { if (printed) print ""; print theme; theme = "" }
        printed = 1
        out(item)
        for (i = 1; i <= nsub; i++) out("  " subs[i])
      }
      n++; item = ""; nsub = 0
    }
    /^### What this release changes/ { insec = 1; next }
    !insec { next }
    /^#/ { flush(); exit }
    # Top-level bullet, "- " or "* ": a new item (only these count toward max).
    /^[-*] / { flush(); item = "- " substr($0, 3); next }
    # Indented bullet: a sub-item kept on its own line under its parent, not
    # glued onto it.
    /^[[:space:]]+[-*] / && item != "" {
      line = $0; sub(/^[[:space:]]+[-*] /, "", line); subs[++nsub] = "- " line; next
    }
    # Any other indented line continues the last (sub-)item.
    /^[[:space:]]+[^[:space:]]/ && item != "" {
      line = $0; sub(/^[[:space:]]+/, "", line)
      if (nsub > 0) subs[nsub] = subs[nsub] " " line; else item = item " " line
      next
    }
    /^\*\*.*\*\*[[:space:]]*$/ { flush(); theme = $0; next }
    /^[[:space:]]*$/ { flush(); next }
    END { flush(); if (n > max) printf "\n_…%d more in the PR'"'"'s Release impact section._\n", n - max }
  ' "$REPORT_MD" | { iconv -c -f UTF-8 -t UTF-8 2>/dev/null || cat; })"
  # ^ mawk (ubuntu-latest's awk) counts bytes, so the cut above can land inside
  # a multi-byte character (→, —, …); iconv -c drops the dangling bytes.
fi
[ -z "$highlights" ] && highlights="_No release-impact summary was generated — review the PR diff directly._"

held="none"
[ -n "${MAJOR_TAGS:-}" ] && held="\`${MAJOR_TAGS}\` — **not** merged; needs a manual sync"

devnet_item="- [ ] Multi-validator devnet run (\`dc.yaml\`, a few hundred blocks, heads in lockstep) if \`Prepare\`/\`Seal\`/\`snapshot()\`/worker ordering changed"
case "$bump" in
  minor|major) devnet_item="- [ ] **Multi-validator devnet run** (\`dc.yaml\`, a few hundred blocks, heads in lockstep) — required for a new ${bump} line" ;;
esac

description="$(cat <<EOF
Auto-created by the weekly BSC upstream sync ([workflow run](${RUN_URL})). The draft PR carries the full release-impact and conflict-resolution report, and closes this issue when it merges.

## Summary

| | |
|---|---|
| Upstream range | ${range} |
| Bump level | ${bump_disp} |
| Ships as | ${ships} |
| Sync branch | ${branch_disp} |
| Agent cost | ${cost_disp} |
| Run | [workflow run](${RUN_URL}) · agent logs in the \`${ARTIFACT_NAME:-bsc-sync-agent-logs}\` artifact |

## Sync status

* **Conflicts:** ✅ ${clean:-0} clean tag(s) · 🟢 ${high:-0} auto-resolved · 🟡 ${low:-0} flagged \`TODO: Claude flagged\` · 🔴 ${unresolved:-0} unresolved · ❔ ${unverified:-0} unverified
* **Verification:** ${verify_disp}
${agent_disp:+$agent_disp
}* **Held major tags:** ${held}

## Release highlights

${highlights}

## Reviewer checklist

- [ ] Every \`TODO: Claude flagged\` resolution audited (the whole file, not just the marked lines) and the marker removed
- [ ] CLAUDE.md invariants §1–§6 intact
- [ ] No upstream workflows resurfaced in \`.github/workflows/\`
- [ ] \`version/version.go\` = \`params/version.go\`, and past the last \`2.*\` release tag
- [ ] CHANGELOG prepended with the upstream release notes
- [ ] Smoke set green, including \`TestReplayFixtures\` and the \`Fuzz*\` seed corpora
${devnet_item}
- [ ] New BSC hardforks left unscheduled in \`config/embedded/*.json\`
- [ ] CLAUDE.md "Historical conflict patterns" updated for this sync
EOF
)"

jq -n \
  --arg team "$LINEAR_TEAM_ID" \
  --arg project "${LINEAR_PROJECT_ID:-}" \
  --arg label "${LINEAR_LABEL_ID:-}" \
  --arg title "$title" \
  --arg desc "$description" \
  --argjson priority "$priority" \
  '{
    query: "mutation($input: IssueCreateInput!) { issueCreate(input: $input) { issue { identifier url } } }",
    variables: {
      input: ({teamId: $team, title: $title, description: $desc, priority: $priority}
        + (if $project != "" then {projectId: $project} else {} end)
        + (if $label != "" then {labelIds: [$label]} else {} end))
    }
  }'
