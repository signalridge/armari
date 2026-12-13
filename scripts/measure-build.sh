#!/usr/bin/env bash
# Measure CGO_ENABLED=0 cross-platform builds and package sizes (spec.md §4 V3/V4).
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT_DIR"

export CGO_ENABLED=0
TARGETS=("darwin/arm64" "windows/amd64" "linux/amd64")

file_size_bytes() {
  local path="$1"
  if stat -f%z "$path" >/dev/null 2>&1; then
    stat -f%z "$path"
  else
    stat -c%s "$path"
  fi
}

dir_size_kb() {
  du -sk "$1" | awk '{print $1}'
}

human_size() {
  local bytes="$1"
  awk -v b="$bytes" 'BEGIN {
    if (b >= 1048576) printf "%.2f MiB (%d B)", b / 1048576, b;
    else if (b >= 1024) printf "%.2f KiB (%d B)", b / 1024, b;
    else printf "%d B", b;
  }'
}

echo "=== armari build measurement ==="
echo "Date:      $(date -u '+%Y-%m-%dT%H:%M:%SZ')"
echo "Host:      $(uname -s)/$(uname -m)"
echo "Commit:    $(git rev-parse HEAD)"
echo "Branch:    $(git rev-parse --abbrev-ref HEAD)"
echo "Go:        $(go version)"
echo "Bun:       $(bun --version)"
echo "CGO:       CGO_ENABLED=$CGO_ENABLED"
echo

if [ ! -d node_modules ]; then
  echo "Installing frontend dependencies..."
  bun install --frozen-lockfile
fi

rm -rf build

overall_ok=0
for target in "${TARGETS[@]}"; do
  os="${target%/*}"
  arch="${target#*/}"
  out_dir="build/${os}-${arch}"
  echo "--- Building $target via mygo build ---"
  if bunx mygo build -platform "$target"; then
    echo "Result ($target): OK (mygo build)"
  else
    echo "Warning ($target): mygo build failed, falling back to go build" >&2
    mkdir -p "$out_dir"
    bin_name="armari"
    extra_ldflags=""
    if [ "$os" = "windows" ]; then
      bin_name="armari.exe"
      extra_ldflags=" -H=windowsgui"
    fi
    if GOOS="$os" GOARCH="$arch" go build -trimpath -tags mygo_noinspector -ldflags "-s -w -X github.com/egoist/mygo.production=1${extra_ldflags}" -o "${out_dir}/${bin_name}" .; then
      echo "Result ($target): OK (fallback go build)"
    else
      echo "Result ($target): FAILED" >&2
      overall_ok=1
    fi
  fi
  echo
done

echo "=== Build artifact sizes ==="
for target in "${TARGETS[@]}"; do
  os="${target%/*}"
  arch="${target#*/}"
  out_dir="build/${os}-${arch}"
  if [ ! -d "$out_dir" ]; then
    echo "[$target] missing directory $out_dir"
    continue
  fi
  echo "[$target]"
  if [ -d "${out_dir}/armari.app" ]; then
    app_kb="$(dir_size_kb "${out_dir}/armari.app")"
    echo "  ${out_dir}/armari.app: ${app_kb} KiB (bundle total)"
    if [ -f "${out_dir}/armari.app/Contents/MacOS/armari" ]; then
      bin_bytes="$(file_size_bytes "${out_dir}/armari.app/Contents/MacOS/armari")"
      echo "  ${out_dir}/armari.app/Contents/MacOS/armari: $(human_size "$bin_bytes")"
    fi
  fi
  for f in "${out_dir}"/*; do
    [ -f "$f" ] || continue
    bytes="$(file_size_bytes "$f")"
    echo "  ${f}: $(human_size "$bytes")"
  done
done

exit "$overall_ok"
