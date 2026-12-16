#!/usr/bin/env bats
# open-sync-prs.sh: which open PRs are sync PRs, optionally not this run's own.

setup() {
  load common
  PRS='[{"url":"https://x/pull/1","headRefName":"bsc-sync/run-99-1"},
        {"url":"https://x/pull/2","headRefName":"bsc-sync/run-5-1"},
        {"url":"https://x/pull/3","headRefName":"feature/bsc-sync"}]'
}

@test "lists every open bsc-sync/* PR (the re-run guard: includes this run's)" {
  run bash -c 'printf "%s" "$1" | "$2"' _ "$PRS" "$SCRIPTS/open-sync-prs.sh"
  assert_success
  assert_output "https://x/pull/1 https://x/pull/2"
}

@test "--exclude-prefix drops this run's own PR (the retry advice)" {
  run bash -c 'printf "%s" "$1" | "$2" --exclude-prefix bsc-sync/run-99-' _ "$PRS" "$SCRIPTS/open-sync-prs.sh"
  assert_success
  assert_output "https://x/pull/2"
}

@test "none open: empty output" {
  run bash -c 'printf "[]" | "$1"' _ "$SCRIPTS/open-sync-prs.sh"
  assert_success
  assert_output ""
}
