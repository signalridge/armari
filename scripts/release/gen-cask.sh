#!/usr/bin/env bash
# Render packaging/homebrew/armari.rb.tmpl into a Homebrew cask.
# usage: scripts/release/gen-cask.sh <version> <sha256-arm64> <sha256-amd64> [out-file]
# Writes to stdout when out-file is omitted.
set -euo pipefail

VERSION="${1:?usage: gen-cask.sh <version> <sha256-arm64> <sha256-amd64> [out-file]}"
SHA_ARM64="${2:?missing arm64 sha256}"
SHA_AMD64="${3:?missing amd64 sha256}"
VERSION="${VERSION#v}"
for s in "$SHA_ARM64" "$SHA_AMD64"; do
  printf '%s' "$s" | grep -Eq '^[0-9a-f]{64}$' || {
    echo "not a sha256: $s" >&2
    exit 2
  }
done
TMPL="$(cd "$(dirname "$0")/../.." && pwd)/packaging/homebrew/armari.rb.tmpl"
render() {
  sed -e "s/@VERSION@/$VERSION/g" -e "s/@SHA256_ARM64@/$SHA_ARM64/g" -e "s/@SHA256_AMD64@/$SHA_AMD64/g" "$TMPL"
}
if [ -n "${4:-}" ]; then render > "$4"; else render; fi
