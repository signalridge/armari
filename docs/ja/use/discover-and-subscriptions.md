# オンライン探索と購読

複数の学術データベースを横断検索し、検索クエリや RSS/Atom フィードを購読として保存して新着論文を選別できます。

## オンライン探索（`discover`）

サイドバーの **オンライン探索**（または `armari discover search`）から、最大 10 個の外部データソースを並列検索して重複を統合し、ローカルライブラリへの登録済み有無を即座に確認できます。

| ソース ID | 提供元 | 既定の有効状態 | 補足 |
|---|---|---|---|
| `arxiv` | arXiv Atom API | 有効 | プレプリントとオープンアクセス PDF |
| `openalex` | OpenAlex `/works` | 有効 | 任意で `openalex_api_key` を利用可能 |
| `crossref` | Crossref `/works` | 有効 | 任意で `crossref_mailto`（polite pool）を指定可能 |
| `openreview` | OpenReview API v2 | 有効 | 国際会議の投稿論文と PDF |
| `semanticscholar` | Semantic Scholar Graph API | キー設定時のみ | `semanticscholar_api_key` 設定で自動有効化 |
| `europepmc` | Europe PMC | 無効 | 生物医学・生命科学分野 |
| `pubmed` | NCBI PubMed E-utilities | 無効 | 任意で `pubmed_api_key`（3 req/s 制限） |
| `dblp` | DBLP 文献検索 | 無効 | 上流のボット対策チャレンジにより既定無効 |
| `lacuna` | Lacuna Research（リモート MCP） | 無効 | 読み取り専用 MCP ツール `search_lacuna` |
| `alphaxiv` | alphaXiv（リモート MCP） | 無効 | 個人 alphaXiv アカウント（OAuth または `alphaxiv_api_key`）が必須 |

UI 上では応答があったソースから順に結果がストリーミング表示され、**停止** を押すと未完了のリクエストをキャンセルできます。結果は DOI・arXiv ID・正規化タイトルと年で重複排除され、ライブラリ内の重複候補も表示されます。

```sh
armari discover search --keywords "speculative decoding" --year-from 2023 --sources arxiv,openalex
```

### オンライン探索に必要なプライバシー設定

- `offline` および `no_upstream` モードではすべての探索リクエストがブロックされます。
- `identifiers_only` では純粋な DOI または arXiv ID による検索（`privacy.scrape_identifier`）のみ許可され、キーワード・タイトル・著者検索は無効です。
- `identifiers_and_title` でキーワード・著者・年検索が可能になります。外部ソースの各ホストにはライブラリごとの送信許可（`purpose = "discover"`）も必要です。

### alphaXiv の接続手順

`alphaxiv` を検索するには、**オンライン探索** 画面からブラウザ OAuth ログインまたは API キー設定でアカウントを接続するか、次の CLI を実行します。

```sh
armari discover-auth begin --source alphaxiv
armari discover-auth wait --flow-id <flow-id>
```

alphaXiv は検索のたびに自身のアカウントのアシスタント枠を消費するため、自動実行される購読機能では選択できません。

## 購読と新着フィードの選別

**オンライン探索 > 購読として保存** をクリックするか、任意の RSS 2.0 / Atom 1.0 フィード URL（arXiv カテゴリ別フィードなど）を購読登録できます。

```sh
armari subscription create --kind rss --name "cs.CL" --feed-url "https://rss.arxiv.org/rss/cs.CL" --interval-minutes 1440
armari subscription create --kind query --name "KV cache" --query "kv cache" --sources arxiv,openalex
```

- RSS フィードは条件付き HTTP GET（`ETag` および `Last-Modified`）を使用し、`purpose = "feed"` のホスト承認が必要です。
- 取得した新着項目はいったん受信トレイ（`armari feed list`）に入り、メインのライブラリを汚さずに確認して **ライブラリに追加**（`armari feed add --entry-id <entry-id>`）で取り込めます。
- 項目は 2 秒間開いていると既読になります。未読のみを表示していても、読んでいる項目は一覧に残ります。
- バックグラウンドスケジューラは `interval_minutes`（既定 `1440` 分＝1 日 1 回）ごとに取得を実行し、エラー時は `last_attempted_at` を記録してバックオフ再試行します。
