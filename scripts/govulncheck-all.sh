#!/usr/bin/env bash
# Run govulncheck on every Go module and gate the combined result through
# scripts/vuln_gate.py, which applies .github/security-exceptions.yml.
# govulncheck must be on PATH. Blocks (exit 1) on any called vulnerability without a
# valid exception, and on any expired exception. A scan that cannot run is also a failure.
set -euo pipefail

root=$(pwd)
out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT
n=0
for mod in $("$root/scripts/go-modules.sh"); do
  n=$((n + 1))
  echo "::group::govulncheck $mod"
  # -format json always exits 0 on findings; a non-zero exit here means the scan itself failed.
  (cd "$mod" && govulncheck -format json ./...) > "$out/$n.json"
  echo "::endgroup::"
done
[ "$n" -gt 0 ] || { echo "::error::no go.mod found"; exit 1; }
python3 "$root/scripts/vuln_gate.py" gate govulncheck "$out"/*.json
