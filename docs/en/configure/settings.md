# Settings (`config.toml`)

All persistent application, service, MCP, remote server, and runtime settings live in a single TOML file (`config.toml`). You can edit it directly, inspect it from the desktop Settings window, or update keys safely via `armari config`.

## Config file location

| Platform | Default path | Override |
|---|---|---|
| macOS | `~/.config/armari/config.toml` | `--config` or `ARMARI_CONFIG` |
| Linux | `${XDG_CONFIG_HOME:-~/.config}/armari/config.toml` | `--config` or `ARMARI_CONFIG` |
| Windows | `%APPDATA%\armari\config.toml` | `--config` or `ARMARI_CONFIG` |

Note that on macOS armari always uses `~/.config/armari/config.toml` and ignores `XDG_CONFIG_HOME` unless overridden via `--config` or `ARMARI_CONFIG`.

## Inspecting and updating keys

Every setting has a reload class (`live` or `restart`). Live settings take effect immediately; restart settings require restarting the desktop app or `armari daemon restart`.

```sh
armari config list
armari config get ui.theme
armari config set ui.theme=dark logging.level=debug
armari config unset ui.keymap.theme.cycle
```

## Section reference

### `[ui]` and `[ui.keymap]`

- `language` (`"system"` or BCP 47 tag, live): UI locale (`en`, `zh-Hans`, `zh-Hant`, `ja`, `de`).
- `theme` (`"system" | "light" | "dark"`, live).
- `[ui.keymap]` (live): Map any desktop action ID to a keybinding string (set `""`, `"none"`, or `"unbound"` to clear). Supported action IDs include `palette.toggle` (`CmdOrCtrl+K`), `cite.quickPaste` (`CmdOrCtrl+Shift+P`), `agent.copyContext` (`CmdOrCtrl+Shift+A`), `agent.mcpInfo` (`CmdOrCtrl+Shift+M`), `cite.copyBibtex` (`CmdOrCtrl+Shift+C`), `file.import.files` (`CmdOrCtrl+O`), `file.import.folder` (`CmdOrCtrl+Shift+O`), `file.import.zotero`, `import.open` (`CmdOrCtrl+I`), `settings.open` (`CmdOrCtrl+,`), `sidebar.toggle` (`CmdOrCtrl+\`), `theme.cycle`, `library.next` (`J`), `library.prev` (`K`), `library.openReader` (`Enter`), and `overlay.escape` (`Escape`).

### `[logging]`

- `level` (`"debug" | "info" | "warn" | "error"`, default `"info"`, live).
- `format` (`"text" | "json"`, default `"text"`, restart).
- `include_content` (`false` by default, live): When `false`, abstracts, notes, and PDF body text are omitted from logs.
- `max_size_mb` (`1..10240`, default `20`, restart) and `max_files` (`1..100`, default `5`, restart).

### `[privacy]`, `[services.*]`, and `[discover.sources]`

- `[privacy]` (all live): Global `default_network_mode`, outbound feature toggles (`scrape_identifier`, `scrape_title`, `download_pdf`, `layout_parse`, `embedding`, `extract`, `update_check`), and `crossref_mailto`. See [Privacy](privacy.md).
- `[services.grobid]`, `[services.docling]`, `[services.mineru]`, `[services.paddleocr]`, `[services.embedding]`, `[services.rerank]`, `[services.llm]`, `[services.anthropic]`: See [Services](services.md).
- `[discover.sources]` (live): Per-source enable booleans for `arxiv`, `crossref`, `dblp`, `openalex`, `semanticscholar`, `europepmc`, `pubmed`, `openreview`, `lacuna`, and `alphaxiv`.

### `[mcp]` and `[remote]`

- `[mcp]`: `http_enabled` (`false`, restart), `http_host` (`"127.0.0.1"`, loopback only, restart), `http_port` (`43115`, restart), `http_token` (`SecretRef`, live), `allowed_origins` (`[]`, live), and `[mcp.tools]` (`map[string]bool`, live). See [MCP integration](../integrate/mcp.md).
- `[remote]` (all restart): `enabled`, `listen`, `public_url`, `tls_cert`, `tls_key`, `trusted_proxies`, `web_ui_enabled`, and `allow_dynamic_registration`. See [Headless server](../integrate/server.md).

### `[runtime]` and `[secrets]`

- `[runtime]`: `pause_on_battery` (`false`, live), `parse_concurrency` (`2`, range `1..16`, restart), `parse_remote_concurrency` (`4`, range `1..16`, restart), `source_url` (live).
- `[secrets]`: `backend` (`""`, `"keychain"`, `"headless_readonly"`, `"plaintext_file"`, `"memory"`, restart) and `file_path` (required for `"plaintext_file"`, restart). See [Storage and secrets](storage-and-secrets.md).

## Related pages

- [Files and directories](../reference/files.md): full layout of `dataDir`, `libraryDir`, and `config.toml`.
- [Environment reference](../reference/environment.md): runtime overrides for configuration and paths.
