# Overview

armari is a local-first reference manager that ships as a single binary for the macOS and Windows desktop app, the CLI, an MCP server, and a headless Linux server.

PDFs, annotations, notes, and full-text indexes stay on your machine in SQLite and a managed attachment folder. A new library starts in `offline` mode and makes zero outbound network requests until you turn on metadata lookup, online search, or remote services.

<img src="../../assets/diagrams/ingest-pipeline-dark.svg#gh-dark-mode-only" alt="armari ingest and retrieval pipeline">
<img src="../../assets/diagrams/ingest-pipeline-light.svg#gh-light-mode-only" alt="armari ingest and retrieval pipeline">

## What armari does

- Imports PDFs, DOIs, arXiv IDs, PMIDs, BibTeX, RIS, EndNote, CSL-JSON, and Zotero 7 libraries.
- Parses PDFs locally with an embedded PDFium WebAssembly worker, or routes them to GROBID, Docling, MinerU, or PaddleOCR.
- Indexes abstracts, notes, annotations, and full text into SQLite FTS5 and int8 vectors for keyword, semantic, and hybrid search.
- Renders PDFs in a built-in WASM reader with highlights, underlines, region image captures, notes, and system CJK fallback fonts.
- Generates stable citation keys and formats bibliographies with CSL 1.0.2 (`apa`, `gb-t-7714-2015`, `ieee`, `chicago-author-date`) plus BibTeX, BibLaTeX, RIS, and CSL-JSON export. You can add your own CSL styles.
- Builds a local citation graph from parsed references and expands 1-hop neighbors through OpenAlex or Semantic Scholar when approved.

## One binary, four surfaces

Every surface talks to the same resident host and dispatches through a shared operation registry.

| Surface | Entry point | Purpose |
|---|---|---|
| Desktop app | `armari` (macOS, Windows) | Native WebView workspace, Quick Paste floating window, menu bar tray |
| CLI | `armari <noun> <verb>` | Thin client over a local Unix socket; auto-starts a windowless daemon when needed |
| MCP server | `armari mcp` or `/mcp` | Stdio and Streamable HTTP tools for Claude Code, Claude Desktop, OpenAI Codex, and Cursor |
| Headless server | `armari serve` | Always-on daemon with `/api/v1/*` HTTP API, embedded Web UI, OAuth 2.1, and WebAuthn passkeys |

## Privacy boundaries

Every outbound HTTP call passes a fail-closed privacy gate before leaving the process.

<img src="../../assets/diagrams/privacy-modes-dark.svg#gh-dark-mode-only" alt="armari outbound privacy gate">
<img src="../../assets/diagrams/privacy-modes-light.svg#gh-light-mode-only" alt="armari outbound privacy gate">

- New libraries default to `offline`.
- Papers marked Private never leave the machine in metadata lookups, citation graph expansions, external non-loopback parsers, or remote MCP responses.
- Credentials live in the OS keychain, environment variables, systemd credentials, or an opt-in `0600` plaintext file. They are never stored in SQLite or `config.toml`.

## Status

armari is pre-1.0 software licensed under `AGPL-3.0-or-later`. Database schema changes ship as numbered forward migrations; armari backs up `armari.db` to `armari.db.pre-v<N>-to-v<M>.bak` before upgrading on startup or restore. Operation contracts may still change before 1.0.

## Next steps

- [Installation](installation.md): install on macOS, Linux, Docker, or build from source.
- [Quickstart](quickstart.md): import a PDF, search it, annotate it, and export a citation.
- [Privacy](../configure/privacy.md): understand network modes and per-host approvals.
- [MCP integration](../integrate/mcp.md): connect Claude Code, Codex, or Cursor to your library.
