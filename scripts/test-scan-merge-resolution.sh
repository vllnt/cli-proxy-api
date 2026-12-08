#!/usr/bin/env bash
#
# test-scan-merge-resolution.sh — success and failure paths of
# scan-merge-resolution.sh in throwaway repositories. Needs gitleaks on PATH.
# The fake token is random per run and never written to this file.

set -u

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SCRIPT="$ROOT/scripts/scan-merge-resolution.sh"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

failures=0
LAST_OUTPUT=""

# A GitHub-token-shaped string that gitleaks flags; the prefix is split so the
# source never contains a token-shaped literal.
token() { printf '%s_%s' "gh""p" "$(LC_ALL=C tr -dc 'A-Za-z0-9' < /dev/urandom | head -c 36)"; }

# new_repo <name>: repo with conf.txt on main, plus an "up" branch that changes
# line 2 (the upstream side). Sets REPO, BASE and UPSTREAM_TIP.
new_repo() {
  REPO="$WORK/$1"
  git init -q -b main "$REPO"
  git -C "$REPO" config user.email "123+tester@users.noreply.github.com"
  git -C "$REPO" config user.name tester
  git -C "$REPO" config commit.gpgsign false
  printf 'a\nb\nc\n' > "$REPO/conf.txt"
  git -C "$REPO" add conf.txt
  git -C "$REPO" commit -q -m base
  BASE="$(git -C "$REPO" rev-parse HEAD)"
  git -C "$REPO" switch -q -c up
}

# check <name> <expected-exit> <range> [<exclude>]; output in LAST_OUTPUT.
check() {
  local name="$1" expected="$2"; shift 2
  LAST_OUTPUT="$(cd "$REPO" && bash "$SCRIPT" "$@" 2>&1)"
  local status=$?
  if [[ "$status" != "$expected" ]]; then
    printf 'FAIL %s: expected exit %s, got %s\n%s\n' "$name" "$expected" "$status" "$LAST_OUTPUT" >&2
    failures=$((failures + 1))
    return 1
  fi
  printf 'OK    %s\n' "$name"
}

# 1. Conflict resolution that only reuses parent lines is clean.
new_repo clean
printf 'a\nUP\nc\n' > "$REPO/conf.txt"; git -C "$REPO" commit -q -am "upstream change"
UP="$(git -C "$REPO" rev-parse HEAD)"
git -C "$REPO" switch -q main
printf 'a\nFORK\nc\n' > "$REPO/conf.txt"; git -C "$REPO" commit -q -am "fork change"
git -C "$REPO" merge -q up >/dev/null 2>&1
printf 'a\nUP\nFORK\nc\n' > "$REPO/conf.txt"; git -C "$REPO" add conf.txt
git -C "$REPO" commit -q -m "sync"
check "resolution reusing parent lines passes" 0 "$BASE..HEAD" "$UP"

# 2. A secret first introduced by the resolution (in neither parent) fails and
#    is not printed.
new_repo secret
printf 'a\nUP\nc\n' > "$REPO/conf.txt"; git -C "$REPO" commit -q -am "upstream change"
UP="$(git -C "$REPO" rev-parse HEAD)"
git -C "$REPO" switch -q main
printf 'a\nFORK\nc\n' > "$REPO/conf.txt"; git -C "$REPO" commit -q -am "fork change"
git -C "$REPO" merge -q up >/dev/null 2>&1
SECRET="$(token)"
printf 'a\nresolved\nkey=%s\nc\n' "$SECRET" > "$REPO/conf.txt"; git -C "$REPO" add conf.txt
git -C "$REPO" commit -q -m "sync"
merge_short="$(git -C "$REPO" rev-parse --short HEAD)"
check "secret added by the resolution fails" 1 "$BASE..HEAD" "$UP"
grep -qF -- "$merge_short" <<< "$LAST_OUTPUT" || { echo "FAIL merge sha not reported" >&2; failures=$((failures + 1)); }
if grep -qF -- "$SECRET" <<< "$LAST_OUTPUT"; then
  echo "FAIL output leaked the token (value withheld)" >&2
  failures=$((failures + 1))
fi

# 3. A secret that arrives only via the upstream side (clean merge, no
#    conflict) is upstream's and is not rescanned here.
new_repo upstream-secret
printf 'a\nb\nc\nkey=%s\n' "$(token)" > "$REPO/conf.txt"; git -C "$REPO" commit -q -am "upstream change"
UP="$(git -C "$REPO" rev-parse HEAD)"
git -C "$REPO" switch -q main
printf 'x\n' > "$REPO/other.txt"; git -C "$REPO" add other.txt; git -C "$REPO" commit -q -m "fork change"
git -C "$REPO" merge -q --no-edit up >/dev/null 2>&1
check "secret taken verbatim from upstream is not rescanned" 0 "$BASE..HEAD" "$UP"

# 4. Without an exclusion, a merge in the range is scanned the same way.
check "no exclude argument still scans merges" 0 "$BASE..HEAD"

# 5. A merge reachable from the exclusion is skipped, even with a secret in it.
new_repo excluded
printf 'a\nUP\nc\n' > "$REPO/conf.txt"; git -C "$REPO" commit -q -am "upstream change"
git -C "$REPO" switch -q main
printf 'a\nFORK\nc\n' > "$REPO/conf.txt"; git -C "$REPO" commit -q -am "fork change"
git -C "$REPO" merge -q up >/dev/null 2>&1
printf 'a\nresolved\nkey=%s\nc\n' "$(token)" > "$REPO/conf.txt"; git -C "$REPO" add conf.txt
git -C "$REPO" commit -q -m "merge that upstream also contains"
check "merge reachable from the exclusion is skipped" 0 "$BASE..HEAD" "$(git -C "$REPO" rev-parse HEAD)"

# 6. A bad range is an error, never a clean pass.
check "invalid range is an error" 128 "not-a-rev-xyz..HEAD"

if [[ "$failures" -ne 0 ]]; then
  echo "FAILED $failures test(s)" >&2
  exit 1
fi
echo "All scan-merge-resolution tests passed."
exit 0
