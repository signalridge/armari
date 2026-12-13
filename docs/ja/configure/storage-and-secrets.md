# ストレージとシークレット

armari はアプリ状態（`dataDir`）、ユーザー添付ファイル（`libraryDir`）、設定ファイル（`config.toml`）、認証情報（`[secrets]`）を分離して管理します。これによりバックアップや複数ライブラリの切り替え、ヘッドレス構成が扱いやすくなります。

## データディレクトリとライブラリディレクトリ

- **`dataDir`**: `device.db`（ライブラリ登録簿・プライバシー設定・OAuth クライアント・トークン）、`armari.db`（既定ライブラリ DB＋FTS5＋int8 ベクトル）、名前付きライブラリの `libraries/<name>/armari.db`、取得済み `models/`、`sync/`、`logs/`、`backups/`、デーモンの Unix ソケット（`armari.sock`）を格納します。
- **`libraryDir`**: 管理 PDF（`papers/<2-hex-shard>/<paper_id>/<filename>`）と解析済み成果物（`derived/<sha256>/<parser>-<version>-<config_hash>/`）を保存します。CLI で追加した名前付きライブラリの既定保存先は `<dataDir>/libraries/<name>/library/` です。

`dataDir` や SQLite ファイルを iCloud Drive・Dropbox・OneDrive などのクラウド同期フォルダや NFS/SMB マウント上に置かないでください。WAL ロック競合によりデータベース破損の恐れがあるため、`armari doctor` がこれらを自動検出して警告・エラーを出します。

メンテナンスロック下で管理用添付ディレクトリを安全に移動する場合:

```sh
armari library move --target-dir /Volumes/Research/armari-library
```

追加の名前付きライブラリを作成して参照する場合:

```sh
armari library init --library work --library-dir ~/work-papers
armari -L work paper counts
```

## バックアップと復元

稼働中のライブラリは SQLite WAL モードを使うため、アプリやデーモン起動中に `cp` で `armari.db` を直接コピーしないでください。オンラインバックアップコマンドを使用します。

```sh
armari backup /path/to/backup-2026-12-13
```

`--include-linked` を指定すると、リンク添付されている外部 PDF の実体もバックアップに含められます。新しい空のデータディレクトリへ復元する手順（復元先でデーモンが動いていない状態）:

```sh
armari restore /path/to/backup-2026-12-13 /path/to/new-data-dir
```

## シークレット保存バックエンド

API キー、HTTP Bearer トークン、同期用資格情報は SQLite や `config.toml` の平文項目には書き込まれず、`config.toml` の `[secrets] backend` で選択した次の 4 つのバックエンドのいずれかで扱われます（環境変数 `ARMARI_SECRET_STORE` はテストや使い捨てサンドボックス向けの `memory` 指定のみ有効で、他の値は無視されます）。

| バックエンド | 想定環境 | 動作 |
|---|---|---|
| `keychain` | macOS / デスクトップ Linux / Windows | OS のキーチェーン・Secret Service・資格情報マネージャーを使用 |
| `headless_readonly` | ヘッドレス Linux / systemd / Docker | `ARMARI_SECRET_<SLOT_UPPER>` 環境変数または `$CREDENTIALS_DIRECTORY/<slot>` を読み取り専用で参照 |
| `plaintext_file` | キーチェーン常駐がない環境 | `secrets.file_path` に JSON で保存（親ディレクトリ `0700`、ファイル `0600` が必須） |
| `memory` | テスト・使い捨てサンドボックス | プロセス内メモリのみに保持しディスクに保存しない |

`backend = ""` にしておくと環境に応じて自動選択されます（デスクトップでは OS キーチェーン、ヘッドレス環境では環境変数/資格情報ディレクトリを使用）。書き込み可能なスロットは CLI から管理できます。

```sh
armari secret list
armari secret set --slot llm_api_key --value "sk-..."
armari secret rotate --slot mcp_http_token
armari secret delete --slot mineru_api_token
```

## `config.toml` からのシークレット参照

`[services.*]` や `[mcp].http_token` にシークレットを渡す際は、参照キーを 1 つだけ指定する `SecretRef` テーブルを使用します（v1 ではコマンド実行型の `command` 参照は拒否されます）。

```toml
[services.llm]
provider = "openai"
model = "gpt-4o-mini"
api_key = { env = "OPENAI_API_KEY" }

[services.embedding]
provider = "jina"
api_key = { store = "embedding_api_key" }

[mcp]
http_token = { file = "/run/secrets/armari_mcp_token" }
```

定義済みの標準スロット名は `embedding_api_key`、`llm_api_key`、`openai_api_key`、`anthropic_api_key`、`gemini_api_key`、`rerank_api_key`、`mcp_http_token`、`semanticscholar_api_key`、`openalex_api_key`、`pubmed_api_key`、`alphaxiv_api_key`、`mineru_api_token`、`paddleocr_api_token` です。

## 関連ページ

- [環境変数リファレンス](../reference/environment.md): `ARMARI_DATA_DIR`、`ARMARI_LIBRARY_DIR`、`ARMARI_SECRET_*`、テスト専用の `ARMARI_SECRET_STORE=memory`。
- [ファイルとディレクトリ](../reference/files.md): DB・PDF・モデル・バックアップのディレクトリ構成。
