# 設定リファレンス（`config.toml`）

永続化されるアプリケーション設定、AI・解析サービス、MCP、リモートサーバー、ランタイム設定はすべて 1 つの `config.toml` ファイルで管理します。直接編集するほか、デスクトップの設定画面や `armari config` コマンドから安全に変更できます。

## 設定ファイルの場所

| プラットフォーム | 既定のパス | 上書き方法 |
|---|---|---|
| macOS | `~/.config/armari/config.toml` | `--config` または `ARMARI_CONFIG` |
| Linux | `${XDG_CONFIG_HOME:-~/.config}/armari/config.toml` | `--config` または `ARMARI_CONFIG` |
| Windows | `%APPDATA%\armari\config.toml` | `--config` または `ARMARI_CONFIG` |

macOS では `--config` や `ARMARI_CONFIG` を明示しない限り `XDG_CONFIG_HOME` を無視し、常に `~/.config/armari/config.toml` を参照します。

## 設定の確認と変更

各キーには反映区分（`live` または `restart`）があります。`live` は即座に反映され、`restart` はデスクトップアプリの再起動または `armari daemon restart` が必要です。

```sh
armari config list
armari config get ui.theme
armari config set ui.theme=dark logging.level=debug
armari config unset ui.keymap.theme.cycle
```

## セクション別リファレンス

### `[ui]` と `[ui.keymap]`

- `language`（`"system"` または BCP 47 タグ、`live`）: UI ロケール（`en`、`zh-Hans`、`zh-Hant`、`ja`、`de`）。
- `theme`（`"system" | "light" | "dark"`、`live`）。
- `[ui.keymap]`（`live`）: デスクトップアクション ID にキー割り当てを指定します（`""`、`"none"`、`"unbound"` で解除）。対象 ID は `palette.toggle`（`CmdOrCtrl+K`）、`cite.quickPaste`（`CmdOrCtrl+Shift+P`）、`agent.copyContext`（`CmdOrCtrl+Shift+A`）、`agent.mcpInfo`（`CmdOrCtrl+Shift+M`）、`cite.copyBibtex`（`CmdOrCtrl+Shift+C`）、`file.import.files`（`CmdOrCtrl+O`）、`file.import.folder`（`CmdOrCtrl+Shift+O`）、`file.import.zotero`、`import.open`（`CmdOrCtrl+I`）、`settings.open`（`CmdOrCtrl+,`）、`sidebar.toggle`（`CmdOrCtrl+\`）、`theme.cycle`、`library.next`（`J`）、`library.prev`（`K`）、`library.openReader`（`Enter`）、`overlay.escape`（`Escape`）です。

### `[logging]`

- `level`（`"debug" | "info" | "warn" | "error"`、既定 `"info"`、`live`）。
- `format`（`"text" | "json"`、既定 `"text"`、`restart`）。
- `include_content`（既定 `false`、`live`）: `false` のとき抄録・ノート・PDF 本文テキストをログへ出力しません。
- `max_size_mb`（`1..10240`、既定 `20`、`restart`）および `max_files`（`1..100`、既定 `5`、`restart`）。

### `[privacy]`、`[services.*]`、`[discover.sources]`

- `[privacy]`（すべて `live`）: 全体の `default_network_mode`、機能別送信トグル（`scrape_identifier`、`scrape_title`、`download_pdf`、`layout_parse`、`embedding`、`extract`、`update_check`）、`crossref_mailto`。詳細は[プライバシー設定](privacy.md)を参照してください。
- `[services.grobid]`、`[services.docling]`、`[services.mineru]`、`[services.paddleocr]`、`[services.embedding]`、`[services.rerank]`、`[services.llm]`、`[services.anthropic]`: 詳細は[AI・解析サービス](services.md)を参照してください。
- `[discover.sources]`（`live`）: `arxiv`、`crossref`、`dblp`、`openalex`、`semanticscholar`、`europepmc`、`pubmed`、`openreview`、`lacuna`、`alphaxiv` ごとの有効フラグ。

### `[mcp]` と `[remote]`

- `[mcp]`: `http_enabled`（`false`、`restart`）、`http_host`（`"127.0.0.1"`、ループバック専用、`restart`）、`http_port`（`43115`、`restart`）、`http_token`（`SecretRef`、`live`）、`allowed_origins`（`[]`、`live`）、`[mcp.tools]`（`map[string]bool`、`live`）。詳細は[MCP 連携](../integrate/mcp.md)を参照してください。
- `[remote]`（すべて `restart`）: `enabled`、`listen`、`public_url`、`tls_cert`、`tls_key`、`trusted_proxies`、`web_ui_enabled`、`allow_dynamic_registration`。詳細は[ヘッドレスサーバー](../integrate/server.md)を参照してください。

### `[runtime]` と `[secrets]`

- `[runtime]`: `pause_on_battery`（`false`、`live`）、`parse_concurrency`（`2`、範囲 `1..16`、`restart`）、`parse_remote_concurrency`（`4`、範囲 `1..16`、`restart`）、`source_url`（`live`）。
- `[secrets]`: `backend`（`""`、`"keychain"`、`"headless_readonly"`、`"plaintext_file"`、`"memory"`、`restart`）および `file_path`（`"plaintext_file"` 時は必須、`restart`）。詳細は[ストレージとシークレット](storage-and-secrets.md)を参照してください。

## 関連ページ

- [ファイルとディレクトリ](../reference/files.md): `dataDir`、`libraryDir`、`config.toml` の全体配置。
- [環境変数リファレンス](../reference/environment.md): 設定パスと動作を切り替える環境変数一覧。
