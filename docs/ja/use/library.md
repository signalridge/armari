# ライブラリと取り込み

PDF、学術識別子、書誌ファイル、Zotero 7 ライブラリを取り込み、フォルダ、タグ、スマートフィルタ、複数ライブラリで整理します。

<img src="../../assets/screenshots/library-dark.png#gh-dark-mode-only" alt="armari ライブラリ画面">
<img src="../../assets/screenshots/library-light.png#gh-light-mode-only" alt="armari ライブラリ画面">

## 論文の取り込み

### PDF ファイルとフォルダ

PDF ファイルまたはフォルダをメインウィンドウにドラッグ＆ドロップするか、`Cmd+O`（`Ctrl+O`）でファイル、`Cmd+Shift+O`（`Ctrl+Shift+O`）でフォルダを選択します。armari は拡張子だけでなく `%PDF-` マジックヘッダーを検査し、SHA-256 ダイジェストで重複を取り除いたうえで、バックグラウンドのローカルテキスト解析を開始します。

既定の管理モード（`managed`）では、PDF をファイル名テンプレート（既定 `{author}{year}-{title}`）に従って `<libraryDir>/papers/<shard>/<paper_id>/` にコピーします。リンクモード（`linked`）ではファイルをコピーせず元のパスへの参照のみ保持します。

CLI での例:

```sh
armari import file --path /path/to/paper.pdf
armari import file --path /path/to/folder --link-mode linked --tags ml,2025
```

`managed` モードで取り込み、DB コミットと再読み取り SHA-256 検証が完了した後に元ファイルを削除したい場合は、`--move-source` を付けます。

### DOI・arXiv ID・PMID・書誌ファイル

`Cmd+I`（`Ctrl+I`）で取り込みダイアログを開き、DOI、arXiv ID、PMID、URL を 1 行に 1 件ずつ、または BibTeX、RIS、EndNote、CSL-JSON の文字列を貼り付けます。**Quick Paste**（`Cmd+Shift+P`）に貼り付けた DOI や arXiv ID も、そこから取り込めます。

```sh
armari import identifier --identifier 10.1145/3442188.3445922
armari import identifier --identifier "PMID: 20729678"
armari import bibliography --path refs.bib --preserve-citation-keys
```

対応している書誌ファイル拡張子は `.bib`、`.bibtex`、`.ris`、`.enw`（EndNote）、`.csl.json`、`.json`、`.csl` です。

BibTeX エントリーに `file` フィールドがある場合（JabRef、Better BibTeX、Zotero、Mendeley が書き出します）、そこに書かれた PDF も添付します。相対パスは `.bib` ファイルのあるフォルダが基準です。`--link-mode linked` を付けると PDF をコピーせず元の場所のまま参照します。

### Zotero 7 からの移行

デスクトップメニューの **ファイル > Zotero から取り込む...**（または `armari import zotero`）で、Zotero 7 の `zotero.sqlite` や Zotero/Paperlib の CSV エクスポートを読み込めます。

1. まず `--dry-run` で件数・欠損ファイル・重複ポリシー（`skip` または `keep_both`）を事前確認します。
2. 返された `--plan-token` を指定して実行すると、元の `zotero.sqlite` に一切書き込むことなく、階層フォルダ、カラータグ、Markdown 変換されたメモ、Zotero 7 ネイティブ PDF 注釈を一括移行します。

```sh
armari import zotero --path ~/Zotero/zotero.sqlite --dry-run
armari import zotero --path ~/Zotero/zotero.sqlite --plan-token <token> --wait
```

## メタデータ補完とフィールドロック

通信モードが `identifiers_only` または `identifiers_and_title` のとき、取り込んだ下書きエントリーに対して外部学術 API から書誌情報が自動補完されます。ユーザーが手動編集したフィールドは `field_sources` に `"user"` として記録され、以後の自動更新で上書きされることはありません。

## 整理と重複統合

- **ステータスと読書管理**: 論文は `draft` → `needs_review`（「要確認」ビューと macOS Dock バッジに表示）→ `ok` の状態を持ちます。読書状態（`unread`、`reading`、`read`）、星評価（`0`〜`5`）、フラグも管理できます。
- **フォルダ（collections）**: 循環防止付きの階層構造で、1 本の論文を複数フォルダに所属させられます。
- **タグとスマートフィルタ**: 手動タグ（`source = 'user'`）と自動タグ（`source = 'auto'`）を区別します。検索条件をスマートフィルタとして保存でき、親子構造のスマートフィルタは祖先条件との論理積（AND）で絞り込まれます。タグ名は大文字小文字を区別せず、`ML` と `ml` は同じタグです。2 つのタグを統合するには、一方をもう一方の名前に変更します。編集ダイアログに **タグを統合** が表示され、CLI では `armari tag update --merge` を使います。
- **重複検出と統合**: 正規化 DOI、arXiv ID、または正規化タイトルと ±1 年の出版年で重複候補を検出し、`paper merge`（または統合ダイアログ）で添付 PDF・ノート・タグ・フォルダ・注釈を 1 つにまとめます。
- **ゴミ箱**: 削除した項目は既定で 30 日間ゴミ箱に保持された後、完全消去時に管理用 PDF が削除されます。

### 論文一覧のキーボードショートカット

| キー | 操作 |
|---|---|
| `J` / `K` または `Down` / `Up` | 次または前の論文 |
| `Shift+J` / `Shift+K` または `Shift+Down` / `Shift+Up` | 選択範囲を広げる |
| `Cmd+A`（`Ctrl+A`） | 読み込み済みの論文をすべて選択 |
| `Enter` | リーダーで開く |
| `F` | フラグの切り替え |
| `E` | メタデータを編集 |
| `Delete` または `Backspace` | ゴミ箱に移動 |

`F` と `Delete` は選択中のすべての論文に作用します。

## 複数ライブラリとバックアップ・復元

`armari library init -L <name>` で別ライブラリを追加し、デスクトップのステータスバーまたは CLI の `-L <name>` で切り替えられます。ライブラリの名称変更や削除はデスクトップの切り替えメニュー、または `armari library rename` / `armari library delete` で行えます（[CLI リファレンス](../reference/cli.md)を参照）。

ライブラリ全体のオンラインバックアップ（`--include-linked` を付けると外部リンクファイルも管理コピーに含めます）と復元:

```sh
armari backup /path/to/backup-dir
armari restore /path/to/backup-dir /path/to/new-data-dir
```

バックアップでは再構築可能な派生データ（解析済み本文 `paper_docs`、全文インデックス `paper_fts` / `paper_body_fts`、`paper_embeddings`、引用グラフテーブル、ジョブキュー）を除外してサイズを抑え、復元後の初回起動時に再構築フラグによって索引を自動的に作り直します。
