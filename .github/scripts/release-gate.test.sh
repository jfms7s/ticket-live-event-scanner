#!/usr/bin/env bash
# Tests for release-gate.sh. Builds throwaway git repositories in a temp
# directory (a bare `origin` plus a clone standing in for the CI checkout) and
# runs the gate against them. Needs only bash and git; touches no network.
#
#   bash .github/scripts/release-gate.test.sh
set -euo pipefail

gate="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/release-gate.sh"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

# Keep the user's and the system's git config (signing, hooks, default
# branch) out of the throwaway repositories.
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
export GIT_AUTHOR_NAME=test GIT_AUTHOR_EMAIL=test@example.invalid
export GIT_COMMITTER_NAME=test GIT_COMMITTER_EMAIL=test@example.invalid
unset GATE_EVENT GATE_REF GATE_SHA

failures=0

# commit <repo> <message>: make an empty commit, print its SHA.
commit() {
  git -C "$1" commit --quiet --allow-empty -m "$2"
  git -C "$1" rev-parse HEAD
}

# run_gate <checkout> <event> <ref> <sha>: run the gate, keep its output.
run_gate() {
  (
    cd "$1"
    GATE_EVENT="$2" GATE_REF="$3" GATE_SHA="$4" "$gate"
  ) >"$tmp/out" 2>&1
}

expect_pass() {
  local name="$1"
  shift
  if run_gate "$@"; then
    echo "ok   - $name"
  else
    echo "FAIL - $name (expected pass)"
    sed 's/^/       /' "$tmp/out"
    failures=$((failures + 1))
  fi
}

expect_fail() {
  local name="$1"
  shift
  if run_gate "$@"; then
    echo "FAIL - $name (expected the gate to refuse)"
    sed 's/^/       /' "$tmp/out"
    failures=$((failures + 1))
  else
    echo "ok   - $name"
  fi
}

# origin: main has A <- C; branch side forks from A with B (not on main).
git init --quiet --bare -b main "$tmp/origin.git"
git init --quiet -b main "$tmp/dev"
git -C "$tmp/dev" remote add origin "$tmp/origin.git"
on_main="$(commit "$tmp/dev" A)"
git -C "$tmp/dev" checkout --quiet -b side
off_main="$(commit "$tmp/dev" B)"
git -C "$tmp/dev" checkout --quiet main
main_tip="$(commit "$tmp/dev" C)"
git -C "$tmp/dev" tag -a v1.0.0 -m v1.0.0 "$on_main"
git -C "$tmp/dev" push --quiet origin main side v1.0.0

# fresh_checkout <name>: a full clone of origin with every branch fetched,
# like actions/checkout with fetch-depth: 0.
fresh_checkout() {
  git clone --quiet "$tmp/origin.git" "$tmp/$1"
  git -C "$tmp/$1" fetch --quiet origin '+refs/heads/*:refs/remotes/origin/*'
  echo "$tmp/$1"
}

ci="$(fresh_checkout ci)"
expect_pass "tag on a main commit passes" "$ci" push refs/tags/v1.0.0 "$on_main"
expect_pass "tag on the tip of main passes" "$ci" push refs/tags/v1.1.0 "$main_tip"
expect_pass "annotated tag object SHA is peeled to its commit" \
  "$ci" push refs/tags/v1.0.0 "$(git -C "$ci" rev-parse refs/tags/v1.0.0)"
expect_fail "tag on an off-main commit fails" "$ci" push refs/tags/v2.0.0 "$off_main"
expect_fail "push of a non-v tag fails" "$ci" push refs/tags/release-1 "$on_main"
expect_fail "push of a branch fails" "$ci" push refs/heads/main "$on_main"
expect_fail "unknown commit fails" "$ci" push refs/tags/v3.0.0 \
  0123456789abcdef0123456789abcdef01234567
expect_fail "other events fail" "$ci" pull_request refs/heads/main "$on_main"
expect_fail "missing event fails" "$ci" "" refs/tags/v1.0.0 "$on_main"
expect_fail "missing ref fails" "$ci" push "" "$on_main"
expect_fail "missing sha fails" "$ci" push refs/tags/v1.0.0 ""

expect_pass "dispatch from main passes" "$ci" workflow_dispatch refs/heads/main "$main_tip"
expect_fail "dispatch from a non-main branch fails" \
  "$ci" workflow_dispatch refs/heads/side "$off_main"
expect_fail "dispatch from a non-main branch fails even on a main commit" \
  "$ci" workflow_dispatch refs/heads/side "$on_main"
expect_fail "dispatch from a tag ref fails" \
  "$ci" workflow_dispatch refs/tags/v1.0.0 "$on_main"

# A tag literally named origin/main on the off-main commit. The short name
# `origin/main` resolves to it (refs/tags is searched before refs/remotes), so
# a check written with the short name would pass; the gate must not.
shadow="$(fresh_checkout shadow)"
git -C "$shadow" tag origin/main "$off_main"
if git -C "$shadow" merge-base --is-ancestor "$off_main" origin/main 2>/dev/null; then
  echo "ok   - (setup) the short name origin/main is shadowed by the tag"
else
  echo "FAIL - (setup) the origin/main tag does not shadow the short name"
  failures=$((failures + 1))
fi
expect_fail "a tag named origin/main does not fool the gate" \
  "$shadow" push refs/tags/v2.0.0 "$off_main"
expect_pass "a tag named origin/main does not break an on-main tag" \
  "$shadow" push refs/tags/v1.0.0 "$on_main"

# A remote-tracking ref already pointing at the off-main commit is refreshed
# by the gate's forced fetch, not trusted.
stale="$(fresh_checkout stale)"
git -C "$stale" update-ref refs/remotes/origin/main "$off_main"
expect_fail "a stale refs/remotes/origin/main is re-fetched" \
  "$stale" push refs/tags/v2.0.0 "$off_main"

# Fail closed when origin has no main to compare against.
git init --quiet --bare -b trunk "$tmp/nomain.git"
git -C "$tmp/dev" push --quiet "$tmp/nomain.git" main:trunk side
nomain="$tmp/nomain"
git clone --quiet "$tmp/nomain.git" "$nomain"
git -C "$nomain" fetch --quiet origin '+refs/heads/*:refs/remotes/origin/*'
expect_fail "origin without main fails closed" "$nomain" push refs/tags/v1.0.0 "$on_main"

# Fail closed when there is no origin remote at all.
noremote="$tmp/noremote"
git clone --quiet "$tmp/origin.git" "$noremote"
git -C "$noremote" remote remove origin
expect_fail "checkout without an origin remote fails closed" \
  "$noremote" push refs/tags/v1.0.0 "$on_main"

if ((failures > 0)); then
  echo "$failures release-gate test(s) failed" >&2
  exit 1
fi
echo "all release-gate tests passed"
