# 環境変数

優先順位は CLI フラグ ＞ 環境変数 ＞ OS 既定パスおよび `config.toml` のフォールバック値の順です。

## パスとストレージ

| 変数 | 効果 | 対応する CLI フラグ |
|---|---|---|
| `ARMARI_CONFIG` | `config.toml` のパス | `--config` |
| `ARMARI_DATA_DIR` | アプリ状態ディレクトリ（`device.db`、`armari.db`、ログ、モデル） | `--data` |
| `ARMARI_LIBRARY_DIR` | 管理用添付ディレクトリ（`papers/`、`derived/`） | `--library-dir` |
| `ARMARI_MODELS_DIR` | 検索評価スイート実行時のモデルディレクトリ上書き | - |
| `ARMARI_PDFIUM_CACHE_DIR` | PDFium WASM キャッシュの格納ディレクトリ | - |

デーモンの Unix ソケットとロックファイルのディレクトリを変更するには、CLI の `--runtime-dir` フラグを使用してください（既定は `dataDir` と同じです）。Linux では `XDG_CONFIG_HOME`（設定）および `XDG_DATA_HOME`（データ）を参照します。macOS では `ARMARI_*` を明示しない限り `XDG_*` を無視し、常に `~/.config/armari/config.toml` と `~/Library/Application Support/armari` を使用します。Windows では `APPDATA` が基準ディレクトリになります。

## デーモンとランタイム制御

| 変数 | 値 | 効果 |
|---|---|---|
| `ARMARI_SERVE_LISTEN` | `host:port` | `config.toml` を書き換えずに今回の `armari serve` リスナーアドレスを上書き |
| `ARMARI_DRAIN` | 秒数整数または Go Duration（例: `10s`） | 終了時に HTTP 接続を閉じるまでのドレイン待機時間（既定 `7s`） |
| `ARMARI_FEATURE_REMOTE_SYNC` | `1` または `true` | オプトインのマルチデバイス同期コマンドと UI を有効化 |

## シークレットとクライアント連携

| 変数 | 対象 | 効果 |
|---|---|---|
| `ARMARI_SECRET_STORE` | シークレットルーター | テスト・使い捨てサンドボックス向けに `memory` のみ指定可能（他の値は無視されます。通常は `config.toml` の `[secrets] backend` で指定） |
| `ARMARI_SECRET_<SLOT_UPPER>` | `headless_readonly` | 環境変数から個別のシークレットスロットを読み取り専用で供給 |
| `CREDENTIALS_DIRECTORY` | systemd `LoadCredential=` | `headless_readonly` が `<slot>` 名の資格情報ファイルを読み取るディレクトリ |
| `ARMARI_MCP_TOKEN` | MCP クライアント設定 | 生成される HTTP 設定スニペットが参照（`Authorization: Bearer ${ARMARI_MCP_TOKEN}`） |

サポートされている `ARMARI_SECRET_<SLOT_UPPER>` 変数一覧:

- `ARMARI_SECRET_EMBEDDING_API_KEY`
- `ARMARI_SECRET_LLM_API_KEY`
- `ARMARI_SECRET_OPENAI_API_KEY`
- `ARMARI_SECRET_ANTHROPIC_API_KEY`
- `ARMARI_SECRET_GEMINI_API_KEY`
- `ARMARI_SECRET_RERANK_API_KEY`
- `ARMARI_SECRET_MCP_HTTP_TOKEN`
- `ARMARI_SECRET_SEMANTICSCHOLAR_API_KEY`
- `ARMARI_SECRET_OPENALEX_API_KEY`
- `ARMARI_SECRET_PUBMED_API_KEY`
- `ARMARI_SECRET_ALPHAXIV_API_KEY`
- `ARMARI_SECRET_MINERU_API_TOKEN`
- `ARMARI_SECRET_PADDLEOCR_API_TOKEN`

任意の環境変数名（例: `OPENAI_API_KEY`）を `config.toml` から参照するには、`api_key = { env = "OPENAI_API_KEY" }` のように `SecretRef` を記述してください。

## 関連ページ

- [ストレージとシークレット](../configure/storage-and-secrets.md): バックエンド比較と `SecretRef` 構文。
- [ファイルとディレクトリ](files.md): macOS・Linux・Windows 別の既定配置。
- [ヘッドレスサーバー](../integrate/server.md): systemd と Docker での環境設定。
