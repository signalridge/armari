# 引用・CSL 整形・論文カード

引用キーの自動生成、内蔵 CSL 1.0.2 スタイルによる書誌整形、フォルダ単位の `.bib` 自動同期、LLM を使った構造化論文カードの抽出を扱います。

## 引用キー（Citation keys）

ステータスが `ok` に達した論文に `citation_key` が未設定の場合、`{author}{year}{title}` テンプレートで自動的に引用キーを生成します（先頭の英語ストップワードを除外し、アクセント記号や中国語ピンインを小文字 ASCII に変換、重複時は末尾へ `a`〜`z` を付与）。一度確定したキーは後のメタデータ更新で上書きされません。明示的に作り直す場合:

```sh
armari citation regenerate --paper '{"id":"<id>"}'
```

**設定 > ストレージ**（または `armari citation-template set --template "{author}_{year}"`）からライブラリ単位でテンプレートを変更できます。区切り文字 `_`、`-`、`:` はそのまま保持されます。

## Quick Paste と書誌ファイル書き出し

任意のアプリ上で `Cmd+Shift+P`（`Ctrl+Shift+P`）を押して **Quick Paste** を開きます。

- `Enter`: 引用キー（例: `smith2024attention`）をコピー
- `Cmd+Enter`（`Ctrl+Enter`）: BibTeX エントリーをコピー
- `Shift+Enter`: 整形済みの参考文献テキストをコピー

下部の選択欄で、`Enter` でコピーする引用キーの形式を選べます。キーのみ、LaTeX の `\cite{key}`、Pandoc と Quarto の `[@key]` があります。

CLI から `bibtex`、`biblatex`、`ris`、`csl-json` 形式で書き出せます。

```sh
armari citation export --collection <id> --recursive --format bibtex > refs.bib
```

正式な `citation_key` を持たない下書き論文を書き出す際は、正式キーと衝突しない決定論的な一時キーが割り当てられます。

## CSL 1.0.2 による参考文献整形

armari はピュア Go 製の `citeproc-go` エンジンを採用し、4 つの CSL 1.0.2 スタイルと 63 の公式 CSL ロケールをバイナリに同梱しています。

| スタイル ID | 名称 |
|---|---|
| `apa` | APA 第 7 版 |
| `gb-t-7714-2015` | GB/T 7714-2015（順序番号方式） |
| `ieee` | IEEE |
| `chicago-author-date` | Chicago（著者・出版年方式） |

引用番号の並び順が重要な場合は、`--ids` で明示的な順序を指定して整形できます。

```sh
armari citation format --ids id1,id2 --style gb-t-7714-2015 --locale ja-JP --mode bibliography
```

### 独自の CSL スタイルを追加する

[Zotero スタイルリポジトリ](https://www.zotero.org/styles)などから入手した CSL 1.0.2 スタイルを追加できます。スタイルはこの端末に保存され、すべてのライブラリで使えます。デスクトップでは書き出しダイアログの **スタイルを追加…** から、CLI では次のコマンドで追加します。

```sh
armari citation-style add --path ~/Downloads/nature.csl
armari citation format --ids id1,id2 --style nature
armari citation-style remove --id nature
```

同じスタイルを再度追加すると以前のものを置き換えます。親スタイルを指すだけの従属スタイル（dependent style）は追加できないため、親スタイルを追加してください。データセットとソフトウェアはそれぞれの CSL タイプで整形されます。

## フォルダ `.bib` 自動同期と原稿チェック

コレクションをローカルの `.bib` ファイルへ紐付けると、フォルダ内の論文が変わるたびに `.bib` をアトミックに再生成します。

```sh
armari collection-bib set --collection-id <id> --target-path /path/to/paper/refs.bib
```

armari は書き出したファイルのハッシュを記憶しており、ユーザーが外部から `.bib` を手動編集した場合は上書きを防いで同期を一時停止します。プライベート論文は `--include-private` を指定しない限り含まれません。

また、LaTeX（`\cite{key}`、`\cite[p. 42]{key}`）や Pandoc Markdown（`[@key]`）の原稿を照合し、存在しない引用キーや書誌情報の不足を検出できます。

```sh
armari citation check --text "$(cat draft.tex)"
```

## 構造化論文カード（`extraction`）

**設定 > パーサーとモデル**（[AI・解析サービス](../configure/services.md)参照）で LLM を設定すると、解析済み本文テキストから構造化された `paper_card`（`tldr`、`paperType`、`method`、`results`、`code_url` など）を抽出できます。

抽出された各項目は解析済み本文テキストと照合され、根拠レベルが付与されます。

- `no_quote`: 本文テキスト内に該当する引用箇所が見つからない
- `quote_found`: 本文テキスト内に引用文が一致した
- `value_in_quote`: `results` の数値・指標・データセット名が引用文内に含まれている
- `confirmed`: ユーザーが手動で確認済み

手動修正（`extraction-edit set|add|remove`）はモデル抽出結果とは別テーブルで管理されるため、再抽出や派生データの再構築を行っても消えません。フォルダ横断の比較表や引き継ぎパック（Markdown + BibTeX、プライベート論文除外）も出力できます。

```sh
armari extraction run --paper '{"citationKey":"smith2024attention"}' --wait
armari comparison get --collection <id>
```
