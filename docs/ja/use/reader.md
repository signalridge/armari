# PDF リーダーと注釈

ストリーミング読み込み、システム CJK フォールバックフォント、テキストおよび領域選択の注釈、Markdown ノートを備えた内蔵 PDF リーダーの使い方です。

<img src="../../assets/screenshots/reader-dark.png#gh-dark-mode-only" alt="armari PDF リーダー">
<img src="../../assets/screenshots/reader-light.png#gh-light-mode-only" alt="armari PDF リーダー">

## 内蔵リーダーの仕組み

PDF リーダーは WebAssembly にコンパイルした PDFium を専用の Web Worker（`@embedpdf/pdfium`）内で動かしています。

- **Range ストリーミング読み込み**: 256 KiB の HTTP `Range` リクエスト単位で段階的に読み込み、Worker 内の 4 MiB LRU キャッシュで保持します（破損した相互参照表を含む PDF のみ開いている間だけファイル全体を読み込みます）。タブを閉じると Worker とメモリが即座に解放されます。
- **システム CJK フォールバックフォント**: `shiftjis`、`gb2312`、`big5`、`hangeul` などの非埋め込み CJK フォントを使った PDF を開くと、OS のフォントディレクトリを走査してローカルの `armari-font://` または `/api/v1/fonts/*` から代替フォントを供給します。システムに必要なフォントがない場合は警告バナーで文字セット名を表示します。
- **用紙表示モード**: ダークテーマ使用時は、ツールバーのボタンで白地と目に優しいダーク用紙表示を切り替えられます。最後の読書位置と用紙設定は添付ファイルごとにローカル保存されます。

## 注釈の作成と管理

ツールバーからツールを選ぶか、本文テキストを直接ドラッグして注釈を追加します。

- **ハイライト・下線・コメント**: テキスト選択やピン配置で注釈を作成し、セマンティックカラーとコメントを設定できます。注釈は即座に SQLite へ保存され、引用箇所とコメントも論文に紐づけて索引登録されるため、検索時に一致する注釈がスニペットとして表示されます。
- **領域選択（`image`）**: ページ上の図表や数式をドラッグで囲むと、切り抜き PNG プレビュー付きの画像注釈として保存されます。サイドバーでのプレビュー表示、コピー、ダウンロード、Markdown 書き出しへの埋め込みが可能です。
- **サイドバータブ**: サムネイル、目次アウトライン、色や種類で絞り込める注釈一覧を切り替えられます。
- **出典付きコピー**: テキストを選択した後、または注釈の画面から、引用文を引用キーとページ番号付きでコピーできます（例: `“…” [@smith2024attention, p. 5]`）。Quick Paste を LaTeX 形式にしている場合は `\cite[p.~5]{…}` になります。

## リンクと移動

PDF 内のリンクはクリックできます。文献・図表・節へのリンクは対象の位置に移動し、`Cmd+[`（`Alt+Left`）で戻り、`Cmd+]`（`Alt+Right`）で進みます。ツールバーの矢印も使えます。Web リンクはアドレスを表示し、確認してからブラウザで開きます。

## 標準 PDF 注釈のインポート・エクスポート

外部 PDF ビューアとの間で標準 PDF `/Annot` オブジェクト（`/Highlight`、`/Underline`、`/Squiggly`、`/Text`、`/FreeText`、`/Square`）をやり取りできます。

```sh
armari annotation import-pdf --attachment-id <id>
armari annotation export-pdf --attachment-id <id> --dest-path /path/to/annotated.pdf
```

`annotation export-pdf` は常に新しい PDF ファイルとして出力し、ライブラリ内の管理ファイル自体を上書きすることはありません。ヘッドレス Web UI からは `/api/v1/attachments/{id}/annotated-pdf` で注釈付きコピーをダウンロードできます。

## 注釈の Markdown 書き出し

指定した添付ファイルの全注釈を Markdown 形式で書き出せます（領域選択画像の埋め込みにも対応）。

```sh
armari annotation export --attachment-id <id>
```

出力書式はテンプレート機能（`armari annotation-template get` / `set`）で調整できます。

## ノートエディタ

リーダー横の **ノート** パネルで論文に紐づく Markdown ノートを編集できます。入力停止後 220 ms で自動保存され、万が一保存に失敗してもエラーバナーを出したまま編集中の下書きをローカルに保持します。既存の Markdown 添付ファイルをノートに変換したい場合は `armari note from-attachment` を実行してください。

CLI や MCP 経由でノートを追加・更新した場合も、開いているリーダーウィンドウへ即座に反映されます。
