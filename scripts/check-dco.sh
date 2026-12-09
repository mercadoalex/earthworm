#!/usr/bin/env bash
# Developer Certificate of Origin check, without a GitHub App.
#
# Usage: scripts/check-dco.sh BASE HEAD
# Checks every non-merge commit in BASE..HEAD. Each one needs a
# "Signed-off-by: Name <email>" trailer whose email equals the author or the
# committer email (case-insensitive).
#
# Commits are skipped (and listed in the output) only when BOTH the author email matches
# DCO_EXEMPT_AUTHORS and the committer email matches DCO_EXEMPT_COMMITTERS (extended
# regexes). Defaults: the exact dependabot and renovate noreply identities, committed
# by GitHub itself (noreply@github.com), which is how GitHub records bot commits. Git
# metadata is free text, so this narrows but cannot eliminate forgery: someone who
# sets both emails by hand still passes. Branch protection and review remain the control.
# Exit 0 when all commits pass, 1 when any fails, 2 on bad usage.
set -euo pipefail

if [ "$#" -ne 2 ]; then
  echo "usage: $0 BASE HEAD" >&2
  exit 2
fi
base=$1
head=$2
exempt=${DCO_EXEMPT_AUTHORS:-'^([0-9]+\+)?(dependabot|renovate)\[bot\]@users\.noreply\.github\.com$'}
exempt_committer=${DCO_EXEMPT_COMMITTERS:-'^noreply@github\.com$'}

git rev-parse --verify --quiet "$base^{commit}" > /dev/null || { echo "unknown BASE: $base" >&2; exit 2; }
git rev-parse --verify --quiet "$head^{commit}" > /dev/null || { echo "unknown HEAD: $head" >&2; exit 2; }

fail=0
count=0
for sha in $(git rev-list --no-merges "$base..$head"); do
  count=$((count + 1))
  author=$(git log -1 --format=%ae "$sha" | tr '[:upper:]' '[:lower:]')
  committer=$(git log -1 --format=%ce "$sha" | tr '[:upper:]' '[:lower:]')
  subject=$(git log -1 --format=%s "$sha")
  short=${sha:0:12}
  if printf '%s\n' "$author" | grep -Eqi -- "$exempt" \
     && printf '%s\n' "$committer" | grep -Eqi -- "$exempt_committer"; then
    echo "skip  $short exempt bot <$author> committed by <$committer>: $subject"
    continue
  fi
  ok=0
  while IFS= read -r email; do
    email=$(printf '%s' "$email" | tr '[:upper:]' '[:lower:]')
    if [ "$email" = "$author" ] || [ "$email" = "$committer" ]; then
      ok=1
      break
    fi
  done < <(git log -1 --format=%B "$sha" | git interpret-trailers --parse --only-trailers \
             | sed -n 's/^[Ss]igned-off-by:[[:space:]]*[^<]*<\([^>]*\)>[[:space:]]*$/\1/p')
  if [ "$ok" -eq 1 ]; then
    echo "ok    $short $subject"
  else
    echo "::error::commit $short has no Signed-off-by matching its author <$author> or committer <$committer>: $subject"
    fail=1
  fi
done

if [ "$count" -eq 0 ]; then
  echo "no commits in $base..$head"
fi
if [ "$fail" -ne 0 ]; then
  echo "Fix with: git rebase --signoff $base   (then force-push your branch). See CONTRIBUTING.md." >&2
fi
exit "$fail"
