#!/usr/bin/env bash
# Download a release archive, verify its SHA-256 against a pinned value, and install one binary.
# Never pipes a download into a shell. The checksum is written in the workflow file, so changing
# a tool version is a reviewed change to both the URL and the hash.
#
# Usage: scripts/install-verified.sh URL SHA256 BINARY_NAME [DEST_DIR]
#   URL          https URL of a .tar.gz archive
#   SHA256       expected hex digest of the archive
#   BINARY_NAME  file to extract from the archive (searched at any depth)
#   DEST_DIR     default: $HOME/.local/bin (added to GITHUB_PATH when running in Actions)
set -euo pipefail

if [ "$#" -lt 3 ] || [ "$#" -gt 4 ]; then
  echo "usage: $0 URL SHA256 BINARY_NAME [DEST_DIR]" >&2
  exit 2
fi
url=$1
want=$2
bin=$3
dest=${4:-$HOME/.local/bin}

case "$url" in https://*) ;; *) echo "::error::URL must be https" >&2; exit 2 ;; esac
case "$want" in *[!0-9a-f]*|"") echo "::error::SHA256 must be lowercase hex" >&2; exit 2 ;; esac
[ "${#want}" -eq 64 ] || { echo "::error::SHA256 must be 64 hex characters" >&2; exit 2; }

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
curl --fail --silent --show-error --location --retry 3 --output "$tmp/archive.tar.gz" "$url"
got=$(sha256sum "$tmp/archive.tar.gz" | cut -d' ' -f1)
if [ "$got" != "$want" ]; then
  echo "::error::checksum mismatch for $url: want $want, got $got" >&2
  exit 1
fi
mkdir -p "$tmp/x" "$dest"
tar -xzf "$tmp/archive.tar.gz" -C "$tmp/x"
found=$(find "$tmp/x" -type f -name "$bin" | head -n1)
[ -n "$found" ] || { echo "::error::$bin not found in archive" >&2; exit 1; }
install -m 0755 "$found" "$dest/$bin"
if [ -n "${GITHUB_PATH:-}" ]; then echo "$dest" >> "$GITHUB_PATH"; fi
echo "installed $bin from $url (sha256 $got) into $dest"
