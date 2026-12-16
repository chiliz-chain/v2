#!/usr/bin/env bats
# detect-new-tags.sh against a throwaway upstream repo.

setup_file() {
  # Every test in this file works in one shared fixture checkout (branches,
  # last-synced-tag), so they must not run concurrently under `bats --jobs`.
  export BATS_NO_PARALLELIZE_WITHIN_FILE=true
  local up="$BATS_FILE_TMPDIR/upstream"
  git init -q "$up"
  for t in v1.7.7 v1.7.8 v1.8.0-alpha v1.8.1 v2.0.0 v2.0.1; do
    git -C "$up" -c user.name=t -c user.email=t@t commit -q --allow-empty -m "$t"
    git -C "$up" tag "$t"
  done
  git clone -q "$up" "$BATS_FILE_TMPDIR/fork"
  mkdir -p "$BATS_FILE_TMPDIR/fork/.github/bsc-sync"
}

setup() { load common; }

# detect <last-synced>: stdout as one line in $output; held tags in $BATS_TEST_TMPDIR/major
detect() {
  printf '%s\n' "$1" > "$BATS_FILE_TMPDIR/fork/.github/bsc-sync/last-synced-tag"
  cd "$BATS_FILE_TMPDIR/fork" || return 1
  run --separate-stderr env BSC_REMOTE=origin MAJOR_TAGS_FILE="$BATS_TEST_TMPDIR/major" \
    "$SCRIPTS/detect-new-tags.sh"
  assert_success
  output="$(printf '%s\n' "$output" | paste -sd' ' -)"
}

@test "from v1.7.8: syncs the new minor line, holds the major" {
  detect v1.7.8
  assert_output "v1.8.1"
  assert_equal "$(paste -sd' ' "$BATS_TEST_TMPDIR/major")" "v2.0.0 v2.0.1"
}

@test "from v1.7.7: patch then minor, pre-releases skipped" {
  detect v1.7.7
  assert_output "v1.7.8 v1.8.1"
}

@test "from the newest tag: nothing to sync" {
  detect v2.0.1
  assert_output ""
}
