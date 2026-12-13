# 引用グラフ

解析した参考文献からローカルの引用ネットワークを探索し、承認された条件下で OpenAlex や Semantic Scholar を通じて予算制御付きの 1 ホップオンライン拡張を行います。

<img src="../../assets/screenshots/graph-dark.png#gh-dark-mode-only" alt="armari の引用グラフ">
<img src="../../assets/screenshots/graph-light.png#gh-light-mode-only" alt="armari の引用グラフ">

## ローカルグラフとオンライン拡張

- **ローカル読み取り操作（`graph get`、`graph neighbors`、`graph paths`、`graph context`）**: 完全にオフラインで動作します。解析済み参考文献（`refs`）、ライブラリ内の一致リンク（`refs.matched_paper_id`）、キャッシュ済みの外部ノード（`graph_nodes`、`graph_edges`）のみを参照します。
- **1 ホップオンライン拡張（`graph expand`）**: 1 回あたり最大 20 本の非プライベート論文をシードとして、OpenAlex または Semantic Scholar へリクエスト数・ノード数・エッジ数の厳格な上限付きで問い合わせを行い、結果を 7 日間ローカルにキャッシュします。

多ホップ探索（`graph get` の `depth` 1〜3、`graph paths` の `max-hops` 1〜6）は、常にローカルの SQLite テーブルとキャッシュ済み拡張エッジ上だけで計算されます。

## 画面操作とキーボードショートカット

デスクトップまたは Web UI で **引用グラフ** ビューを開き、シード論文またはフォルダを選ぶと、**マップ**（決定論的な力学モデルレイアウト）と **ノード一覧** を切り替えられます。

マップキャンバス内のショートカットキー:

| キー | 動作 |
|---|---|
| 矢印キー | 接続された論文間を移動 |
| `PageUp` / `PageDown` | 表示中の全論文を順に巡回（孤立ノードを含む） |
| `Enter` / `Space` | フォーカス中の論文を選択 |
| `o` | リーダーまたはライブラリ詳細ペインで開く |
| `e` | フォーカス中の論文から 1 ホップのオンライン拡張を実行 |
| `+` / `-` / `0` | 拡大・縮小・画面フィット |
| `Esc` | 選択を解除 |

CLI での同等コマンド:

```sh
armari graph get --seeds '[{"id":"<paper-id>"}]' --depth 2 --direction both
armari graph paths --from '{"id":"<id1>"}' --to '{"id":"<id2>"}' --max-hops 4
armari graph context --id <id1> --peer '{"id":"<id2>"}' --direction outgoing
```

## 1 ホップのオンライン拡張

オンライン拡張を実行するには次の 3 つの条件が必要です。

1. ライブラリの通信モードが `identifiers_only` または `identifiers_and_title` であること。
2. `https://api.openalex.org` および・または `https://api.semanticscholar.org` に対する `purpose = "graph"` の送信承認が付与されていること（拡張ダイアログで **承認** をクリックするか `armari approval grant --purpose graph --target-url https://api.openalex.org` を実行）。
3. 選択したシード論文がプライベートではなく、DOI、arXiv ID、OpenAlex ID、または Semantic Scholar ID を持っていること。

```sh
armari graph expand \
  --seeds '[{"doi":"10.1145/3442188.3445922"}]' \
  --direction both \
  --max-requests 4 --max-nodes 100 --max-edges 200 \
  --wait
```

1 回の拡張ジョブあたりの既定予算と最大上限:

- `--max-requests`: 既定 `4`、上限 `50`
- `--max-nodes`: 既定 `100`、上限 `500`
- `--max-edges`: 既定 `200`、上限 `1000`

処理中に `--max-nodes` または `--max-edges` の上限に達した場合でも、取得できたノードとエッジは保存されますが、7 日間の完了マーカーは書き込まれないため、後から予算を増やして再実行できます。

## プライバシー保護とレート制限対策

- 外部へ送信されるのは正規化済みの識別子（DOI、arXiv ID、OpenAlex ID、S2 ID）のみです。タイトル、ノート、本文は送信されません。
- プライベート論文はキュー登録時と各 HTTP リクエスト直前の両方で拒否されます。プライベート論文の識別子に一致するキャッシュ済み外部ノードも、リモートおよび MCP 応答から自動的に除外されます。
- **設定 > シークレット**（または `armari secret set`）で任意の `openalex_api_key` や `semanticscholar_api_key` を設定すると、API のレート上限を引き上げられます。OpenAlex から `daily_budget` 429 応答を受けた場合は、リセット時刻以降に自動再試行されるようジョブを延期します。
