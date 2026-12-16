#!/usr/bin/env bats
# save-bundle.sh: an undelivered merge survives as a bundle in the artifact.

setup() {
  load common
  REPO="$BATS_TEST_TMPDIR/repo"
  git init -q "$REPO"
  cd "$REPO" || return 1
  git -c user.name=t -c user.email=t@t commit -q --allow-empty -m base
  BASE_SHA="$(git rev-parse HEAD)"
  git branch -q develop-at-start
  git checkout -q -b bsc-sync/run-1-1
}

commit() { git -c user.name=t -c user.email=t@t commit -q --allow-empty -m "$1"; }

@test "merged commits are bundled and recoverable into a clone that has the base" {
  commit "merge bsc v1.8.1"; commit "chore(bsc-sync): advance last-synced tag"
  tip="$(git rev-parse HEAD)"
  run "$SCRIPTS/save-bundle.sh" "$BATS_TEST_TMPDIR/sync.bundle" bsc-sync/run-1-1 "$BASE_SHA"
  assert_success
  assert_line --partial "Saved bsc-sync/run-1-1 (2 commit(s)"
  assert_line "Recover: git fetch sync.bundle bsc-sync/run-1-1:bsc-sync/run-1-1"

  # Recover it the way the Slack message says, in a clone that only has the
  # base (as a developer's clone of develop would): the merged commits must
  # come from the bundle, not be there already.
  git clone -q --no-local --single-branch --branch develop-at-start "$REPO" "$BATS_TEST_TMPDIR/clone"
  cd "$BATS_TEST_TMPDIR/clone" || return 1
  run git cat-file -e "$tip"
  assert_failure
  cp "$BATS_TEST_TMPDIR/sync.bundle" .
  git fetch -q sync.bundle bsc-sync/run-1-1:bsc-sync/run-1-1
  assert_equal "$(git rev-parse bsc-sync/run-1-1)" "$tip"
}

@test "nothing merged: no bundle, still succeeds" {
  run "$SCRIPTS/save-bundle.sh" "$BATS_TEST_TMPDIR/sync.bundle" bsc-sync/run-1-1 "$BASE_SHA"
  assert_success
  assert_output --partial "Nothing to save"
  assert [ ! -e "$BATS_TEST_TMPDIR/sync.bundle" ]
}

@test "wrong argument count is a usage error" {
  run "$SCRIPTS/save-bundle.sh" only-one
  assert_failure 2
}
