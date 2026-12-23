# Citations, CSL export, and paper cards

Generate citation keys, format bibliographies with built-in CSL 1.0.2 styles, keep folder `.bib` files synced, and extract structured paper cards.

## Citation keys

When a paper reaches `ok` status without a `citation_key`, armari generates one using `{author}{year}{title}` (skipping leading English stopwords, transliterating accents and Chinese pinyin to lowercase ASCII, and appending `a`..`z` on collisions). Once assigned, metadata updates do not overwrite the key unless you regenerate it:

```sh
armari citation regenerate --paper '{"id":"<id>"}'
```

Customize the default template per library under **Settings > Storage** (or `armari citation-template set --template "{author}_{year}"`). Separators `_`, `-`, and `:` are preserved in generated keys.

## Quick Paste and bibliography export

Press `Cmd+Shift+P` (`Ctrl+Shift+P`) anywhere to open **Quick Paste**:

- `Enter` copies the citation key (`smith2024attention`).
- `Cmd+Enter` (`Ctrl+Enter`) copies a BibTeX entry.
- `Shift+Enter` copies a formatted reference string.

The selector at the bottom sets how `Enter` writes the key: the bare key, `\cite{key}` for LaTeX, or `[@key]` for Pandoc and Quarto.

From the CLI, export in `bibtex`, `biblatex`, `ris`, or `csl-json`:

```sh
armari citation export --collection <id> --recursive --format bibtex > refs.bib
```

Draft papers without a formal `citation_key` receive deterministic temporary keys during export without displacing any formal keys.

## CSL 1.0.2 formatting

armari bundles four CSL 1.0.2 styles and 63 official CSL locales inside the binary using the pure Go `citeproc-go` engine:

| Style ID | Name |
|---|---|
| `apa` | APA 7th edition |
| `gb-t-7714-2015` | GB/T 7714-2015 (numeric) |
| `ieee` | IEEE |
| `chicago-author-date` | Chicago author-date |

Format either a bibliography or in-text citations, passing explicit `--ids` when sequential numbering order matters:

```sh
armari citation format --ids id1,id2 --style gb-t-7714-2015 --locale zh-CN --mode bibliography
```

### Your own CSL styles

Add any CSL 1.0.2 style, for example one downloaded from the [Zotero style repository](https://www.zotero.org/styles). It is stored on this device and works in every library. In the desktop app, choose **Add style…** in the export dialog, or run:

```sh
armari citation-style add --path ~/Downloads/nature.csl
armari citation format --ids id1,id2 --style nature
armari citation-style remove --id nature
```

Adding the same style again replaces the earlier copy. Dependent styles, which only point to a parent style, are refused; add the parent instead. Datasets and software are cited with their own CSL types.

## Folder auto-`.bib` sync and citation checking

Bind a collection to a local `.bib` file so armari atomically rewrites it whenever papers in that folder change:

```sh
armari collection-bib set --collection-id <id> --target-path /path/to/paper/refs.bib
```

armari hashes the written file and pauses writes instead of overwriting if you edit the `.bib` file externally. Private papers are excluded by default unless `--include-private` is passed.

Check LaTeX (`\cite{key}`, `\cite[p. 42]{key}`) or Pandoc Markdown (`[@key]`) drafts against your library to spot missing keys or incomplete metadata:

```sh
armari citation check --text "$(cat draft.tex)"
```

## Structured paper cards (`extraction`)

When an LLM provider is configured under **Settings > Parsers & Models** (see [External services](../configure/services.md)), armari can extract a structured `paper_card` (`tldr`, `paperType`, `method`, `results`, `code_url`, etc.) from the parsed paper text.

Every extracted claim is checked against the parsed paper text and labeled with an evidence level:

- `no_quote`: quote not found in the paper text.
- `quote_found`: quote matched in the paper text.
- `value_in_quote`: numeric value, metric, and dataset in `results` matched the quote.
- `confirmed`: explicitly confirmed by the user.

Manual edits (`extraction-edit set|add|remove`) are stored separately from machine extractions and survive re-extraction and derived-data rebuilds. Export a comparison table across papers or a handoff context pack (Markdown + BibTeX, private papers excluded):

```sh
armari extraction run --paper '{"citationKey":"smith2024attention"}' --wait
armari comparison get --collection <id>
```
