# 配置项参考（`config.toml`）

所有持久化应用设置、AI 与解析服务、MCP、远程服务端和运行时选项都存储在单个 `config.toml` 文件中。你可以直接编辑该文件，在桌面端设置窗口调整，或通过 `armari config` 命令原子修改。

## 配置文件路径

| 平台 | 默认路径 | 覆盖方式 |
|---|---|---|
| macOS | `~/.config/armari/config.toml` | `--config` 或 `ARMARI_CONFIG` |
| Linux | `${XDG_CONFIG_HOME:-~/.config}/armari/config.toml` | `--config` 或 `ARMARI_CONFIG` |
| Windows | `%APPDATA%\armari\config.toml` | `--config` 或 `ARMARI_CONFIG` |

在 macOS 上，armari 固定使用 `~/.config/armari/config.toml` 并忽略 `XDG_CONFIG_HOME`，除非显式传入 `--config` 或 `ARMARI_CONFIG`。

## 查看与修改配置

每个配置键都标注了重载类型（`live` 或 `restart`）。`live` 项写入即生效；`restart` 项需要重启桌面应用或执行 `armari daemon restart`。

```sh
armari config list
armari config get ui.theme
armari config set ui.theme=dark logging.level=debug
armari config unset ui.keymap.theme.cycle
```

## 主要配置段落

### `[ui]` 与 `[ui.keymap]`

- `language`（`"system"` 或 BCP 47 标签，`live`）：界面语言（`en`、`zh-Hans`、`zh-Hant`、`ja`、`de`）。
- `theme`（`"system" | "light" | "dark"`，`live`）。
- `[ui.keymap]`（`live`）：将桌面操作 ID 映射到快捷键（设为 `""`、`"none"` 或 `"unbound"` 可解绑）。支持的操作包括 `palette.toggle`（`CmdOrCtrl+K`）、`cite.quickPaste`（`CmdOrCtrl+Shift+P`）、`agent.copyContext`（`CmdOrCtrl+Shift+A`）、`agent.mcpInfo`（`CmdOrCtrl+Shift+M`）、`cite.copyBibtex`（`CmdOrCtrl+Shift+C`）、`file.import.files`（`CmdOrCtrl+O`）、`file.import.folder`（`CmdOrCtrl+Shift+O`）、`file.import.zotero`、`import.open`（`CmdOrCtrl+I`）、`settings.open`（`CmdOrCtrl+,`）、`sidebar.toggle`（`CmdOrCtrl+\`）、`theme.cycle`、`library.next`（`J`）、`library.prev`（`K`）、`library.openReader`（`Enter`）与 `overlay.escape`（`Escape`）。

### `[logging]`

- `level`（`"debug" | "info" | "warn" | "error"`，默认 `"info"`，`live`）。
- `format`（`"text" | "json"`，默认 `"text"`，`restart`）。
- `include_content`（默认 `false`，`live`）：设为 `false` 时不在日志中输出摘要、笔记和 PDF 正文片段。
- `max_size_mb`（`1..10240`，默认 `20`，`restart`）与 `max_files`（`1..100`，默认 `5`，`restart`）。

### `[privacy]`、`[services.*]` 与 `[discover.sources]`

- `[privacy]`（全部 `live`）：全局 `default_network_mode`、7 项外发开关（`scrape_identifier`、`scrape_title`、`download_pdf`、`layout_parse`、`embedding`、`extract`、`update_check`）以及 `crossref_mailto`。见[隐私设置](privacy.md)。
- `[services.grobid]`、`[services.docling]`、`[services.mineru]`、`[services.paddleocr]`、`[services.embedding]`、`[services.rerank]`、`[services.llm]`、`[services.anthropic]`：见[AI 与解析服务](services.md)。
- `[discover.sources]`（`live`）：按数据源开关 `arxiv`、`crossref`、`dblp`、`openalex`、`semanticscholar`、`europepmc`、`pubmed`、`openreview`、`lacuna`、`alphaxiv`。

### `[mcp]` 与 `[remote]`

- `[mcp]`：`http_enabled`（`false`，`restart`）、`http_host`（默认 `"127.0.0.1"`，仅限回环，`restart`）、`http_port`（`43115`，`restart`）、`http_token`（`SecretRef`，`live`）、`allowed_origins`（`[]`，`live`）以及 `[mcp.tools]`（`map[string]bool`，`live`）。见[MCP 集成](../integrate/mcp.md)。
- `[remote]`（全部 `restart`）：`enabled`、`listen`、`public_url`、`tls_cert`、`tls_key`、`trusted_proxies`、`web_ui_enabled`、`allow_dynamic_registration`。见[无头服务端](../integrate/server.md)。

### `[runtime]` 与 `[secrets]`

- `[runtime]`：`pause_on_battery`（`false`，`live`）、`parse_concurrency`（`2`，范围 `1..16`，`restart`）、`parse_remote_concurrency`（`4`，范围 `1..16`，`restart`）、`source_url`（`live`）。
- `[secrets]`：`backend`（`""`、`"keychain"`、`"headless_readonly"`、`"plaintext_file"`、`"memory"`，`restart`）与 `file_path`（仅 `"plaintext_file"` 必填，`restart`）。见[存储与密钥](storage-and-secrets.md)。

## 相关页面

- [文件与目录参考](../reference/files.md)：`dataDir`、`libraryDir` 与 `config.toml` 目录布局。
- [环境变量参考](../reference/environment.md)：路径与运行参数的环境变量覆盖项。
