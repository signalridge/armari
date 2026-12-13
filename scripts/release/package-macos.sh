#!/usr/bin/env bash
# Package a built macOS desktop app as armari_<version>_darwin_<arch>.zip plus a
# SHA256SUMS.darwin_<arch> fragment (merged into SHA256SUMS by the release job).
# usage: scripts/release/package-macos.sh <version> <arm64|amd64> [out-dir]
# Expects `bun run build -- -platform darwin/<arch>` to have produced
# build/darwin-<arch>/armari.app. The app is ad-hoc signed by mygo, not notarized.
set -euo pipefail

VERSION="${1:?usage: package-macos.sh <version> <arm64|amd64> [out-dir]}"
ARCH="${2:?usage: package-macos.sh <version> <arm64|amd64> [out-dir]}"
VERSION="${VERSION#v}"
case "$ARCH" in arm64 | amd64) ;; *)
  echo "unsupported arch: $ARCH" >&2
  exit 2
  ;;
esac
ROOT_DIR="$(cd "$(dirname "$0")/../.." && pwd)"
OUT_DIR="${3:-$ROOT_DIR/build/release}"
APP="$ROOT_DIR/build/darwin-$ARCH/armari.app"
[ -d "$APP" ] || {
  echo "missing $APP (run the mygo build first)" >&2
  exit 1
}

mkdir -p "$OUT_DIR"
OUT_DIR="$(cd "$OUT_DIR" && pwd)"
name="armari_${VERSION}_darwin_${ARCH}.zip"
rm -f "$OUT_DIR/$name" "$OUT_DIR/SHA256SUMS.darwin_$ARCH"
STAGE="$(mktemp -d)"
trap 'rm -rf "$STAGE"' EXIT
# ditto keeps the bundle's symlinks, permissions, extended attributes, and ad-hoc signature intact.
ditto "$APP" "$STAGE/armari.app"
cp "$ROOT_DIR/LICENSE" "$ROOT_DIR/NOTICE" "$ROOT_DIR/THIRD_PARTY_NOTICES.md" "$STAGE/"
ditto -c -k "$STAGE" "$OUT_DIR/$name"
(cd "$OUT_DIR" && shasum -a 256 "$name" > "SHA256SUMS.darwin_$ARCH")
cat "$OUT_DIR/SHA256SUMS.darwin_$ARCH"
