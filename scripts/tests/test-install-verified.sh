#!/usr/bin/env bash
# Tests for scripts/install-verified.sh. A fake curl on PATH stands in for the download.
set -euo pipefail

script="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/install-verified.sh"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/fakebin" "$tmp/src" "$tmp/dest"
printf '#!/bin/sh\necho tool\n' > "$tmp/src/tool"
tar -czf "$tmp/archive.tar.gz" -C "$tmp/src" tool
good=$(sha256sum "$tmp/archive.tar.gz" | cut -d' ' -f1)
cat > "$tmp/fakebin/curl" <<EOF
#!/bin/sh
# usage seen by the script: curl ... --output FILE URL
while [ "\$#" -gt 0 ]; do
  if [ "\$1" = "--output" ]; then out=\$2; shift; fi
  shift
done
cp "$tmp/archive.tar.gz" "\$out"
EOF
chmod +x "$tmp/fakebin/curl"
export PATH="$tmp/fakebin:$PATH"
unset GITHUB_PATH

failures=0
expect() { # expect WANT_RC DESCRIPTION ARGS...
  local want=$1 desc=$2 rc=0
  shift 2
  "$script" "$@" > "$tmp/out.txt" 2>&1 || rc=$?
  if [ "$rc" -eq "$want" ]; then echo "PASS $desc"; else echo "FAIL $desc (rc=$rc, want $want)"; cat "$tmp/out.txt"; failures=$((failures + 1)); fi
}

expect 0 "matching checksum installs" https://example.test/a.tar.gz "$good" tool "$tmp/dest"
[ -x "$tmp/dest/tool" ] || { echo "FAIL binary not installed"; failures=$((failures + 1)); }
rm -f "$tmp/dest/tool"
expect 1 "wrong checksum fails" https://example.test/a.tar.gz "$(printf '0%.0s' {1..64})" tool "$tmp/dest"
[ ! -e "$tmp/dest/tool" ] || { echo "FAIL binary installed despite wrong checksum"; failures=$((failures + 1)); }
expect 1 "missing binary in archive fails" https://example.test/a.tar.gz "$good" other "$tmp/dest"
expect 2 "http URL is rejected" http://example.test/a.tar.gz "$good" tool "$tmp/dest"
expect 2 "uppercase hex is rejected" https://example.test/a.tar.gz "$(printf 'A%.0s' {1..64})" tool "$tmp/dest"
expect 2 "short hash is rejected" https://example.test/a.tar.gz abc123 tool "$tmp/dest"
expect 2 "missing arguments is a usage error" https://example.test/a.tar.gz

exit "$failures"
