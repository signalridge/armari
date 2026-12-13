#!/usr/bin/env bash
# Generate WinGet 1.10.0 multi-file manifests (version, installer, en-US locale)
# for signalridge.armari (desktop app) and signalridge.armari.CLI (CLI/MCP/daemon),
# mirroring the layout expected by `winget validate` and `wingetcreate submit`.
#
# usage: scripts/release/gen-winget.sh <version> \
#   <app-amd64-sha256> <app-arm64-sha256> <cli-amd64-sha256> <cli-arm64-sha256> <out-dir>
set -euo pipefail

VERSION="${1:?usage: gen-winget.sh <version> <app-amd64-sha> <app-arm64-sha> <cli-amd64-sha> <cli-arm64-sha> <out-dir>}"
SHA_APP_AMD64="${2:?missing app amd64 sha256}"
SHA_APP_ARM64="${3:?missing app arm64 sha256}"
SHA_CLI_AMD64="${4:?missing cli amd64 sha256}"
SHA_CLI_ARM64="${5:?missing cli arm64 sha256}"
OUT_DIR="${6:?missing out-dir}"

VERSION="${VERSION#v}"
for s in "$SHA_APP_AMD64" "$SHA_APP_ARM64" "$SHA_CLI_AMD64" "$SHA_CLI_ARM64"; do
  printf '%s' "$s" | grep -Eq '^[0-9a-fA-F]{64}$' || {
    echo "not a sha256: $s" >&2
    exit 2
  }
done

REPO="${WINGET_RELEASE_REPO:-signalridge/armari}"
BASE_URL="https://github.com/$REPO/releases/download/v$VERSION"
SCHEMA="1.10.0"

render_pkg() {
  local id="$1" name="$2" cmd="$3" desc="$4" a64="$5" s64="$6" arm="$7" sarm="$8"
  local dir="$OUT_DIR/$id"
  mkdir -p "$dir"
  rm -f "$dir"/*.yaml

  cat > "$dir/$id.yaml" <<YAML
# yaml-language-server: \$schema=https://aka.ms/winget-manifest.version.$SCHEMA.schema.json
PackageIdentifier: $id
PackageVersion: $VERSION
DefaultLocale: en-US
ManifestType: version
ManifestVersion: $SCHEMA
YAML

  cat > "$dir/$id.installer.yaml" <<YAML
# yaml-language-server: \$schema=https://aka.ms/winget-manifest.installer.$SCHEMA.schema.json
PackageIdentifier: $id
PackageVersion: $VERSION
InstallerType: portable
Commands:
- $cmd
Installers:
- Architecture: x64
  InstallerUrl: $BASE_URL/$a64
  InstallerSha256: $(tr '[:lower:]' '[:upper:]' <<<"$s64")
- Architecture: arm64
  InstallerUrl: $BASE_URL/$arm
  InstallerSha256: $(tr '[:lower:]' '[:upper:]' <<<"$sarm")
ManifestType: installer
ManifestVersion: $SCHEMA
YAML

  cat > "$dir/$id.locale.en-US.yaml" <<YAML
# yaml-language-server: \$schema=https://aka.ms/winget-manifest.defaultLocale.$SCHEMA.schema.json
PackageIdentifier: $id
PackageVersion: $VERSION
PackageLocale: en-US
Publisher: SignalRidge
PublisherUrl: https://github.com/signalridge
PublisherSupportUrl: https://github.com/$REPO/issues
PackageName: $name
PackageUrl: https://signalridge.github.io/armari/
License: AGPL-3.0-or-later
LicenseUrl: https://github.com/$REPO/blob/main/LICENSE
ShortDescription: $desc
Moniker: $cmd
Tags:
- academic
- bibtex
- citation-graph
- literature
- mcp
- pdf-reader
- reference-manager
- research
ReleaseNotesUrl: https://github.com/$REPO/releases/tag/v$VERSION
ManifestType: defaultLocale
ManifestVersion: $SCHEMA
YAML
}

render_pkg \
  "signalridge.armari" \
  "armari" \
  "armari-app" \
  "Local-first reference manager and PDF reader for research papers" \
  "armari_${VERSION}_windows_amd64.exe" "$SHA_APP_AMD64" \
  "armari_${VERSION}_windows_arm64.exe" "$SHA_APP_ARM64"

render_pkg \
  "signalridge.armari.CLI" \
  "armari CLI" \
  "armari" \
  "Local-first reference manager and PDF reader for research papers (CLI, server, and MCP)" \
  "armari-cli_${VERSION}_windows_amd64.exe" "$SHA_CLI_AMD64" \
  "armari-cli_${VERSION}_windows_arm64.exe" "$SHA_CLI_ARM64"
