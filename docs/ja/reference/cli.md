# CLI リファレンス

`armari` バイナリは対話的な端末操作とスクリプト自動化の双方に使えます。各サブコマンドの正確なフラグは `armari <command> --help`（または `armari <noun> <verb> --help`）で確認できます。

## グローバルフラグ

すべてのサブコマンドで、コマンドラインの任意の位置に次のフラグを指定できます。

| フラグ | 既定値 | 説明 |
|---|---|---|
| `-L`, `--library <name>` | 既定ライブラリ | 操作対象の名前付きライブラリを指定 |
| `--library-dir <path>` | ライブラリ設定値 | 添付ファイルディレクトリの保存先を上書き |
| `--config <path>` | OS 既定パス | `config.toml` のパスを上書き（明示指定時に存在しないとエラー） |
| `--data <path>` | OS データパス | アプリデータディレクトリ（`dataDir`）を上書き |
| `--runtime-dir <path>` | `--data` と同じ | デーモンソケットとロックファイルの格納先を上書き |
| `--json` | `false` | 標準出力にコンパクトな JSON を出力 |
| `-q`, `--quiet` | `false` | 標準エラー出力の不要な診断メッセージを抑止 |
| `--no-input` | `false` | 対話入力を求めずエラーで終了 |
| `-y`, `--yes` | `false` | 非対話モードで破壊的操作を自動確認 |
| `--dry-run` | `false` | 状態を変更せず入力検証と実行計画を表示 |
| `-v`, `--version` | - | バージョンを表示して終了 |
| `-h`, `--help` | - | コマンドのヘルプを表示 |

## スタンドアロンコマンド

| コマンド | 概要 |
|---|---|
| `armari serve` | ヘッドレス常駐デーモンを起動（`--auto`、`--version`、`--idle-timeout`、`--drain-linger`、`--standby-interval`、`--http-listen`、`--remote-listen`、`--allow-network-fs`） |
| `armari mcp` | 常駐デーモンへ中継する stdio MCP クライアントを起動（`--log-file`） |
| `armari daemon {start,stop,restart,status}` | バックグラウンドデーモンを管理 |
| `armari healthcheck` | デーモンを自動起動せずに準備完了状態を確認 |
| `armari doctor` | 設定、DB、シークレットストア、クラウド同期警告、ライブラリ紐付けを診断 |
| `armari config {list,get,set,unset}` | 常駐デーモン経由で `config.toml` を確認・アトミック更新 |
| `armari embed {profiles,status,fetch,import,verify}` | SHA-256 検証付きの内蔵埋め込み・リランカーモデルを管理 |
| `armari library {init,list,move,rename,delete,sync-organized}` | ライブラリの作成・一覧・名称変更・削除・添付フォルダ移動、CSV からの整理済みファイル同期 |
| `armari backup [<dest-dir>]` | DB と管理ファイルの整合オンラインバックアップを作成（`--include-linked`） |
| `armari restore <backup-dir> <new-data-dir>` | 新しい空のデータディレクトリへバックアップを復元 |
| `armari eval {search,metadata}` | 検索品質とメタデータ精度の組み込み評価スイートを実行 |
| `armari completion {bash,zsh,fish,powershell}` | シェル補完スクリプトを出力 |

## 操作コマンドグループ（`armari <noun> <verb>`）

| 分野 | コマンドグループ |
|---|---|
| ライブラリ・ファイル | `paper`、`attachment`、`import`、`metadata`、`scrape`、`note`、`annotation`、`annotation-template`、`collection`、`collection-bib`、`tag`、`smart-filter`、`library-setting` |
| 閲覧・検索・引用 | `search`、`index`、`citation`、`citation-style`、`citation-template`、`reference`、`graph`、`comparison`、`extraction`、`extraction-schema`、`extraction-edit`、`llm`、`model` |
| 探索・購読・同期 | `discover`、`discover-auth`、`feed`、`scholar`、`site`、`subscription`、`sync`、`sync-conflict`、`sync-remote` |
| プライバシー・MCP・認証 | `app`、`approval`、`audit`、`job`、`locale`、`mcp-client`、`mcp-policy`、`notice`、`oauth-client`、`passkey`、`privacy`、`secret`、`service`、`setting`、`skill`、`token` |

## 終了コード

| コード | 状態 |
|---|---|
| `0` | 成功（`doctor` の警告を含む） |
| `1` | 内部エラー、I/O エラー、`healthcheck` 異常 |
| `2` | 不正な引数、非対応操作、または JSON 構文エラー |
| `3` | 権限・スコープ・認証・プライバシーポリシーによる拒否 |
| `4` | 対象リソースが存在しない |
| `5` | 競合、重複、カーソル期限切れ、またはスキーマ不一致 |
| `6` | デーモン利用不可、タイムアウト、または上流レート制限 |
| `7` | `job wait` / `--wait` の対象ジョブが `failed` または `canceled` で終了 |
| `130` | `SIGINT` による中断 |

## 関連ページ

- [操作・CLI リファレンス一覧](operations.md): コードから自動生成された全操作・MCP ツール・フラグ・終了コードの一覧。
- [CLI 自動化](../integrate/cli.md): `jq` 連携例やジョブ待機パターン。
- [環境変数リファレンス](environment.md): CLI フラグや既定値を上書きする環境変数。
