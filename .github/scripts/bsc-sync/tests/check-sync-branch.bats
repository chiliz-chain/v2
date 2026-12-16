#!/usr/bin/env bats
# check-sync-branch.sh: what the deliver job refuses to push.

setup() {
  load common
  REPO="$BATS_TEST_TMPDIR/repo"
  git init -q "$REPO"; cd "$REPO" || return 1
  commit() { git -c user.name=t -c user.email=t@t commit -q "$@"; }
  mkdir -p .github/workflows .github/bsc-sync
  echo base > a.txt; echo 'on: push' > .github/workflows/ours.yml
  git add -A && commit -m base
  BASE="$(git rev-parse HEAD)"
  git checkout -q -b bsc-sync/run-1-1
}

c() { git -c user.name=t -c user.email=t@t commit -q "$@"; }
check() { run --separate-stderr "$SCRIPTS/check-sync-branch.sh" "$BASE" bsc-sync/run-1-1; }

@test "a normal sync (code + last-synced-tag) may be pushed" {
  echo merged > a.txt; echo v1.8.1 > .github/bsc-sync/last-synced-tag
  git add -A && c -m sync
  check
  assert_success
  assert_output ok
}

@test "a new workflow on the branch is refused, and named" {
  echo 'on: push' > .github/workflows/validate_pr.yml
  git add -A && c -m "upstream workflow"
  check
  assert_failure
  assert_output --partial "changes 1 file(s) under .github/workflows/"
  [[ "$stderr" == *".github/workflows/validate_pr.yml"* ]]
}

@test "an edited or deleted workflow is refused too" {
  git rm -q .github/workflows/ours.yml && c -m "drop workflow"
  check
  assert_failure
}

@test "a branch that does not descend from the start commit is refused" {
  git checkout -q --orphan bsc-sync/run-1-1-orphan
  git rm -rqf . && echo x > x.txt && git add x.txt && c -m orphan
  git branch -f bsc-sync/run-1-1 HEAD
  check
  assert_failure
  assert_output --partial "does not descend from the run's start commit"
}
