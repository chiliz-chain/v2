#!/usr/bin/env bats
# newest-tag.sh: the newest of a tag list, whatever order it was typed in.

setup() { load common; }

newest() { run "$SCRIPTS/newest-tag.sh" "$@"; assert_success; }

@test "an explicit list in the wrong order (Giorgi's v1.8.1 v1.7.9)" { newest v1.8.1 v1.7.9; assert_output v1.8.1; }
@test "ascending order"                          { newest v1.7.8 v1.7.9 v1.8.1; assert_output v1.8.1; }
@test "a release beats its own pre-release"      { newest v1.8.0 v1.8.0-alpha; assert_output v1.8.0; }
@test "the later of two pre-releases"            { newest v1.8.0-alpha v1.8.0-beta; assert_output v1.8.0-beta; }
@test "a single tag"                             { newest v1.7.8; assert_output v1.7.8; }
@test "no tags is a usage error" {
  run "$SCRIPTS/newest-tag.sh"
  assert_failure 2
}
