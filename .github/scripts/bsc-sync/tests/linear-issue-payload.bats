#!/usr/bin/env bats
# linear-issue-payload.sh: the per-run issueCreate request.

setup_file() {
  cat > "$BATS_FILE_TMPDIR/report.md" <<'EOF'
## Release impact

Merged tag: **v1.8.1**.

### What this release changes

**The Jenner hardfork**
- Scheduled on **Chapel testnet only** (`JennerTime = 1793241000`). BSC
  mainnet is `nil`.
- BEP-706: millisecond-timestamp precompile at `0x70` with "quotes".

**go-ethereum v1.17.3 absorbed**
- b1
- b2
- b3
- b4
- b5
- b6
- b7
- b8
- b9 should be cut
- unreached

### Config & parameter changes
- not a highlight
EOF
}

setup() { load common; }

# payload VAR=value...: build the request; then field <name> prints one input field.
payload() { run_clean linear-issue-payload.sh LINEAR_TEAM_ID=team-uuid "$@"; assert_success; PAYLOAD="$output"; }
field() { printf '%s' "$PAYLOAD" | jq -r ".variables.input.$1"; }

v181() {
  payload FROM_TAG=v1.7.8 REPO_URL=https://github.com/o/r RUN_URL=https://run \
    REPORT_MD="$BATS_FILE_TMPDIR/report.md" synced_tags=v1.8.1 last_committed=v1.8.1 new_version=2.10.10 \
    from_tag=v1.7.8 newest_synced=v1.8.1 bump_level=minor \
    branch=bsc-sync/run-1-1 high=18 low=5 unresolved=0 unverified=0 clean=0 verify_status=pass
}

@test "valid JSON with the range and minor line in the title, High priority" {
  v181
  printf '%s' "$PAYLOAD" | jq -e . >/dev/null
  assert_equal "$(field title)" "Sync upstream BSC v1.7.8 → v1.8.1 (minor line)"
  assert_equal "$(field priority)" "2"
  assert_equal "$(field projectId)" "null"
}

@test "summary links the release and the branch, names the version" {
  v181
  run field description
  assert_output --partial "(https://github.com/bnb-chain/bsc/releases/tag/v1.8.1)"
  assert_output --partial "(https://github.com/o/r/tree/bsc-sync/run-1-1)"
  assert_output --partial "client \`2.10.10\`"
}

@test "highlights: wrapped bullets re-joined, themes kept and separated, quotes intact" {
  v181
  run field description
  assert_output --partial "BSC mainnet is \`nil\`."
  assert_output --partial "**The Jenner hardfork**"
  assert_output --partial "with \"quotes\".

**go-ethereum v1.17.3 absorbed**"
}

@test "highlights: capped at 10, stop at the next section" {
  v181
  run field description
  assert_output --partial "_…2 more in the PR's Release impact section._"
  refute_output --partial "b9 should be cut"
  refute_output --partial "not a highlight"
}

@test "minor line: devnet required, reviewer checklist present" {
  v181
  run field description
  assert_output --partial "required for a new minor line"
  assert_output --partial "- [ ] Every \`TODO: Claude flagged\`"
}

@test "long bullet: truncated without splitting a character" {
  # 2 + 294 bytes, so a byte-counting awk (mawk, CI's default) cuts inside the
  # first →. jq would "repair" a split character into U+FFFD, so look for that.
  printf '%s\n' '### What this release changes' '' '**Long**' \
    "- $(printf 'a%.0s' $(seq 1 294))→→→→ tail" > "$BATS_TEST_TMPDIR/long.md"
  payload REPORT_MD="$BATS_TEST_TMPDIR/long.md" synced_tags=v1.8.1
  run field description
  assert_output --partial "…"
  refute_output --partial "$(printf '\357\277\275')"
}

@test "clean patch: Medium priority, project and label passed through" {
  payload LINEAR_PROJECT_ID=p LINEAR_LABEL_ID=l FROM_TAG=v1.7.7 synced_tags=v1.7.8 \
    last_committed=v1.7.8 verify_status=pass
  assert_equal "$(field priority)" "3"
  assert_equal "$(field projectId)" "p"
  assert_equal "$(printf '%s' "$PAYLOAD" | jq -c .variables.input.labelIds)" '["l"]'
}

@test "no impact report: honest highlights note" {
  payload FROM_TAG=v1.7.7 synced_tags=v1.7.8 last_committed=v1.7.8 verify_status=pass
  run field description
  assert_output --partial "No release-impact summary"
}

@test "partial sync: title says partial, High priority, missing tag named" {
  payload FROM_TAG=v1.7.7 synced_tags=v1.7.8 last_committed=v1.7.8 verify_status=pass \
    incomplete=true not_synced_tags=v1.8.1 stop_reason="no agent"
  assert_equal "$(field title)" "Sync upstream BSC v1.7.7 → v1.7.8 (partial)"
  assert_equal "$(field priority)" "2"
  run field description
  assert_output --partial "\`v1.8.1\` **not** synced — \`no agent\`"
}

@test "partial sync after an agent error: the agent's own error is carried" {
  payload FROM_TAG=v1.7.7 synced_tags=v1.7.8 last_committed=v1.7.8 verify_status=pass agent_error=1 \
    incomplete=true not_synced_tags=v1.8.1 stop_reason="the conflict-resolution agent failed on v1.8.1" \
    agent_error_msg="API Error: 400 … regain access on 2026-11-01"
  run field description
  assert_output --partial "Agent error: \`API Error: 400 … regain access on 2026-11-01\`."
}

@test "agent cost and the per-attempt artifact are in the summary" {
  payload FROM_TAG=v1.7.7 synced_tags=v1.7.8 last_committed=v1.7.8 verify_status=pass \
    agent_cost_usd=7.5000 agent_calls=2 ARTIFACT_NAME=bsc-sync-agent-logs-attempt-2
  run field description
  assert_output --partial "| Agent cost | \$7.5000 over 2 calls |"
  assert_output --partial "\`bsc-sync-agent-logs-attempt-2\` artifact"
}

@test "missing team id is an error, not an empty payload" {
  run env -i PATH="$PATH" "$SCRIPTS/linear-issue-payload.sh"
  assert_failure
}

@test "agent cost with calls that reported none: marked as a lower bound" {
  payload FROM_TAG=v1.7.7 synced_tags=v1.7.8 last_committed=v1.7.8 verify_status=pass \
    agent_cost_usd=7.5000 agent_calls=2 agent_cost_unknown_calls=1
  run field description
  assert_output --partial "| Agent cost | **at least** \$7.5000 over 2 calls — 1 reported no cost |"
}

# --- Giorgi's review of #107 ----------------------------------------------------

@test "title uses the newest tag merged, not the last one processed" {
  payload FROM_TAG=v1.7.8 synced_tags="v1.8.1 v1.7.9" last_committed=v1.7.9 \
    from_tag=v1.7.8 newest_synced=v1.8.1 bump_level=minor verify_status=pass
  assert_equal "$(field title)" "Sync upstream BSC v1.7.8 → v1.8.1 (minor line)"
}

@test "backticks in the agent error cannot close the code span" {
  payload FROM_TAG=v1.7.7 synced_tags=v1.7.8 last_committed=v1.7.8 verify_status=pass agent_error=1 \
    incomplete=true not_synced_tags=v1.8.1 stop_reason="agent failed" agent_error_msg='Error: `claude` exited 1'
  run field description
  assert_output --partial "Agent error: \`Error: 'claude' exited 1\`."
}

@test "highlights: sub-bullets stay on their own lines, * bullets are kept" {
  cat > "$BATS_TEST_TMPDIR/nested.md" <<'MD'
### What this release changes

**Theme**
- parent one
  - detail a
    wrapped detail a
  - detail b
* star bullet
MD
  payload REPORT_MD="$BATS_TEST_TMPDIR/nested.md" synced_tags=v1.8.1
  run field description
  assert_line "- parent one"
  assert_line "  - detail a wrapped detail a"
  assert_line "  - detail b"
  assert_line "- star bullet"
  refute_output --partial "parent one - detail"
}

@test "stop_reason renders literally: a forged link stays inert text" {
  payload FROM_TAG=v1.7.7 synced_tags=v1.7.8 last_committed=v1.7.8 verify_status=pass \
    incomplete=true not_synced_tags=v1.8.1 stop_reason='see [re-run here](https://evil.example) `now`'
  run field description
  assert_output --partial "**not** synced — \`see [re-run here](https://evil.example) 'now'\`."
}

@test "agent cost when no call reported one (the 60m timeout): unknown, never \$0" {
  payload FROM_TAG=v1.7.8 synced_tags= last_committed= verify_status=pass \
    agent_cost_usd=0.0000 agent_calls=1 agent_cost_unknown_calls=1
  run field description
  assert_output --partial "| Agent cost | **unknown** — the only call reported no cost; see the Anthropic console |"
  refute_output --partial "\$0.0000"
}
