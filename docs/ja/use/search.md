# 検索

タイトル、著者、抄録、ノート、注釈、PDF 全文を対象に、キーワード検索・ローカルセマンティック検索・ハイブリッド検索を実行できます。

<img src="../../assets/screenshots/search-dark.png#gh-dark-mode-only" alt="armari の検索結果">
<img src="../../assets/screenshots/search-light.png#gh-light-mode-only" alt="armari の検索結果">

## 検索順位の仕組み

検索結果は常に論文単位で順位付けされ、最も一致度の高いセクション・ノート・注釈の抜粋とページ位置情報（Locator）が返されます。デスクトップ版の `Cmd+K`（`Ctrl+K`）パレットでは、これらの抜粋が **Matched Passages** の下に一覧表示されます。

1. **ステージ 1（L1 広域リコール・各レーン上位 200 件）**: `meta`（タイトル・著者・抄録・掲載誌・タグ・ノート・注釈を対象とする `paper_fts`）、`body-AND` / `body-NEAR`（`paper_body_fts`）、および任意で `vec`（`paper_embeddings` の論文単位ベクトル）の 4 レーンを並列実行します。
2. **ステージ 2（L2 論文内 BM25 ＋ 重み付き RRF）**: 候補論文の本文ブロックを BM25 で採点し、重み付き Reciprocal Rank Fusion（`meta` `1.0`、`body` `0.5`、`vec` `0.7`、`L2` `1.0`）で統合します。

`--mode forest` を指定すると、一致する見出しノードのサブフォレスト（最大 30 ノード＋祖先見出し）を論文ごとにまとめて返します。また `outline`、`get-content`、`grep`、`render` で論文内部をピンポイントで読み進められます。

```sh
armari paper search --query "retrieval augmented generation" --limit 20
armari paper search --query "kv cache eviction" --mode forest
armari paper outline --id <paper-id>
armari paper get-content --id <paper-id> --node s0001
armari paper grep --ids <paper-id> --pattern "kv cache"
armari paper render --id <paper-id> --page 3 --out p3.png
```

## 検索クエリ構文

検索ボックス、スマートフィルタ、CLI の `--filter` / `--query` は共通のクエリパーサーを使います。演算子の優先順位は 括弧 `(...)` ＞ 前置除外 `-` ＞ 大文字 `OR` ＞ 空白区切りの暗黙 `AND` です。

| フィールド | 例 | 指定できる値と演算子 |
|---|---|---|
| `tag` | `tag:ml`、`-tag:survey` | タグ名 |
| `year` | `year:2024`、`year:>=2022` | `=`、`>`、`>=`、`<`、`<=` |
| `added` | `added:7d`、`added:2026-12`、`added:>=2026-01-01` | 年・月・日（`=`、`>`、`>=`、`<`、`<=` 対応）、または現在までの期間（`7d`、`2w`、`3m`、`1y`、演算子なし） |
| `title` | `title:attention` | タイトルの部分一致 |
| `author` | `author:vaswani`、`author:"Y. Bengio"` | 著者名の部分一致 |
| `venue` | `venue:neurips` | 掲載誌・会議名または略称 |
| `key` | `key:vaswani2017attention` | 引用キーの完全一致（大文字小文字を区別せず、`@` は省略可） |
| `rating` | `rating:>=4` | `0`〜`5`（`=`, `>`, `>=`, `<`, `<=`） |
| `is` | `is:unread`、`is:private`、`is:retracted` | `unread`、`reading`、`read`、`flagged`、`private`、`draft`、`needs_review`、`ok`、`retracted`、`concern`、`unfiled`（どのフォルダにも属さない） |
| `has` | `has:pdf`、`has:note`、`has:doi` | `pdf`、`attachment`、`note`、`notes`、`abstract`、`doi`、`arxiv`、`annotation`、`tag` |
| `type` | `type:conference` | `article`、`conference`、`preprint`、`book`、`chapter`、`thesis`、`report`、`other` |
| `collection` | `collection:reading-list` | フォルダ名または ID |
| `origin` | `origin:mcp` | 取り込み元プレフィックス |
| `sha256` | `sha256:a1b2c3d4` | 添付ファイル SHA-256 先頭 8〜64 文字 |

括弧・除外・フレーズ検索を組み合わせた例:

```text
(tag:nlp OR tag:llm) year:>=2023 "speculative decoding" -survey
```

どの条件も先頭に `-` を付けると否定になります。`-added:7d` は 1 週間より前に追加した論文、`-has:tag` はタグのない論文を探します。

`tag:ml OR attention` のように、同じ `OR` 式の中にメタデータフィルタ条件と全文検索語を混在させることはできません（構文エラーになります）。フィルタ条件は `OR` グループの外側の暗黙 `AND` に置いてください。

## いずれかの語に一致と CJK トークナイズ

- **いずれかの語に一致**: 複数語のクエリは既定で `AND` 検索です。先頭ページが 0 件で `OR` 検索なら結果が出る場合は、画面上に **いずれかの語に一致** オプションが表示されます（CLI では `--match-any`）。
- **CJK トークナイズ**: タイトル、ノート、注釈、本文テキスト中の日本語・中国語・韓国語に対して SQLite FTS5 が 1 文字（ユニグラム）および 2 文字（バイグラム）索引を作成します。さらに内蔵のバイリンガル専門用語表により、一般的な技術用語の日英・中英クエリ拡張も行われます。

## 内蔵埋め込みモデルと再ランキング

ハイブリッド検索は、字句レーン（`paper_fts` と `paper_body_fts`、各上位 200 件）、論文レベルの int8 埋め込みベクトル（`paper_embeddings`、上位 200 件）、および論文内 BM25 を重み付き RRF で統合します。既定設定（`services.embedding.provider = "builtin"`、`profile = "fast"`、`minishlab/potion-multilingual-128M` 256 次元）では、索引作成もクエリ埋め込みもすべてローカルプロセス内で完結します。

<img src="../../assets/diagrams/hybrid-search-dark.svg#gh-dark-mode-only" alt="armari 論文レベル ハイブリッド検索パイプライン：L1 メタデータ・本文・論文ベクトルと L2 論文内 BM25 を重み付き RRF で融合し、任意リランクを経て論文または forest 出力を返す流れ">
<img src="../../assets/diagrams/hybrid-search-light.svg#gh-light-mode-only" alt="armari 論文レベル ハイブリッド検索パイプライン：L1 メタデータ・本文・論文ベクトルと L2 論文内 BM25 を重み付き RRF で融合し、任意リランクを経て論文または forest 出力を返す流れ">

モデル未取得や別モデルへのバックグラウンド再インデックス中などでベクトル検索を使えない場合は、警告バナー（`semanticUnavailable` または `indexBuilding`）を出してキーワード検索のみで結果を返します。

特定のライブラリでセマンティック索引を無効化し、`semanticUnavailable` 警告を止めるには次を実行します。

```sh
armari library-setting set --key indexing.semantic_enabled --value false
```

上位候補の精度をさらに高めたい場合は、RRF 上位候補（既定 10 件、最大 30 件）に対してクロスエンコーダ再ランキングを有効にできます。内蔵の `BAAI/bge-reranker-base` または外部リランカー（`cohere`、`jina`、`voyage`、`siliconflow`、`rerank-compatible`）を利用でき、プライベート論文を含む候補は外部リランカーへ送信されません。

## オフライン再インデックス

大規模なライブラリやアップグレード後に高速でインデックスを再構築するには、デーモンを停止して並列オフライン再構築を実行します。

```sh
armari daemon stop
armari index rebuild --offline --workers 4
```

追加オプションとして `--drop-derived`、`--retry-failed`、`--exclude-venue`、`--semantic=false` を指定できます。

## 関連論文の検索

論文単位の単一ベクトル（タイトル、抄録、最上位見出しから生成）とローカル引用関係をもとに、ライブラリ内の類似論文を探します。

```sh
armari paper related --paper '{"citationKey":"vaswani2017attention"}' --limit 10
```
