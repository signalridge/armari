#!/usr/bin/env bash
# Build reproducible headless Linux tarballs (amd64, arm64) plus SHA256SUMS.
# usage: scripts/release-tarballs.sh <version> [out-dir]
# Used by .github/workflows/release.yml and `make dist-headless` (spec.md §23.4, M-H-10).
set -euo pipefail

VERSION="${1:?usage: release-tarballs.sh <version> [out-dir]}"
VERSION="${VERSION#v}"
ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
OUT_DIR="${2:-$ROOT_DIR/build/release}"
cd "$ROOT_DIR"

export CGO_ENABLED=0
SDE="${SOURCE_DATE_EPOCH:-$(git log -1 --format=%ct)}"
DIST=internal/transport/httpapi/webui/dist
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"; find "$DIST" -mindepth 1 ! -name .placeholder -delete' EXIT

mkdir -p "$OUT_DIR"
OUT_DIR="$(cd "$OUT_DIR" && pwd)"
rm -f "$OUT_DIR"/armari_*_linux_*.tar.gz "$OUT_DIR"/SHA256SUMS

# Same embedded web UI as `make build-headless` and the Dockerfile.
bun run typecheck
bunx vite build --base=/ui/ --outDir "$DIST" --emptyOutDir=false
for f in "$DIST"/assets/pdfium-*.wasm; do
  [ -f "$f" ] && rm -f "$f" && : > "$f.shared"
done
find "$DIST" -type f ! -name .placeholder ! -name '*.gz' ! -name '*.shared' -exec gzip -9 -n {} +

if tar --version 2>/dev/null | grep -q 'GNU tar'; then
  tar_reproducible=(tar --sort=name --mtime="@$SDE" --owner=0 --group=0 --numeric-owner)
else
  # bsdtar (macOS) cannot sort entries; the file list below is already ordered.
  tar_reproducible=(tar --uid 0 --gid 0 --numeric-owner)
fi

for arch in amd64 arm64; do
  name="armari_${VERSION}_linux_${arch}"
  stage="$WORK/$name"
  mkdir -p "$stage/deploy"
  GOOS=linux GOARCH="$arch" go build -trimpath -buildvcs=false \
    -ldflags="-s -w -X main.appVersion=${VERSION}" -o "$stage/armari" .
  cp LICENSE NOTICE THIRD_PARTY_NOTICES.md README.md "$stage/"
  cp deploy/armari.service deploy/armari.user.service deploy/compose.yaml "$stage/deploy/"
  find "$stage" -exec touch -h -t "$(date -u -r "$SDE" +%Y%m%d%H%M.%S 2>/dev/null || date -u -d "@$SDE" +%Y%m%d%H%M.%S)" {} +
  (cd "$WORK" && "${tar_reproducible[@]}" -cf - "$name" | gzip -9 -n > "$OUT_DIR/$name.tar.gz")
done

(cd "$OUT_DIR" && (sha256sum armari_*_linux_*.tar.gz 2>/dev/null || shasum -a 256 armari_*_linux_*.tar.gz) > SHA256SUMS)
cat "$OUT_DIR/SHA256SUMS"
