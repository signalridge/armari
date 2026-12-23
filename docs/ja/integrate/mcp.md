# MCP 連携

AI コーディングアシスタントやデスクトップエージェントを、`stdio` または Streamable HTTP 経由で armari のライブラリへ接続します。

<img src="../../assets/diagrams/mcp-sequence-dark.svg#gh-dark-mode-only" alt="MCP クライアントから armari mcp（stdio）、Unix ソケット経由の常駐デーモン、op.Registry までの処理シーケンス">
<img src="../../assets/diagrams/mcp-sequence-light.svg#gh-light-mode-only" alt="MCP クライアントから armari mcp（stdio）、Unix ソケット経由の常駐デーモン、op.Registry までの処理シーケンス">

## Stdio と Streamable HTTP

- **Stdio（`armari mcp`）**: クライアントが `armari mcp` を起動し、ローカル Unix ソケット越しに常駐ホストへ接続します（未起動時はウィンドウなしデーモンを自動起動）。HTTP リスナーや Bearer トークンは不要です。標準出力は MCP プロトコル専用のため、ログを出す場合は `--log-file` を指定してください。
- **Streamable HTTP（`http://127.0.0.1:43115/mcp`）**: HTTP 経由で接続するツール向けのエンドポイントです。ループバック（`127.0.0.1` または `::1`）のみにバインドし、`mcp_http_token` スロット（または `ARMARI_SECRET_MCP_HTTP_TOKEN`）の `Authorization: Bearer` トークンを要求します。

ローカル HTTP MCP を有効化してトークンを設定する手順:

```sh
armari config set mcp.http_enabled=true
armari secret set --slot mcp_http_token --value "<your-token>"
armari daemon restart
```

クライアント側の設定 JSON に生トークンを直書きせず、環境変数 `${ARMARI_MCP_TOKEN}` 経由で参照することを推奨します。

## クライアント別設定例

### Claude Code

コマンドラインから stdio 接続を登録します。

```sh
claude mcp add --transport stdio armari -- armari mcp
```

特定の名前付きライブラリを指定する場合:

```sh
claude mcp add --transport stdio armari -- armari mcp -L my-library
```

Streamable HTTP を使う場合は、プロジェクト直下に `.mcp.json` を配置します。

```json
{
  "mcpServers": {
    "armari": {
      "type": "streamable-http",
      "url": "http://127.0.0.1:43115/mcp",
      "headers": {
        "Authorization": "Bearer ${ARMARI_MCP_TOKEN}"
      }
    }
  }
}
```

### Claude Desktop

macOS の `~/Library/Application Support/Claude/claude_desktop_config.json`（Windows は `%APPDATA%\Claude\claude_desktop_config.json`）に追記します。

```json
{
  "mcpServers": {
    "armari": {
      "command": "armari",
      "args": ["mcp"]
    }
  }
}
```

### OpenAI Codex

`~/.codex/config.toml` にいずれかの設定を追加します。

```toml
# Stdio（ローカル作業環境に推奨）
[mcp_servers.armari]
command = "armari"
args = ["mcp"]
```

```toml
# Streamable HTTP
[mcp_servers.armari]
url = "http://127.0.0.1:43115/mcp"
bearer_token_env_var = "ARMARI_MCP_TOKEN"
```

### Cursor

`~/.cursor/mcp.json`（またはリポジトリ内の `.cursor/mcp.json`）に設定します。

```json
{
  "mcpServers": {
    "armari": {
      "command": "armari",
      "args": ["mcp"]
    }
  }
}
```

Cursor で Streamable HTTP を使う場合は、`"url": "http://127.0.0.1:43115/mcp"` と `"Authorization": "Bearer ${env:ARMARI_MCP_TOKEN}"` を設定します。

## エージェントによる論文精読ループ

armari は 5 つのツールによるエージェント向け RAG ワークフローを提供し、PDF 全体をコンテキストへ読み込まずに必要なセクションとページだけを取得できるようにしています。

<img src="../../assets/diagrams/agent-read-loop-dark.svg#gh-dark-mode-only" alt="armari の 5 ツール エージェント精読ループ：search_papers、get_paper_outline、known ハッシュ重複排除付き read_paper、search_in_paper、render_paper_page">
<img src="../../assets/diagrams/agent-read-loop-light.svg#gh-light-mode-only" alt="armari の 5 ツール エージェント精読ループ：search_papers、get_paper_outline、known ハッシュ重複排除付き read_paper、search_in_paper、render_paper_page">

1. **`search_papers`**: 候補論文とハイライト抜粋（`mode: "papers"`）、または最大 30 件の一致見出しノードから成る論文横断サブフォレスト（`mode: "forest"`、`armari:content` スコープが必要）を返します。
2. **`get_paper_outline`**: 本文を展開せずに論文の階層目次、表一覧、印刷ページラベルを取得します。各ノード・表には 8 桁のコンテンツ `hash` が付きます。
3. **`read_paper`**: 目次ノード `node`、1 始まりのページ範囲 `pages`、または表 `table`（`markdown` / `csv`）を `maxTokens` 予算（既定 4000、上限 32000）内で読み取ります。既読ハッシュを `known` に渡すと重複送信を抑止（`unchanged: true`）できます。
4. **`search_in_paper`**: 1〜20 本の候補論文内で線形時間の Go RE2 正規表現または部分文字列検索を実行し、行番号と PDF 位置情報を返します。
5. **`render_paper_page`**: 図表や数式を確認するため、1 始まりの PDF ページ（または左上原点 `crop` 領域）を PNG として描画します。

また、引用キーと `armari://` リンクの付与および読み取り専用境界を強制する Claude Code 用スキル（`armari-cited-answers` と `armari-folder-review`）を同梱しています。

```sh
# ユーザーディレクトリ ~/.claude/skills へ導入（既定）
armari skill install

# または現在のプロジェクト（.claude/skills）へ導入
armari skill install --scope project --project-dir .
```

## ツールグループとアクセス制御

38 個の読み取り専用ライブラリツールは既定で有効です。検索と精読（`search_papers`、`get_paper_outline`、`read_paper`、`search_in_paper`、`render_paper_page`、`find_related`、`get_paper`、`list_papers`、`list_notes`、`list_annotations`）、引用処理（`format_citations`、`export_citations`、`check_citations`）、引用グラフ（`get_graph`、`find_graph_paths`、`list_references`）を含みます。完全な一覧は自動生成された[操作・CLI リファレンス一覧](../reference/operations.md)を参照してください。

書き込み・取り込み・外部通信系ツールは既定で無効です。ローカル MCP クライアントにライブラリへの書き込みを許可するには、2 段階の設定が必要です。

1. 対象ライブラリのローカル MCP ポリシーで書き込みと（必要に応じて）取り込み許可ディレクトリを有効にします。

```sh
armari mcp-policy get
armari mcp-policy set --write-enabled --add-import-dirs ~/Downloads/papers
```

2. `config.toml` の `[mcp.tools]` で個別のツールを有効にします。

```toml
[mcp.tools]
import_file = true
create_note = true
apply_tags = true
```

ファイルシステム操作を含むツール（`import_file`、`import_identifier`、`import_zotero`、`export_pdf_annotations`、`import_pdf_annotations`）および `add_to_collection`、`remove_from_collection`、`create_note`、`apply_tags` はローカル呼び出し専用（`localOnly`）に制限されています。ヘッドレスサーバーの `/mcp` 経由のリモートセッションからはこれらを呼び出せず、プライベート論文も参照できません。

## トラブルシューティング

- **`armari` コマンドが見つからない**: GUI アプリはシェルの `PATH` を引き継がないことがあるため、`command` にフルパス（`/opt/homebrew/bin/armari` や `~/.local/bin/armari`）を指定してください。
- **ポート `43115` へ接続できない**: `config.toml` の `mcp.http_enabled = true` を確認し、`armari daemon restart` を実行したうえで `armari daemon status --json` を確認してください。
- **書き込みツールが `policyDenied` になる**: 対象ライブラリの `armari mcp-policy set --write-enabled` と `[mcp.tools]` の個別許可の両方が有効か確認してください。

## 関連ページ

- [CLI 自動化](cli.md): 同じ操作をシェルスクリプトやパイプラインから呼び出します。
- [ヘッドレスサーバー](server.md): OAuth 2.1 や個人アクセストークンを使って `/mcp` をリモート公開します。
- [プライバシー設定](../configure/privacy.md): MCP ツールやリモートセッションから参照可能なデータ範囲を制御します。
