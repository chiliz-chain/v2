#!/usr/bin/env bats
# assert-no-credentials.sh: no stored credential readable in the sync checkout.

setup() {
  load common
  # Only this test's own config counts: not the developer's global or system one.
  export GIT_CONFIG_GLOBAL="$BATS_TEST_TMPDIR/global.gitconfig" GIT_CONFIG_NOSYSTEM=1
  : > "$GIT_CONFIG_GLOBAL"
  REPO="$BATS_TEST_TMPDIR/repo"
  git init -q "$REPO"
}

check() { run "$SCRIPTS/assert-no-credentials.sh" "$REPO"; }

@test "a clean checkout passes" {
  check
  assert_success
  assert_output "No stored git credentials in this checkout."
}

@test "a persisted checkout token (extraheader) fails, without printing it" {
  git -C "$REPO" config http.https://github.com/.extraheader "AUTHORIZATION: basic SECRET"
  check
  assert_failure
  assert_output --partial "http.https://github.com/.extraheader"
  refute_output --partial "SECRET"
}

@test "an extraheader in the global config fails too (it is always sent)" {
  git config --global http.https://github.com/.extraheader "AUTHORIZATION: basic SECRET"
  check
  assert_failure
}

@test "an includeIf credentials file (newer checkout) fails" {
  git -C "$REPO" config "includeIf.gitdir:$REPO/.git.path" "$BATS_TEST_TMPDIR/creds.config"
  check
  assert_failure
  assert_output --partial "includeif"
}

@test "a credential helper configured for the repo fails" {
  git -C "$REPO" config credential.helper store
  check
  assert_failure
  assert_output --partial "credential.helper"
}

@test "a global credential helper with nothing stored is not flagged" {
  git config --global credential.helper osxkeychain
  check
  assert_success
}
