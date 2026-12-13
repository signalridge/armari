#!/usr/bin/env bash
# Package built Windows desktop and CLI binaries as:
#   - armari_<version>_windows_<arch>.exe       (standalone GUI desktop binary)
#   - armari_<version>_windows_<arch>_setup.exe (NSIS per-user installer)
#   - armari-cli_<version>_windows_<arch>.exe   (console CLI/MCP/daemon binary)
# plus SHA256SUMS.windows_<arch> (merged into SHA256SUMS by the release job).
#
# usage: scripts/release/package-windows.sh <version> <amd64|arm64> [out-dir]
# Expects `bun run build -- -platform windows/<arch> -version <version>` to have
# produced build/windows-<arch>/armari.exe and armari-setup-<version>-<arch>.exe,
# and build/windows-<arch>/armari-cli.exe to have been compiled as a console binary.
set -euo pipefail

VERSION="${1:?usage: package-windows.sh <version> <amd64|arm64> [out-dir]}"
ARCH="${2:?usage: package-windows.sh <version> <amd64|arm64> [out-dir]}"
VERSION="${VERSION#v}"
case "$ARCH" in amd64 | arm64) ;; *)
  echo "unsupported arch: $ARCH" >&2
  exit 2
  ;;
esac

ROOT_DIR="$(cd "$(dirname "$0")/../.." && pwd)"
OUT_DIR="${3:-$ROOT_DIR/build/release}"
SRC_DIR="$ROOT_DIR/build/windows-$ARCH"

APP_EXE="$SRC_DIR/armari.exe"
SETUP_EXE="$SRC_DIR/armari-setup-${VERSION}-${ARCH}.exe"
CLI_EXE="$SRC_DIR/armari-cli.exe"

for f in "$APP_EXE" "$SETUP_EXE" "$CLI_EXE"; do
  [ -f "$f" ] || {
    echo "missing $f (run the Windows desktop + CLI builds first)" >&2
    exit 1
  }
done

mkdir -p "$OUT_DIR"
OUT_DIR="$(cd "$OUT_DIR" && pwd)"

app_name="armari_${VERSION}_windows_${ARCH}.exe"
setup_name="armari_${VERSION}_windows_${ARCH}_setup.exe"
cli_name="armari-cli_${VERSION}_windows_${ARCH}.exe"
sum_file="SHA256SUMS.windows_${ARCH}"

rm -f "$OUT_DIR/$app_name" "$OUT_DIR/$setup_name" "$OUT_DIR/$cli_name" "$OUT_DIR/$sum_file"

cp "$APP_EXE" "$OUT_DIR/$app_name"
cp "$SETUP_EXE" "$OUT_DIR/$setup_name"
cp "$CLI_EXE" "$OUT_DIR/$cli_name"

(
  cd "$OUT_DIR"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$app_name" "$setup_name" "$cli_name" | LC_ALL=C sort -k2 > "$sum_file"
  else
    shasum -a 256 "$app_name" "$setup_name" "$cli_name" | LC_ALL=C sort -k2 > "$sum_file"
  fi
)
cat "$OUT_DIR/$sum_file"
