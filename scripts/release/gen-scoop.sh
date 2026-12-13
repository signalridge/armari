#!/usr/bin/env bash
# Render packaging/scoop/armari-app.json.tmpl and armari.json.tmpl into a Scoop
# bucket directory (signalridge/scoop-bucket keeps manifests at repo root).
#
# usage: scripts/release/gen-scoop.sh <version> \
#   <app-amd64-sha256> <app-arm64-sha256> <cli-amd64-sha256> <cli-arm64-sha256> <out-dir>
set -euo pipefail

VERSION="${1:?usage: gen-scoop.sh <version> <app-amd64-sha> <app-arm64-sha> <cli-amd64-sha> <cli-arm64-sha> <out-dir>}"
SHA_APP_AMD64="${2:?missing app amd64 sha256}"
SHA_APP_ARM64="${3:?missing app arm64 sha256}"
SHA_CLI_AMD64="${4:?missing cli amd64 sha256}"
SHA_CLI_ARM64="${5:?missing cli arm64 sha256}"
OUT_DIR="${6:?missing out-dir}"

VERSION="${VERSION#v}"
for s in "$SHA_APP_AMD64" "$SHA_APP_ARM64" "$SHA_CLI_AMD64" "$SHA_CLI_ARM64"; do
  printf '%s' "$s" | grep -Eq '^[0-9a-f]{64}$' || {
    echo "not a sha256: $s" >&2
    exit 2
  }
done

ROOT_DIR="$(cd "$(dirname "$0")/../.." && pwd)"
TMPL_DIR="$ROOT_DIR/packaging/scoop"
mkdir -p "$OUT_DIR"

sed \
  -e "s/@VERSION@/$VERSION/g" \
  -e "s/@SHA256_APP_AMD64@/$SHA_APP_AMD64/g" \
  -e "s/@SHA256_APP_ARM64@/$SHA_APP_ARM64/g" \
  "$TMPL_DIR/armari-app.json.tmpl" > "$OUT_DIR/armari-app.json"

sed \
  -e "s/@VERSION@/$VERSION/g" \
  -e "s/@SHA256_CLI_AMD64@/$SHA_CLI_AMD64/g" \
  -e "s/@SHA256_CLI_ARM64@/$SHA_CLI_ARM64/g" \
  "$TMPL_DIR/armari.json.tmpl" > "$OUT_DIR/armari.json"

if command -v jq >/dev/null 2>&1; then
  jq -e . "$OUT_DIR/armari-app.json" >/dev/null
  jq -e . "$OUT_DIR/armari.json" >/dev/null
fi
