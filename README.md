<div align="center">

<p>
  <img src="docs/assets/brand/armari-wordmark-dark.svg#gh-dark-mode-only" width="384" height="96" alt="armari">
  <img src="docs/assets/brand/armari-wordmark-light.svg#gh-light-mode-only" width="384" height="96" alt="armari">
</p>

<p><strong>A local-first reference manager and PDF reader for research papers.</strong></p>

<p>
  <a href="https://signalridge.github.io/armari/">Website</a> ·
  <a href="docs/README.md">Docs</a> ·
  <a href="docs/en/get-started/installation.md">Install</a> ·
  <a href="docs/en/get-started/quickstart.md">Quickstart</a> ·
  <strong>English</strong> ·
  <a href="README.zh-CN.md">简体中文</a> ·
  <a href="README.ja.md">日本語</a>
</p>

<p>
  <img src="docs/assets/screenshots/library-dark.png#gh-dark-mode-only" width="820" alt="armari library workspace in dark mode showing folders, tags, paper list, and metadata inspector">
  <img src="docs/assets/screenshots/library-light.png#gh-light-mode-only" width="820" alt="armari library workspace in light mode showing folders, tags, paper list, and metadata inspector">
  <br><sub>Screenshots show the web interface; the desktop app has the same layout.</sub>
</p>

</div>

armari keeps your PDFs, metadata, notes, and full-text index on your machine in SQLite. Desktop apps for macOS and Windows and a headless Linux server all build from the same pure-Go codebase and share the same operations over the UI, CLI, HTTP, and MCP.

## Highlights

- **Offline by default.** New libraries block outbound network calls. PDF parsing and full-text indexing run locally until you enable a provider.
- **Paper-level hybrid search.** Built-in PDFium, or a local GROBID, Docling, MinerU, or PaddleOCR server, turns papers into structured document trees and body text so FTS5 and vector search return grounded snippets with section context and page numbers.
- **Built-in PDF reader and annotations.** Read PDFs with white or warm-dark paper surfaces, four-color highlights, Markdown notes, and BibTeX, RIS, or CSL citation export.
- **Local citation graph.** Explore references, citing papers, shortest paths, and citation contexts across your library.
- **Scoped MCP access.** Serve read-only paper search and paper reading to Claude Code, Codex, and other MCP clients. Write tools and private papers stay off until enabled per library.

## Quick start

Install on macOS with Homebrew (installs `armari.app` and links the `armari` CLI):

```sh
brew tap signalridge/tap
brew trust signalridge/tap # only if your Homebrew requires explicit tap trust
brew install --cask signalridge/tap/armari
```

You can also download `armari_<version>_darwin_arm64.zip`, `armari_<version>_darwin_amd64.zip`, or the Windows package from [GitHub Releases](https://github.com/signalridge/armari/releases) and verify it against `SHA256SUMS`. Current macOS builds are ad-hoc signed and unnotarized, so on first launch open System Settings, go to Privacy & Security, and click Open Anyway, or run `xattr -dr com.apple.quarantine /Applications/armari.app`. Desktop builds require macOS 13+ (with WebKit 16.2 or newer) or Windows 10+.

Install on Windows (`x64` and `arm64`) with [Scoop](https://scoop.sh):

```powershell
scoop bucket add signalridge https://github.com/signalridge/scoop-bucket
scoop install signalridge/armari-app  # desktop app with Start Menu shortcut
scoop install signalridge/armari      # console CLI, server, and MCP
```

Or download `armari_<version>_windows_<arch>_setup.exe` (NSIS installer), `armari_<version>_windows_<arch>.exe` (portable desktop app), or `armari-cli_<version>_windows_<arch>.exe` from [GitHub Releases](https://github.com/signalridge/armari/releases). Windows builds are currently unsigned, so SmartScreen may ask you to click **More info → Run anyway** on first launch.

On Linux servers or containers, initialize a library before starting the headless daemon (`ghcr.io/signalridge/armari` or the release `.tar.gz`):

```sh
armari library init && armari serve
```

## Workspace views

<table>
  <tr>
    <td align="center">
      <img src="docs/assets/screenshots/reader-dark.png#gh-dark-mode-only" width="400" alt="armari PDF reader in dark mode with a white page, the annotations sidebar, and highlights">
      <img src="docs/assets/screenshots/reader-light.png#gh-light-mode-only" width="400" alt="armari PDF reader in light mode with a white page, the annotations sidebar, and highlights">
      <br><sub>PDF reader with outline, annotations, and paper-surface toggle</sub>
    </td>
    <td align="center">
      <img src="docs/assets/screenshots/search-dark.png#gh-dark-mode-only" width="400" alt="armari command and hybrid search palette in dark mode">
      <img src="docs/assets/screenshots/search-light.png#gh-light-mode-only" width="400" alt="armari command and hybrid search palette in light mode">
      <br><sub>Command and hybrid search jumping straight to matched pages</sub>
    </td>
  </tr>
</table>

<p align="center">
  <img src="docs/assets/screenshots/graph-dark.png#gh-dark-mode-only" width="820" alt="armari citation graph in dark mode showing one paper with its 40 citation neighbors">
  <img src="docs/assets/screenshots/graph-light.png#gh-light-mode-only" width="820" alt="armari citation graph in light mode showing one paper with its 40 citation neighbors">
  <br><sub>Local citation graph colored by publication year with neighbor context</sub>
</p>

## Architecture

Every entrypoint routes through a single operation registry in `app`, with strict downward dependencies (`transport` to `app` to `domain` to `platform`) and zero cgo.

<p align="center">
  <img src="docs/assets/diagrams/architecture-dark.svg#gh-dark-mode-only" width="820" alt="armari four-layer architecture routing Desktop, CLI, HTTP, and MCP entrypoints through op.Registry and resident host to domain packages and SQLite (dark)">
  <img src="docs/assets/diagrams/architecture-light.svg#gh-light-mode-only" width="820" alt="armari four-layer architecture routing Desktop, CLI, HTTP, and MCP entrypoints through op.Registry and resident host to domain packages and SQLite (light)">
</p>

## MCP

Connect Claude Code over stdio (forwards to the running desktop app or auto-starts the headless daemon):

```sh
claude mcp add --transport stdio armari -- armari mcp
```

Or add armari to `~/.codex/config.toml` for OpenAI Codex:

```toml
[mcp_servers.armari]
command = "armari"
args = ["mcp"]
```

## Documentation

| Document | Covers |
| --- | --- |
| [Documentation index](docs/README.md) | All guides in English, 简体中文, and 日本語 |
| [Installation](docs/en/get-started/installation.md) & [Quickstart](docs/en/get-started/quickstart.md) | Installing, creating a library, importing PDFs, and searching |
| [Operations reference](docs/en/reference/operations.md) | Generated CLI subcommands, MCP tools, and exit codes |
| [Architecture](docs/architecture.md) & [Subsystems](docs/subsystems/README.md) | Four-layer layout, package boundaries, and subsystem internals |
| [Contributing guide](CONTRIBUTING.md) | Building from source, tests, code conventions, and doc generation |
| [Security policy](SECURITY.md) | Vulnerability reporting and supported release policy |
| [Changelog](CHANGELOG.md) | Release notes and version history |

## Acknowledgements

armari's design and implementation draw on ideas and foundations from across the ecosystem:

- **Reference management & reading workflows:** paperlib, Zotero, and Lattice.
- **Memory & retrieval:** gbrain and hindsight.
- **Visual design:** Tolaria. **Resident daemon & CLI:** magpie.
- **Core runtime & rendering dependencies:** [mygo](https://github.com/egoist/mygo), PDFium / `@embedpdf`, [citeproc-go](https://github.com/signalridge/citeproc-go), and [River](https://github.com/riverqueue/river).

## License

Licensed under [AGPL-3.0-or-later](LICENSE). Third-party attributions are listed in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
