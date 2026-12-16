#!/usr/bin/env bats
# shellcheck disable=SC2016 # literal $ and backticks in expected text and fake scripts
# run-sync.sh on a fixture fork: the partial no-API-key sync.
#
# v1.0.1 merges cleanly, v1.0.2 conflicts and there is no agent. The run must
# report v1.0.2 as not synced (the signal the final workflow gate and Slack key
# on), and must not count its uncommitted conflicts as committed 🔴 markers.

setup_file() {
  # Every test in this file works in one shared fixture checkout (branches,
  # last-synced-tag), so they must not run concurrently under `bats --jobs`.
  export BATS_NO_PARALLELIZE_WITHIN_FILE=true
  local up="$BATS_FILE_TMPDIR/up" fk="$BATS_FILE_TMPDIR/fork"
  commit() { git -C "$1" -c user.name=t -c user.email=t@t commit -q -am "$2"; }
  git init -q "$up"
  printf 'base\n' > "$up/f.txt"; printf 'g\n' > "$up/g.txt"
  git -C "$up" add . && commit "$up" base && git -C "$up" tag v1.0.0
  git clone -q "$up" "$fk"
  printf 'g2\n' > "$up/g.txt"; commit "$up" clean && git -C "$up" tag v1.0.1
  printf 'upstream\n' > "$up/f.txt"; commit "$up" conflict && git -C "$up" tag v1.0.2
  printf 'ours\n' > "$fk/f.txt"; commit "$fk" ours
  git -C "$fk" branch fixture-start   # every test syncs onto its own branch from here
  git -C "$fk" fetch -q --tags origin
  git -C "$fk" config user.name t
  git -C "$fk" config user.email t@t
}

setup() { load common; }

# sync <name> <tag>...: run-sync.sh with no agent on a fresh branch <name> cut
# from the fixture start; outputs land in a directory of the same name.
sync() {
  local out="$BATS_FILE_TMPDIR/$1"
  git -C "$BATS_FILE_TMPDIR/fork" checkout -q -b "$1" fixture-start
  shift
  mkdir -p "$out"
  cd "$BATS_FILE_TMPDIR/fork" || return 1
  run --separate-stderr env SKIP_AGENT=1 REPORT_MD="$out/report.md" OUTPUTS_ENV="$out/out.env" \
    AGENT_REPORT_DIR="$out/agent" "$SCRIPTS/run-sync.sh" "$@"
  assert_success
  ENVF="$(cat "$out/out.env")"
  REPORT="$(cat "$out/report.md")"
}

@test "partial no-key sync: the clean tag is synced, the conflicting one reported missing" {
  sync partial v1.0.1 v1.0.2
  run printf '%s\n' "$ENVF"
  assert_line "synced_tags=v1.0.1"
  assert_line "not_synced_tags=v1.0.2"
  assert_line "incomplete=true"
  assert_line --partial "stop_reason=v1.0.2 has 1 conflicted file(s) and no agent"
  assert_line "unresolved=0"
  assert_line "agent_error=0"
}

@test "partial no-key sync: the PR report says it is partial" {
  sync partial-report v1.0.1 v1.0.2
  run printf '%s\n' "$REPORT"
  assert_output --partial "this PR is partial"
}

@test "complete sync: not incomplete" {
  sync complete v1.0.1
  run printf '%s\n' "$ENVF"
  assert_line "incomplete=false"
  assert_line "not_synced_tags="
}

# --- with a (fake) agent: retries, costs, hard errors -------------------------

# agent_sync <name> <tag>...: like sync, but with the scripted fake agent.
agent_sync() {
  local out="$BATS_FILE_TMPDIR/$1"
  git -C "$BATS_FILE_TMPDIR/fork" checkout -q -b "$1" fixture-start
  shift
  mkdir -p "$out"
  cd "$BATS_FILE_TMPDIR/fork" || return 1
  run --separate-stderr env CLAUDE_BIN="$FAKE_CLAUDE" AGENT_RETRY_DELAY=0 \
    REPORT_MD="$out/report.md" OUTPUTS_ENV="$out/out.env" AGENT_REPORT_DIR="$out/agent" \
    "$SCRIPTS/run-sync.sh" "$@"
  assert_success
  ENVF="$(cat "$out/out.env")"
  REPORT="$(cat "$out/report.md")"
  AGENT_DIR="$out/agent"
}

@test "agent: a transient failure is retried from a pristine conflict, then resolves" {
  make_fake_claude
  # Attempt 1 half-resolves (and even stages) the file, then dies overloaded.
  printf 'printf "half\\n" > f.txt; git add f.txt\n' > "$FAKE_DIR/1.sh"
  fake_answer 1 1 true 0.10 "API Error: 529 Overloaded"
  # Attempt 2 must see the conflict markers again; it resolves and reports.
  cat > "$FAKE_DIR/2.sh" <<'SH'
grep -q '^<<<<<<<' f.txt || { echo "no conflict markers: the retry did not start clean" >&2; exit 3; }
printf 'resolved\n' > f.txt
printf '{"resolutions":[{"file":"f.txt","confidence":"high"}]}\n' > "$AGENT_REPORT_DIR/report-v1.0.2.json"
SH
  fake_answer 2 0 false 1.50 "Resolved f.txt."
  fake_answer 3 0 false 0.25 "impact report"   # the release-impact pass

  agent_sync retry v1.0.1 v1.0.2
  assert_equal "$(fake_calls)" 3
  run printf '%s\n' "$ENVF"
  assert_line "synced_tags=v1.0.1 v1.0.2"
  assert_line "incomplete=false"
  assert_line "agent_error=0"
  assert_line "agent_cost_usd=1.8500"
  assert_line "agent_calls=3"
  assert [ -f "$AGENT_DIR/agent-v1.0.2.try1.log" ]
  assert_equal "$(git -C "$BATS_FILE_TMPDIR/fork" show retry:f.txt)" "resolved"
  run printf '%s\n' "$REPORT"
  assert_output --partial '**Agent cost** (all agent calls, retries included): $1.8500 over 3 calls'
}

@test "agent: a usage limit stops the run once, with the real error, no impact call" {
  make_fake_claude
  fake_answer 1 1 true 0.02 "API Error: 400 You have reached your specified workspace API usage limits. You will regain access on 2026-11-01 at 00:00 UTC."
  agent_sync limit v1.0.1 v1.0.2
  assert_equal "$(fake_calls)" 1
  run printf '%s\n' "$ENVF"
  assert_line "synced_tags=v1.0.1"
  assert_line "agent_error=1"
  assert_line --partial "agent_error_msg=API Error: 400 You have reached your specified workspace API usage limits."
  assert_line "not_synced_tags=v1.0.2"
  assert_line "agent_calls=1"
}

@test "agent: a raised AGENT_TIMEOUT does not crowd out the release-impact report" {
  make_fake_claude
  fake_answer 1 0 false 0.25 "impact report"
  # 40 minutes left: no 150m conflict call would fit, but the 30m report does.
  RUN_DEADLINE=$(( $(date +%s) + 40 * 60 )) AGENT_TIMEOUT=150m agent_sync impact-time v1.0.1
  assert_equal "$(fake_calls)" 1
  run printf '%s\n' "$REPORT"
  refute_output --partial "no time left"
}

@test "agent: IMPACT_MODEL picks the model of the release-impact pass only" {
  make_fake_claude
  printf 'printf "resolved\\n" > f.txt\nprintf %s > "$AGENT_REPORT_DIR/report-v1.0.2.json"\n' \
    "'{\"resolutions\":[{\"file\":\"f.txt\",\"confidence\":\"high\"}]}'" > "$FAKE_DIR/1.sh"
  CLAUDE_MODEL=big IMPACT_MODEL=small agent_sync models v1.0.2
  run cat "$FAKE_DIR/1.args"
  assert_output --partial "--model big"
  run cat "$FAKE_DIR/2.args"
  assert_output --partial "--model small"
}

@test "agent: a retry starts clean even after the agent committed its partial work" {
  make_fake_claude
  # Attempt 1 commits a half resolution (ending the merge), then dies overloaded.
  printf 'printf "half\\n" > f.txt; git add -A; git commit -qm "agent partial"\n' > "$FAKE_DIR/1.sh"
  fake_answer 1 1 true 0 "API Error: 529 Overloaded"
  cat > "$FAKE_DIR/2.sh" <<'SH'
grep -q '^<<<<<<<' f.txt || { echo "no conflict markers: the retry did not start clean" >&2; exit 3; }
printf 'resolved\n' > f.txt
printf '{"resolutions":[{"file":"f.txt","confidence":"high"}]}\n' > "$AGENT_REPORT_DIR/report-v1.0.2.json"
SH
  agent_sync committed v1.0.2
  run printf '%s\n' "$ENVF"
  assert_line "synced_tags=v1.0.2"
  assert_line "agent_error=0"
  run git -C "$BATS_FILE_TMPDIR/fork" log --format=%s committed
  refute_output --partial "agent partial"
}

@test "agent: out of time before a conflicting tag — stops cleanly, outputs written" {
  make_fake_claude
  RUN_DEADLINE=$(( $(date +%s) + 30 )) AGENT_TIMEOUT=60m agent_sync deadline v1.0.1 v1.0.2
  assert_equal "$(fake_calls)" 0
  run printf '%s\n' "$ENVF"
  assert_line "synced_tags=v1.0.1"
  assert_line "not_synced_tags=v1.0.2"
  assert_line "incomplete=true"
  assert_line --partial "stop_reason=the merge step ran out of time before v1.0.2"
  run git -C "$BATS_FILE_TMPDIR/fork" status --porcelain
  assert_output ""
}

@test "agent: a failed attempt's new files are removed before the retry" {
  make_fake_claude
  printf 'printf "scratch\\n" > agent-scratch.txt\n' > "$FAKE_DIR/1.sh"
  fake_answer 1 1 true 0 "API Error: 529 Overloaded"
  cat > "$FAKE_DIR/2.sh" <<'SH'
[ ! -e agent-scratch.txt ] || { echo "the failed attempt's file survived the reset" >&2; exit 3; }
printf 'resolved\n' > f.txt
printf '{"resolutions":[{"file":"f.txt","confidence":"high"}]}\n' > "$AGENT_REPORT_DIR/report-v1.0.2.json"
SH
  agent_sync scratch v1.0.2
  run printf '%s\n' "$ENVF"
  assert_line "agent_error=0"
}

# The run commits with `git add -A` and rolls back with reset --hard + clean,
# so it must never start on a checkout holding someone's local work.
refuses() { # refuses <name>: run-sync.sh must exit 2 and leave the work alone
  git -C "$BATS_FILE_TMPDIR/fork" checkout -q -b "$1" fixture-start
  cd "$BATS_FILE_TMPDIR/fork" || return 1
  run --separate-stderr env SKIP_AGENT=1 REPORT_MD="$BATS_TEST_TMPDIR/r.md" OUTPUTS_ENV="$BATS_TEST_TMPDIR/o.env" \
    AGENT_REPORT_DIR="$BATS_TEST_TMPDIR/agent" "$SCRIPTS/run-sync.sh" v1.0.1
  assert_failure 2
  [[ "$stderr" == *"local changes"* ]]
  assert_equal "$(git rev-parse HEAD)" "$(git rev-parse fixture-start)"
}

@test "refuses a checkout with an untracked file, and leaves it alone" {
  printf 'my notes\n' > "$BATS_FILE_TMPDIR/fork/my-notes.txt"
  refuses dirty-untracked
  assert_equal "$(cat "$BATS_FILE_TMPDIR/fork/my-notes.txt")" "my notes"
  rm -f "$BATS_FILE_TMPDIR/fork/my-notes.txt"
}

@test "refuses a checkout with a tracked edit, and leaves it alone" {
  git -C "$BATS_FILE_TMPDIR/fork" checkout -q -b dirty-tracked-base fixture-start
  printf 'local edit\n' > "$BATS_FILE_TMPDIR/fork/g.txt"
  refuses dirty-tracked
  assert_equal "$(cat "$BATS_FILE_TMPDIR/fork/g.txt")" "local edit"
  git -C "$BATS_FILE_TMPDIR/fork" checkout -q -- g.txt
}

@test "agent: a checkout that cannot be restored stops the run — no retry, no outputs" {
  make_fake_claude
  # The interrupted agent leaves an index.lock behind, as a killed git would.
  printf 'touch .git/index.lock\n' > "$FAKE_DIR/1.sh"
  fake_answer 1 1 true 0 "API Error: 529 Overloaded"
  git -C "$BATS_FILE_TMPDIR/fork" checkout -q -b locked fixture-start
  cd "$BATS_FILE_TMPDIR/fork" || return 1
  run --separate-stderr env CLAUDE_BIN="$FAKE_CLAUDE" AGENT_RETRY_DELAY=0 \
    REPORT_MD="$BATS_TEST_TMPDIR/r.md" OUTPUTS_ENV="$BATS_TEST_TMPDIR/o.env" AGENT_REPORT_DIR="$BATS_TEST_TMPDIR/agent" \
    "$SCRIPTS/run-sync.sh" v1.0.2
  rm -f .git/index.lock; git merge --abort 2>/dev/null || true; git reset -q --hard fixture-start
  assert_failure 3
  [[ "$stderr" == *"could not restore the checkout"* ]]
  assert_equal "$(fake_calls)" 1
  assert [ ! -e "$BATS_TEST_TMPDIR/o.env" ]
}

@test "agent: a call that reported no cost makes the report's total a lower bound" {
  make_fake_claude
  printf 'Killed\n' > "$FAKE_DIR/1.out"; echo 137 > "$FAKE_DIR/1.rc"
  agent_sync nocost v1.0.2
  run printf '%s\n' "$ENVF"
  assert_line "agent_cost_unknown_calls=1"
  run printf '%s\n' "$REPORT"
  assert_output --partial "**Agent cost** (all agent calls, retries included): unknown — the only call reported no cost"
}

@test "the run's size comes from the newest tag merged, not the last one processed" {
  # An explicit list in the wrong order: v1.0.0 is processed last ("Already up
  # to date") but v1.0.1 is the newest merged.
  FROM_TAG=v1.0.0 sync order v1.0.1 v1.0.0
  run printf '%s\n' "$ENVF"
  assert_line "last_committed=v1.0.0"
  assert_line "newest_synced=v1.0.1"
  assert_line "from_tag=v1.0.0"
  assert_line "bump_level=patch"
}
