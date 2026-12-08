#!/usr/bin/env bash
#
# scan-merge-resolution.sh <rev-range> [<exclude-rev>]
#
# Secret-scan the content that merge commits in <rev-range> add on their own.
#
# Why: gitleaks' git mode runs `git log -p`, which prints no diff for a merge
# commit, so a conflict resolution (or any other content a merge adds) is never
# scanned. `--log-opts=-m` would scan it, but against each parent, which pulls
# every line of a parent's side (for an upstream sync: all of upstream) back in.
#
# What: for each merge in <rev-range> that is not reachable from <exclude-rev>,
# scan the lines of its combined diff (`git show --cc`) that are new relative to
# ALL parents. Lines taken verbatim from one parent are not scanned here: they
# come from our own commits (scanned by the commit scan) or from upstream.
#
# Findings are redacted by gitleaks; only the short merge sha is printed.
# Exit codes: 0 clean, 1 finding, other: error (never treated as clean).

set -euo pipefail

[[ $# -ge 1 && $# -le 2 ]] || { echo "usage: $0 <rev-range> [<exclude-rev>]" >&2; exit 2; }
range="$1"
exclude=()
[[ -z "${2:-}" ]] || exclude=(--not "$2")

# Assigned (not process-substituted) so a bad range aborts under `set -e`.
merges="$(git rev-list --merges "$range" ${exclude[@]+"${exclude[@]}"})"

failed=0
while IFS= read -r sha; do
  [[ -n "$sha" ]] || continue
  parents=$(( $(git rev-list --parents -n 1 "$sha" | wc -w) - 1 ))
  # A combined-diff line is new relative to every parent when its first
  # <parents> columns are all '+'. Only look inside hunks, so the '+++ b/<file>'
  # header is not mistaken for content.
  if ! git show --cc --format= -U0 "$sha" \
    | awk -v n="$parents" '
        BEGIN { for (i = 0; i < n; i++) p = p "+" }
        /^diff / { inhunk = 0; next }
        /^@@/    { inhunk = 1; next }
        inhunk && substr($0, 1, n) == p { print substr($0, n + 1) }
      ' \
    | gitleaks stdin --redact --no-banner --exit-code 1; then
    echo "FAIL merge-resolution scan: finding or scan error in merge $(git rev-parse --short "$sha") (values withheld)" >&2
    failed=1
  fi
done <<< "$merges"

if [[ "$failed" -ne 0 ]]; then
  exit 1
fi
echo "OK    merge-resolution scan: no findings"
