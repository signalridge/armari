#!/usr/bin/env bash
# Build and pre-compress the embedded headless web UI into <out-dir>.
# usage: scripts/build-webui-embed.sh <out-dir>
set -euo pipefail

OUT_DIR="${1:?usage: build-webui-embed.sh <out-dir>}"
ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT_DIR"

mkdir -p "$OUT_DIR"
find "$OUT_DIR" -mindepth 1 ! -name .placeholder -delete

bun run typecheck
bunx vite build --base=/ui/ --outDir "$OUT_DIR" --emptyOutDir=false
for f in "$OUT_DIR"/assets/pdfium-*.wasm; do
  [ -f "$f" ] && rm -f "$f" && : > "$f.shared"
done
find "$OUT_DIR" -type f ! -name .placeholder ! -name '*.gz' ! -name '*.shared' -exec gzip -9 -n {} +
