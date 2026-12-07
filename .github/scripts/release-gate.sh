#!/usr/bin/env bash
# Release gate for .github/workflows/build-push.yml: refuse to build or push an
# image unless the commit is on main.
#
#   push of a v* tag    -> the tagged commit must be an ancestor of main
#   workflow_dispatch   -> the run must be started from refs/heads/main
#   any other event     -> refused
#
# Inputs (environment, set by the workflow from the github context):
#   GATE_EVENT  github.event_name
#   GATE_REF    github.ref
#   GATE_SHA    github.sha
#
# Run from the root of a full-depth checkout whose `origin` remote is the
# repository. It fetches main itself into refs/remotes/origin/main (forced, so
# a stale or planted ref is overwritten) and always names that ref in full: a
# tag called `origin/main` would otherwise shadow the short name. Every
# failure, including a missing ref or an unknown commit, exits non-zero.
set -euo pipefail

main_ref=refs/remotes/origin/main

fail() {
  echo "release gate: $*" >&2
  exit 1
}

event="${GATE_EVENT:-}"
ref="${GATE_REF:-}"
sha="${GATE_SHA:-}"

[[ -n "$event" ]] || fail "GATE_EVENT is not set"
[[ -n "$ref" ]] || fail "GATE_REF is not set"
[[ -n "$sha" ]] || fail "GATE_SHA is not set"

case "$event" in
  push)
    [[ "$ref" == refs/tags/v* ]] || fail "push of $ref is not a v* tag"
    ;;
  workflow_dispatch)
    [[ "$ref" == refs/heads/main ]] ||
      fail "workflow_dispatch must run from refs/heads/main, not $ref"
    ;;
  *)
    fail "event $event is not a release trigger"
    ;;
esac

git fetch --no-tags --quiet origin "+refs/heads/main:$main_ref" ||
  fail "could not fetch main from origin"
git show-ref --verify --quiet "$main_ref" || fail "$main_ref does not exist"

commit="$(git rev-parse --verify --quiet "$sha^{commit}")" ||
  fail "$sha is not a commit in this checkout"

if git merge-base --is-ancestor "$commit" "$main_ref"; then
  echo "release gate: $commit ($ref) is on main"
else
  fail "$commit ($ref) is not on main; tag a commit on main"
fi
