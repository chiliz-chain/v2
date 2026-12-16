#!/usr/bin/env bats
# bump-level.sh: sizing the jump between the last-synced tag and a new one.

setup() { load common; }

bump() { run "$SCRIPTS/bump-level.sh" "$1" "$2"; assert_success; }

@test "v1.7.8 -> v1.8.1 is minor (the COR-380 case)" { bump v1.7.8 v1.8.1; assert_output minor; }
@test "v1.7.7 -> v1.7.8 is patch"                    { bump v1.7.7 v1.7.8; assert_output patch; }
@test "v1.8.1 -> v2.0.0 is major"                    { bump v1.8.1 v2.0.0; assert_output major; }
@test "v1.7.8 -> v1.8.0-alpha is minor"              { bump v1.7.8 v1.8.0-alpha; assert_output minor; }
@test "v1.8.0-alpha -> v1.8.0 is patch"              { bump v1.8.0-alpha v1.8.0; assert_output patch; }
@test "same tag is none"                             { bump v1.7.8 v1.7.8; assert_output none; }
@test "older minor line is none"                     { bump v1.8.1 v1.7.8; assert_output none; }
@test "older patch on the same line is none"         { bump v1.7.8 v1.7.7; assert_output none; }
@test "a later pre-release of the same version is patch" { bump v1.8.0-alpha v1.8.0-beta; assert_output patch; }
@test "an earlier pre-release of the same version is none" { bump v1.8.0-beta v1.8.0-alpha; assert_output none; }
@test "release -> its own pre-release is none"       { bump v1.8.0 v1.8.0-alpha; assert_output none; }
@test "a tag that does not parse is unknown"         { bump main v1.8.1; assert_output unknown; }

@test "wrong argument count is a usage error" {
  run "$SCRIPTS/bump-level.sh" v1.7.8
  assert_failure 2
}
