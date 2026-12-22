# クイックスタート

PDF の取り込みからハイブリッド検索、PDF リーダーでの注釈作成、整形済み引用のコピーまでを一通り試します。

## 1. 初回セットアップを終える

macOS または Windows で `armari` を起動し、初期設定ウィザードを進めます。

1. **オフライン**（外部通信ゼロ）または **識別子のみ**（DOI・arXiv ID による書誌補完のみ許可）を選びます。後から **設定 > ネットワークとプライバシー** で変更できます。
2. 添付ファイルフォルダは既定の `~/armari` をそのまま使います（同期競合を避けるため、iCloud Drive や OneDrive の配下には置かないでください）。
3. **ライブラリを作成** をクリックします。

Linux や CLI のみで利用する場合は、先に既定ライブラリを初期化して環境を確認します。

```sh
armari library init
armari doctor
```

## 2. 最初の PDF を取り込む

PDF ファイルを armari ウィンドウへドラッグ＆ドロップするか、`Cmd+O`（Windows では `Ctrl+O`）を押してファイルを選択します。

CLI から取り込む場合:

```sh
armari import file --path /path/to/paper.pdf
```

armari は PDF を管理フォルダ（`~/armari/papers/<shard>/<paper_id>/`）へコピーし、SHA-256 ダイジェストを検証したうえで、テキストと目次構造を SQLite（`paper_docs`、FTS5 全文検索インデックス）へ登録し、内蔵 `fast` モデルで論文単位のベクトルを計算します。

<img src="../../assets/screenshots/library-dark.png#gh-dark-mode-only" alt="armari ライブラリ画面">
<img src="../../assets/screenshots/library-light.png#gh-light-mode-only" alt="armari ライブラリ画面">

通信モードが `identifiers_only` または `identifiers_and_title` の場合は、PDF 内の DOI や arXiv ID も検出してタイトル・著者・掲載誌・出版年を自動補完します。Quick Paste（`Cmd+Shift+P` / `Ctrl+Shift+P`）や CLI から識別子を指定して取り込むこともできます。

```sh
armari import identifier --identifier 2401.12345
```

## 3. ライブラリを検索する

検索バーにキーワードを入力するか、`Cmd+K`（`Ctrl+K`）を押します。検索結果はキーワード、全文一致、および（有効な場合）セマンティック一致で論文単位に順位付けされ、各論文の一致セクション抜粋とページ番号が表示されます。コマンドパレットでは **Matched Passages** の下に一覧されます。

全文キーワードと構造化フィルタを組み合わせて絞り込めます。

```text
tag:ml year:>=2023 attention
```

CLI での検索例:

```sh
armari paper search --query "attention mechanism" --filter "year:>=2022"
armari paper search --query "kv cache quantization" --mode forest
```

`offline` モードでも、モデルファイルが配置されていれば FTS5 キーワード索引と静的 `fast` 埋め込みモデル（`minishlab/potion-multilingual-128M`）がすべてローカルで動作するため、外部 API を呼ばずにハイブリッド検索を実行できます。

## 4. 閲覧と注釈

論文を選択して `Enter` を押すか詳細ペインの **読む** をクリックすると、内蔵 PDF リーダーが開きます。

- 本文テキストを選択してハイライトや下線を引き、色とコメントを付けます。
- 領域選択ツールで図表や数式をドラッグし、画像注釈として切り抜きます。
- 隣の **ノート** パネルを開いて論文に紐づく Markdown ノートを記入します（入力停止後に自動保存されます）。

<img src="../../assets/screenshots/reader-dark.png#gh-dark-mode-only" alt="armari PDF リーダー">
<img src="../../assets/screenshots/reader-light.png#gh-light-mode-only" alt="armari PDF リーダー">

CLI から指定した PDF 添付ファイルの注釈を Markdown として書き出す場合:

```sh
armari annotation export --attachment-id <attachment-id>
```

## 5. 引用を書き出す

どこからでも `Cmd+Shift+P`（`Ctrl+Shift+P`）で **Quick Paste** フローティングウィンドウを呼び出せます。論文を検索し、キー操作でコピーします。

- `Enter`: 引用キー（例: `smith2024attention`）をコピー
- `Cmd+Enter`（`Ctrl+Enter`）: BibTeX エントリーをコピー
- `Shift+Enter`: 現在のスタイルで整形した参考文献テキストをコピー

CLI では内蔵 CSL 1.0.2 スタイル（`apa`、`gb-t-7714-2015`、`ieee`、`chicago-author-date`）での整形や BibTeX / BibLaTeX / RIS / CSL-JSON 書き出しを実行できます。

```sh
armari citation format --all --style ieee
armari citation export --all --format bibtex > refs.bib
```

## 次のステップ

- [ライブラリと取り込み](../use/library.md): フォルダ、タグ、スマートフィルタ、Zotero 7 移行の手順。
- [検索](../use/search.md): 検索クエリ構文とクロスエンコーダ再ランキングの設定。
- [MCP 連携](../integrate/mcp.md): Claude Code、OpenAI Codex、Cursor からライブラリを参照する。
