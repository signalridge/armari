# CLI 自動化

armari のデスクトップ操作と MCP ツールはすべて共通のローカルホストと操作レジストリを経由するため、シェルスクリプトから構造化 JSON と確定的な終了コードを用いて取り込み・検索・引用整形・バックアップを自動化できます。

## CLI の接続モデル

ほとんどのサブコマンド（`armari <noun> <verb>`）はデータディレクトリ（または `--runtime-dir`）上の Unix ドメインソケットに接続する軽量クライアントです。

- 同じデータディレクトリでデスクトップアプリまたは `armari serve` がすでに起動していれば、そのまま既存プロセスへ要求を送ります。
- デーモンが動いていない場合、大半のコマンドはウィンドウなしのバックグラウンドデーモン（`armari serve --auto`）を自動起動し、アイドルタイムアウト後に終了させます。
- 状態確認用のコマンド（`armari doctor`、`armari healthcheck`、`armari daemon status`）はデーモンを自動起動せずに環境を検査します。

## スクリプト向けフラグと JSON 入出力

グローバルフラグはコマンドラインのどの位置にでも指定できます。

| フラグ | 用途 |
|---|---|
| `--json` | 標準出力にコンパクト JSON を出し、診断メッセージは標準エラー出力へ分離 |
| `-q`, `--quiet` | 不要な診断メッセージを抑止 |
| `--no-input` | 対話プロンプトで待機せず即座にエラー終了 |
| `-y`, `--yes` | 非対話実行時に破壊的操作の確認を自動承認 |
| `--dry-run` | 書き込みを行わず引数の検証と実行予定を表示 |
| `-L`, `--library <name>` | 既定ライブラリではなく名前付きライブラリを対象にする |
| `--input <json\|@file\|->` | JSON ペイロードを直接指定、またはファイル `@path`・標準入力 `-` から読み込み |

`jq` と組み合わせた自動化の例:

```sh
# パッセージ検索から論文 ID・ページ番号・抜粋を取得
armari passage search --query "kv cache quantization" --json \
  | jq -r '.data[] | "\(.paperId)\tp.\(.locator.page // "-")\t\(.text)"'

# 名前付きライブラリの 2024 年以降の論文を 50 件取得
armari -L lab-reading paper list --filter 'year>=2024 tag:systems' --limit 50 --json

# コレクションを BibTeX へ書き出し
armari citation export --format bibtex --collection col_01abc...
```

PDF 解析、インデックス再構築、リモート同期などの非同期ジョブは、ジョブ ID を取得して完了を待機できます。

```sh
job_id=$(armari import file --path /path/to/paper.pdf --json | jq -r '.queuedJobs[0].id // empty')
[ -n "$job_id" ] && armari job wait --id "$job_id"
```

## 終了コード

| コード | 意味 | 主な原因 |
|---|---|---|
| `0` | 成功（非致命的な警告を含む） | 正常終了。`doctor` に警告があっても `0` を返す |
| `1` | 内部エラーまたは想定外エラー | I/O 障害、`healthcheck` 異常終了 |
| `2` | 引数エラーまたは非対応操作 | 不正フラグ、JSON 構文エラー、必須引数不足 |
| `3` | 権限・ポリシー拒否 | プライバシーゲートによる遮断、スコープ不足、書き込みポリシー無効 |
| `4` | 見つからない | 指定の論文・フォルダ・引用キー・ジョブ・`config.toml` が存在しない |
| `5` | 競合またはリビジョン不一致 | 楽観ロック競合、重複登録、曖昧な指定、カーソル期限切れ |
| `6` | 一時的に利用不可 | デーモン混雑、実行ワーカー不在、上流レート制限、タイムアウト |
| `7` | バックグラウンドジョブ失敗 | `armari job wait`（または `--wait`）が `failed` / `canceled` で終了 |
| `130` | 中断 | `SIGINT` を受信 |

## シェル補完

お使いのシェル向けの補完スクリプトを生成できます。

```sh
# Zsh
armari completion zsh > "${fpath[1]}/_armari"

# Bash
armari completion bash > ~/.local/share/bash-completion/completions/armari

# Fish
armari completion fish > ~/.config/fish/completions/armari.fish
```

## ヘルスチェックと定期バックアップ

夜間バッチなどで環境状態を確認し、整合性の取れたバックアップを取得します。

```sh
armari doctor --json
armari backup /var/backups/armari-$(date +%F)
```

`armari backup` は常駐デーモン経由でロックを取得し、`armari.db`・管理 PDF・派生ファイルを存在しない新しい出力先ディレクトリへ一貫コピーします。`--include-linked` を付けると外部リンクファイルも複製されます。

## 関連ページ

- [CLI リファレンス](../reference/cli.md): コマンド体系とグローバルフラグ一覧。
- [ヘッドレスサーバー](server.md): systemd や Docker で `armari serve` を常時稼働させる方法。
- [ストレージとシークレット](../configure/storage-and-secrets.md): `--data`、`--library-dir`、シークレットストアの設定。
