#!/usr/bin/env bats
# verify-merge.sh: the build + smoke-test verdict appended to the sync report.
# A fake `go` plays the build and the test run; each test sets what it prints.

setup() {
  load common
  BIN="$BATS_TEST_TMPDIR/bin"
  mkdir -p "$BIN"
  # go build: exits $FAKE_BUILD_RC, printing $FAKE_BUILD_OUT.
  # go test: records its arguments, prints $FAKE_TEST_OUT (a file), exits $FAKE_TEST_RC.
  cat > "$BIN/go" <<'GO'
#!/usr/bin/env bash
case "$1" in
  build) [ -n "${FAKE_BUILD_OUT:-}" ] && printf '%s\n' "$FAKE_BUILD_OUT"; exit "${FAKE_BUILD_RC:-0}" ;;
  test)  printf '%s\n' "$*" > "$FAKE_GO_ARGS"
         [ -n "${FAKE_TEST_OUT:-}" ] && cat "$FAKE_TEST_OUT"; exit "${FAKE_TEST_RC:-0}" ;;
esac
GO
  chmod +x "$BIN/go"
  REPORT="$BATS_TEST_TMPDIR/report.md"
  GENV="$BATS_TEST_TMPDIR/github_env"
  : > "$REPORT"; : > "$GENV"
  export FAKE_GO_ARGS="$BATS_TEST_TMPDIR/go-test.args"
}

verify() { # verify [VAR=value ...]
  run env -i PATH="$BIN:$PATH" REPORT_MD="$REPORT" GITHUB_ENV="$GENV" FAKE_GO_ARGS="$FAKE_GO_ARGS" \
    "$@" "$SCRIPTS/verify-merge.sh"
}

test_output() { # test_output <lines...>: what the fake `go test` prints
  printf '%s\n' "$@" > "$BATS_TEST_TMPDIR/test.out"
  echo "FAKE_TEST_OUT=$BATS_TEST_TMPDIR/test.out"
}

@test "default smoke set is the whole CLAUDE.md minimum, replay fixtures included" {
  verify "$(test_output 'ok  	github.com/ethereum/go-ethereum/params	1.0s')"
  assert_success
  run cat "$FAKE_GO_ARGS"
  assert_output --partial "./consensus/parlia/... ./core/vm/... ./params/... ./config/... ./internal/replay/..."
  assert_output --partial "-timeout 20m"
}

@test "build and tests pass: green verdict, verify_status=pass" {
  verify "$(test_output 'ok  	github.com/ethereum/go-ethereum/params	1.0s')"
  assert_success
  run cat "$GENV"
  assert_output "verify_status=pass"
  run cat "$REPORT"
  assert_line --partial '🟢 Smoke set passed'
  # The scope note is plain text: backticks in it must reach the report, not
  # run as commands while it is written.
  assert_line --partial '`consensus/parlia`, `core/vm`, `params`, `config` and `internal/replay` (`TestReplayFixtures`)'
}

@test "failing test: named in the report, verify_status=fail" {
  verify FAKE_TEST_RC=1 "$(test_output \
    '--- FAIL: TestReplayFixtures (2.00s)' \
    'FAIL' \
    'FAIL	github.com/ethereum/go-ethereum/internal/replay	2.1s')"
  assert_success
  assert_output --partial "::error::Sync verification FAILED"
  run cat "$GENV"
  assert_output "verify_status=fail"
  run cat "$REPORT"
  assert_line --partial '🔴 **Smoke tests FAILED**'
  assert_line '- `TestReplayFixtures`'
}

@test "crashed test binary: UNVERIFIED, not a known failure" {
  verify FAKE_TEST_RC=1 "$(test_output \
    'panic: runtime error: invalid memory address' \
    'FAIL	github.com/ethereum/go-ethereum/consensus/parlia	0.4s')"
  assert_success
  run cat "$GENV"
  assert_output "verify_status=unverified"
  run cat "$REPORT"
  assert_line --partial 'UNVERIFIED'
  assert_line '- `github.com/ethereum/go-ethereum/consensus/parlia (test binary crashed)`'
  assert_line --partial 'First crash: `panic: runtime error: invalid memory address`'
}

@test "build failure: tests not run, verify_status=fail" {
  verify FAKE_BUILD_RC=1 "FAKE_BUILD_OUT=core/vm/evm.go:12: undefined: precompileOrHook"
  assert_success
  [ ! -e "$FAKE_GO_ARGS" ]
  run cat "$GENV"
  assert_output "verify_status=fail"
  run cat "$REPORT"
  assert_line --partial 'FAILED** — the merged tree does not compile'
  assert_line 'core/vm/evm.go:12: undefined: precompileOrHook'
  assert_line 'Tests were not run. **Do not merge until this builds.**'
}
