#!/usr/bin/env bash
# Tests for scripts/check-dco.sh using a throwaway git repository.
set -euo pipefail

script="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/check-dco.sh"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cd "$tmp"
git init -q -b main .
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null
git config user.name "Ada Dev"
git config user.email "ada@example.com"
git config commit.gpgsign false

commit() { # commit MESSAGE [extra git commit args]
  echo "$RANDOM" >> f
  git add f
  git commit -q -m "$@"
}

commit "base"
base=$(git rev-parse HEAD)
failures=0
expect() { # expect WANT_RC DESCRIPTION
  local want=$1 desc=$2 rc=0
  "$script" "$base" HEAD > out.txt 2>&1 || rc=$?
  if [ "$rc" -eq "$want" ]; then echo "PASS $desc"; else echo "FAIL $desc (rc=$rc, want $want)"; cat out.txt; failures=$((failures + 1)); fi
}

commit "signed" -s
expect 0 "signed commit passes"

commit "unsigned"
expect 1 "unsigned commit fails"

git reset -q --hard "$base"
commit "wrong identity

Signed-off-by: Someone Else <other@example.com>"
expect 1 "sign-off by a different person fails"

git reset -q --hard "$base"
commit "body mentions it Signed-off-by: Ada Dev <ada@example.com> but not as a trailer"
expect 1 "sign-off text outside the trailer block fails"

git reset -q --hard "$base"
GIT_AUTHOR_NAME="dependabot[bot]" GIT_AUTHOR_EMAIL="49699333+dependabot[bot]@users.noreply.github.com" \
  GIT_COMMITTER_NAME="GitHub" GIT_COMMITTER_EMAIL="noreply@github.com" commit "bump dep"
expect 0 "dependabot commit committed by GitHub is exempt"

git reset -q --hard "$base"
GIT_AUTHOR_NAME="evil[bot]" GIT_AUTHOR_EMAIL="evil[bot]@users.noreply.github.com" \
  GIT_COMMITTER_NAME="GitHub" GIT_COMMITTER_EMAIL="noreply@github.com" commit "forged bot name"
expect 1 "forged bot email is not exempt"

git reset -q --hard "$base"
GIT_AUTHOR_NAME="dependabot[bot]" GIT_AUTHOR_EMAIL="49699333+dependabot[bot]@users.noreply.github.com" commit "bot email, human committer"
expect 1 "bot author email with a non-GitHub committer is not exempt"

git reset -q --hard "$base"
GIT_COMMITTER_EMAIL="ada@example.com" GIT_AUTHOR_EMAIL="other@example.com" commit "committer sign-off

Signed-off-by: Ada Dev <ada@example.com>"
expect 0 "sign-off matching only the committer email passes"

git reset -q --hard "$base"
GIT_AUTHOR_EMAIL="Ada@Example.com" commit "case

Signed-off-by: Ada Dev <ada@example.COM>"
expect 0 "sign-off email match is case-insensitive"

git reset -q --hard "$base"
commit "signed first" -s
commit "unsigned second"
expect 1 "one unsigned commit among several fails"

git reset -q --hard "$base"
git checkout -q -b side
commit "side work" -s
git checkout -q main
git merge -q --no-ff --no-edit side
expect 0 "unsigned merge commit is skipped"

rc=0
"$script" "$base" nonexistent > /dev/null 2>&1 || rc=$?
if [ "$rc" -eq 2 ]; then echo "PASS unknown ref is a usage error"; else echo "FAIL unknown ref (rc=$rc)"; failures=$((failures + 1)); fi

exit "$failures"
