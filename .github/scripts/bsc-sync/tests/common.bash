# Shared setup for the BSC upstream-sync helper tests (COR-380).
#
# Run all of them:   bats .github/scripts/bsc-sync/tests
# Run some of them:  bats --filter 'partial' .github/scripts/bsc-sync/tests
#
# Needs bats-core with the bats-support and bats-assert libraries, plus git, jq
# and python3. No network, no GitHub, no Slack, no Linear. CI installs bats
# through bats-core/bats-action (lint.yml); locally:
#   brew install bats-core
#   brew tap bats-core/bats-core && brew install bats-support bats-assert

# bats_load_library searches BATS_LIB_PATH. The action installs into /usr/lib;
# Homebrew into <prefix>/lib. Search both so the same files run anywhere.
BATS_LIB_PATH="${BATS_LIB_PATH:+$BATS_LIB_PATH:}/usr/lib:/opt/homebrew/lib:/usr/local/lib"
bats_require_minimum_version 1.5.0   # run --separate-stderr
bats_load_library bats-support
bats_load_library bats-assert

# The scripts under test.
SCRIPTS="$(cd "$BATS_TEST_DIRNAME/.." && pwd)"

# Run a script with ONLY the given variables set, as a workflow step would see
# them: anything inherited from the developer's shell could mask an unset-var
# bug that `set -u` would hit in CI.
run_clean() { # run_clean <script> [VAR=value ...]
  local script="$1"; shift
  run env -i PATH="$PATH" "$@" "$SCRIPTS/$script"
}

# --- a scripted stand-in for the Claude Code CLI ------------------------------
# make_fake_claude: creates $FAKE_DIR and $FAKE_CLAUDE. Call N of the fake plays
# answer N, set up with fake_answer; an unset answer is a cheap success. Each
# call records its stdin (N.prompt) and arguments (N.args), and $FAKE_DIR/count
# holds the number of calls.
make_fake_claude() {
  FAKE_DIR="$BATS_TEST_TMPDIR/fake-claude"
  FAKE_CLAUDE="$FAKE_DIR/claude"
  mkdir -p "$FAKE_DIR"
  cat > "$FAKE_CLAUDE" <<'FAKE'
#!/usr/bin/env bash
dir="$(cd "$(dirname "$0")" && pwd)"
n=$(( $(cat "$dir/count" 2>/dev/null || echo 0) + 1 ))
echo "$n" > "$dir/count"
cat > "$dir/$n.prompt"
printf '%s\n' "$*" > "$dir/$n.args"
# shellcheck disable=SC1090
[ -f "$dir/$n.sh" ] && . "$dir/$n.sh"
if [ -f "$dir/$n.out" ]; then cat "$dir/$n.out"
else printf '{"type":"result","is_error":false,"result":"done","total_cost_usd":0.01}\n'; fi
[ -f "$dir/$n.err" ] && cat "$dir/$n.err" >&2
exit "$(cat "$dir/$n.rc" 2>/dev/null || echo 0)"
FAKE
  chmod +x "$FAKE_CLAUDE"
  export FAKE_DIR FAKE_CLAUDE
}

# fake_answer <n> <exit-code> <is_error> <cost> <result-text>
fake_answer() {
  jq -nc --argjson e "$3" --argjson c "$4" --arg r "$5" \
    '{type: "result", is_error: $e, result: $r, total_cost_usd: $c}' > "$FAKE_DIR/$1.out"
  echo "$2" > "$FAKE_DIR/$1.rc"
}

# fake_calls: how many times the fake was called.
fake_calls() { cat "$FAKE_DIR/count" 2>/dev/null || echo 0; }
