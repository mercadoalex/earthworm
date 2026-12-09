#!/usr/bin/env bash
# Fail when any Go dependency of any module has a license outside .github/license-allowlist.txt.
# go-licenses must be on PATH. Our own modules are skipped (OWN_MODULE_PREFIX, default
# github.com/mercadoalex; several prefixes may be given, separated by spaces), because their license
# file lives at the repository root.
set -euo pipefail

root=$(pwd)
allow=$(grep -v '^[[:space:]]*#' "$root/.github/license-allowlist.txt" | sed 's/[[:space:]]*#.*//; s/[[:space:]]//g' | grep -v '^$' | paste -sd, -)
own=${OWN_MODULE_PREFIX:-github.com/mercadoalex}
ignore=()
for prefix in $own; do ignore+=(--ignore "$prefix"); done
fail=0
for mod in $("$root/scripts/go-modules.sh"); do
  echo "::group::go-licenses $mod"
  # Warnings about assembly files ("contains non-Go code") are noise from go-licenses; errors still show.
  if ! (cd "$mod" && go-licenses check ./... "${ignore[@]}" --allowed_licenses="$allow" 2> >(grep -v -e 'non-Go code' -e '\.s$' >&2)); then
    echo "::error::license check failed in $mod"
    fail=1
  fi
  echo "::endgroup::"
done
exit "$fail"
