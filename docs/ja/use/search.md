# 検索

タイトル、著者、抄録、ノート、注釈、PDF 全文を対象に、キーワード検索・ローカルセマンティック検索・ハイブリッド検索を実行できます。

<img src="../../assets/screenshots/search-dark.png#gh-dark-mode-only" alt="armari の検索結果">
<img src="../../assets/screenshots/search-light.png#gh-light-mode-only" alt="armari の検索結果">

## 論文単位とパッセージ単位の切り替え

ツールバーのトグル（または CLI の `paper search` と `passage search`）で結果のまとまり方を切り替えられます。

- **論文単位（`paper search`）**: メタデータの FTS5（`paper_fts`）と本文パッセージ上位スコアを Reciprocal Rank Fusion（RRF）で統合し、論文ごとに最大 3 件のハイライト抜粋を付けて返します。
- **パッセージ単位（`passage search`）**: 分割した PDF 本文・抄録・ノート・注釈引用およびコメント（`chunk_fts` + `embeddings` の RRF）を直接検索します。各ヒットには添付ファイル SHA-256、ページ番号、PDF 矩形座標を含む `Locator` が付くため、クリックして該当箇所をリーダーで開けます。

```sh
armari paper search --query "retrieval augmented generation" --limit 20
armari passage search --query "kv cache eviction" --max-tokens 2000
```

## 検索クエリ構文

検索ボックス、スマートフィルタ、CLI の `--filter` / `--query` は共通のクエリパーサーを使います。演算子の優先順位は 括弧 `(...)` ＞ 前置除外 `-` ＞ 大文字 `OR` ＞ 空白区切りの暗黙 `AND` です。

| フィールド | 例 | 指定できる値と演算子 |
|---|---|---|
| `tag` | `tag:ml`、`-tag:survey` | タグ名 |
| `year` | `year:2024`、`year:>=2022` | `=`、`>`、`>=`、`<`、`<=` |
| `author` | `author:vaswani`、`author:"Y. Bengio"` | 著者名の部分一致 |
| `venue` | `venue:neurips` | 掲載誌・会議名または略称 |
| `rating` | `rating:>=4` | `0`〜`5`（`=`, `>`, `>=`, `<`, `<=`） |
| `is` | `is:unread`、`is:private`、`is:retracted` | `unread`、`reading`、`read`、`flagged`、`private`、`draft`、`needs_review`、`ok`、`retracted`、`concern` |
| `has` | `has:pdf`、`has:note`、`has:doi` | `pdf`、`attachment`、`note`、`notes`、`abstract`、`doi`、`arxiv` |
| `type` | `type:conference` | `article`、`conference`、`preprint`、`book`、`chapter`、`thesis`、`report`、`other` |
| `collection` | `collection:reading-list` | フォルダ名または ID |
| `origin` | `origin:mcp` | 取り込み元プレフィックス |
| `sha256` | `sha256:a1b2c3d4` | 添付ファイル SHA-256 先頭 8〜64 文字 |

括弧・除外・フレーズ検索を組み合わせた例:

```text
(tag:nlp OR tag:llm) year:>=2023 "speculative decoding" -survey
```

`tag:ml OR attention` のように、同じ `OR` 式の中にメタデータフィルタ条件と全文検索語を混在させることはできません（構文エラーになります）。フィルタ条件は `OR` グループの外側の暗黙 `AND` に置いてください。

## いずれかの語に一致と CJK トークナイズ

- **いずれかの語に一致**: 複数語のクエリは既定で `AND` 検索です。先頭ページが 0 件で `OR` 検索なら結果が出る場合は、画面上に **いずれかの語に一致** オプションが表示されます（CLI では `--match-any`）。
- **CJK トークナイズ**: タイトル、ノート、注釈、本文中の日本語・中国語・韓国語テキストに対して SQLite FTS5 が 1 文字（ユニグラム）および 2 文字（バイグラム）索引を作成します。さらに内蔵のバイリンガル専門用語表により、一般的な技術用語の日英・中英クエリ拡張も行われます。

## 内蔵埋め込みモデルと再ランキング

ハイブリッド検索はキーワード候補上位 200 件と int8 ベクトル候補上位 200 件を RRF で融合します。既定設定（`services.embedding.provider = "builtin"`、`profile = "fast"`、`minishlab/potion-multilingual-128M` 256 次元）では、索引作成もクエリ埋め込みもすべてローカルプロセス内で完結します。

<img src="../../assets/diagrams/hybrid-search-dark.svg#gh-dark-mode-only" alt="armari ハイブリッド検索パイプライン：クエリ解析から FTS5・int8 ベクトル検索、RRF 融合、任意リランク、パッセージ位置特定までの流れ">
<img src="../../assets/diagrams/hybrid-search-light.svg#gh-light-mode-only" alt="armari ハイブリッド検索パイプライン：クエリ解析から FTS5・int8 ベクトル検索、RRF 融合、任意リランク、パッセージ位置特定までの流れ">

モデル未取得や別モデルへのバックグラウンド再インデックス中などでベクトル検索を使えない場合は、警告バナー（`semanticUnavailable` または `indexBuilding`）を出してキーワード検索のみで結果を返します。

上位候補の精度をさらに高めたい場合は、RRF 上位候補（既定 10 件、最大 30 件）に対してクロスエンコーダ再ランキングを有効にできます。内蔵の `BAAI/bge-reranker-base` または外部リランカー（`cohere`、`jina`、`voyage`、`siliconflow`、`rerank-compatible`）を利用でき、プライベート論文を含む候補は外部リランカーへ送信されません。

## 関連論文の検索

論文本文の正規化平均ベクトルとローカル引用関係をもとに、ライブラリ内の類似論文を探します。

```sh
armari paper related --paper '{"citationKey":"vaswani2017attention"}' --limit 10
```
