# Installation

Install armari on macOS, Windows, or Linux, or run the headless server container. Desktop and headless builds come from the same codebase; release artifacts target macOS desktop (`arm64`, `amd64`), Windows desktop & CLI (`amd64`, `arm64`), and headless Linux (`amd64`, `arm64`).

## System requirements

- **macOS desktop app**: macOS 13 Ventura or newer. The WebView UI requires Safari/WebKit 16.2 or newer (for CSS `:has`, `@container`, and `color-mix`).
- **Windows desktop & CLI**: Windows 10/11 (`amd64` or `arm64`) with Microsoft Edge WebView2 Runtime (preinstalled on Windows 11).
- **Linux headless binary**: `amd64` or `arm64` with glibc (`CGO_ENABLED=0` build using pure Go dynamic loading for libc).
- **Local storage**: store the SQLite data directory on a local filesystem. Network filesystems (NFS, SMB, CIFS, 9p, sshfs) are rejected by default because SQLite locking can corrupt databases over network mounts.

## macOS

### Homebrew cask

```sh
brew tap signalridge/tap
brew trust signalridge/tap
brew install --cask signalridge/tap/armari
```

Run `brew trust signalridge/tap` if your Homebrew version requires trusting third-party taps first. The cask installs `armari.app` into `/Applications` and links the `armari` CLI binary inside the app bundle onto your `PATH`. It also clears the quarantine attribute during `postflight`.

### Manual download

1. Download `armari_<version>_darwin_arm64.zip` (Apple silicon) or `armari_<version>_darwin_amd64.zip` (Intel) and `SHA256SUMS` from [GitHub Releases](https://github.com/signalridge/armari/releases).
2. Verify the archive checksum:

```sh
shasum -a 256 -c SHA256SUMS --ignore-missing
```

3. Extract the zip and drag `armari.app` to `/Applications`.

Because release builds use ad-hoc signing without an Apple Developer notarization certificate, Gatekeeper blocks the first launch of a manually downloaded app. Clear the quarantine flag using either method:

- Open **System Settings > Privacy & Security** and click **Open Anyway** next to the armari notice.
- Or run in Terminal:

```sh
xattr -dr com.apple.quarantine /Applications/armari.app
```

To use the CLI from a manual install, add `/Applications/armari.app/Contents/MacOS` to your `PATH` or symlink `armari` into `~/.local/bin`.

## Windows

### Scoop

```powershell
scoop bucket add signalridge https://github.com/signalridge/scoop-bucket
scoop install signalridge/armari-app  # desktop app with Start Menu shortcut
scoop install signalridge/armari      # console CLI, server, and MCP (`armari` on PATH)
```

Installing via Scoop keeps both packages updated via `scoop update *` and avoids browser Mark-of-the-Web SmartScreen prompts.

### Installer and standalone executables

Download the `amd64` or `arm64` assets and `SHA256SUMS` from [GitHub Releases](https://github.com/signalridge/armari/releases):

- `armari_<version>_windows_<arch>_setup.exe`: per-user NSIS installer with Start Menu shortcut and uninstaller.
- `armari_<version>_windows_<arch>.exe`: standalone portable desktop app (GUI subsystem, no console window).
- `armari-cli_<version>_windows_<arch>.exe`: console binary for terminal CLI, `armari serve`, and `armari mcp`.

Verify the checksum in PowerShell:

```powershell
Get-FileHash armari_<version>_windows_amd64_setup.exe -Algorithm SHA256
```

Because Windows builds are currently unsigned, SmartScreen may warn on first launch of a browser-downloaded `.exe`; click **More info > Run anyway** after verifying `SHA256SUMS` or `gh attestation verify`.

## Linux headless binary

1. Download `armari_<version>_linux_amd64.tar.gz` or `armari_<version>_linux_arm64.tar.gz` and `SHA256SUMS` from [GitHub Releases](https://github.com/signalridge/armari/releases).
2. Verify the checksum and install the binary:

```sh
sha256sum -c SHA256SUMS --ignore-missing
tar xzf armari_<version>_linux_amd64.tar.gz
install -m 755 armari_<version>_linux_amd64/armari /usr/local/bin/armari
armari --version
```

The Linux archive includes the CLI, headless server (`armari serve`), MCP server (`armari mcp`), and embedded Web UI.

## Container (GHCR)

Multi-architecture (`linux/amd64`, `linux/arm64`) non-root images (`65532:65532`) are published on GitHub Container Registry:

```sh
docker pull ghcr.io/signalridge/armari:latest
```

The image expects `/var/lib/armari` on a local lockable volume and sets `ARMARI_DATA_DIR=/var/lib/armari/data` and `ARMARI_LIBRARY_DIR=/var/lib/armari/library`. See [Server mode](../integrate/server.md) for initialization and systemd or Compose setup.

## Build from source

Requirements:

- Go 1.27 or newer (pure Go with `CGO_ENABLED=0`; no C compiler needed).
- [Bun](https://bun.sh) for frontend dependencies, TypeScript checks, and `mygo-cli` desktop packaging.

```sh
git clone https://github.com/signalridge/armari
cd armari
bun install --frozen-lockfile
```

Build the desktop app (`build/darwin-<arch>/armari.app`, e.g. `build/darwin-arm64/armari.app`) or the headless binary (`build/armari`):

```sh
make build            # desktop app under build/
make build-headless   # headless binary with embedded Web UI at build/armari
```

## Verify downloads

Every release publishes `SHA256SUMS` and GitHub OIDC build provenance attestations (`gh attestation verify`):

```sh
# Checksums (use shasum -a 256 on macOS)
sha256sum -c SHA256SUMS --ignore-missing

# Provenance attestation (archive, installer, or OCI image)
gh attestation verify armari_<version>_linux_amd64.tar.gz --repo signalridge/armari
gh attestation verify armari_<version>_darwin_arm64.zip --repo signalridge/armari
gh attestation verify oci://ghcr.io/signalridge/armari:<version> --repo signalridge/armari
```

## Upgrade

Database schema changes are applied automatically as numbered forward migrations, with a pre-migration backup (`armari.db.pre-v<N>-to-v<M>.bak`) written next to `armari.db` before upgrading.

The backup is a full copy, so keep free disk space of at least the size of the database. The first start after such an update takes longer for a large library: the default library is upgraded before the window opens, while other libraries are upgraded in the background and shown as "Upgrading…" until they are ready. Once you have checked your library, you can delete the `.bak` file.

```sh
# macOS (Homebrew)
brew upgrade --cask armari

# Windows (Scoop)
scoop update armari-app armari

# Container
docker pull ghcr.io/signalridge/armari:latest
```

Quit the running desktop app (or run `armari daemon stop`) before upgrading the binary.

## Uninstall

Remove the installed application or binary using your package manager (`brew uninstall --cask armari`, `scoop uninstall armari-app armari`, or delete `/usr/local/bin/armari`). Your library, database, and config stay untouched on disk; to remove all local state as well, delete `config.toml`, `dataDir`, and `libraryDir` listed in [Files and directories](../reference/files.md).

## First setup

On desktop, launching `armari.app` opens a first-run setup wizard that chooses your default network mode, names your library, and sets your attachment folder (`~/armari` by default).

On headless Linux or from the CLI, initialize a library before starting `armari serve`:

```sh
armari library init
armari doctor
```

Generate shell completions if you use `armari` from the terminal:

```sh
armari completion zsh > ~/.zfunc/_armari
armari completion bash > ~/.local/share/bash-completion/completions/armari
armari completion fish > ~/.config/fish/completions/armari.fish
```

Next, follow the [Quickstart](quickstart.md) to import your first paper.
