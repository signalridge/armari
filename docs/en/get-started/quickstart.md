# Quickstart

Import a PDF, run a hybrid search, annotate a passage in the reader, and copy a formatted citation.

## 1. Finish first-run setup

Launch `armari` on macOS or Windows and complete the setup wizard:

1. Choose **Offline** (zero external requests) or **Identifiers only** (allows DOI and arXiv lookups). You can change this later under **Settings > Network & Privacy**.
2. Keep the default attachment folder `~/armari` (avoid folders inside iCloud Drive or OneDrive, which can cause sync conflicts).
3. Click **Create library**.

If you are using the CLI on Linux or macOS without opening the window, initialize the default library and check the environment:

```sh
armari library init
armari doctor
```

## 2. Import your first PDF

Drag a PDF file onto the armari window, or press `Cmd+O` (`Ctrl+O` on Windows) to pick files from disk.

From the CLI, run:

```sh
armari import file --path /path/to/paper.pdf
```

armari copies the PDF into your managed attachment folder (`~/armari/papers/<shard>/<paper_id>/`), verifies its SHA-256 hash, parses the text and outline into SQLite (`paper_docs`, full-text FTS5), and computes one embedding per paper with the built-in `fast` vector model.

<img src="../../assets/screenshots/library-dark.png#gh-dark-mode-only" alt="armari library workspace">
<img src="../../assets/screenshots/library-light.png#gh-light-mode-only" alt="armari library workspace">

If your library is in `identifiers_only` or `identifiers_and_title` mode, armari also extracts any DOI or arXiv ID from the PDF and fills in title, authors, venue, and year automatically. You can also import directly by identifier with Quick Paste (`Cmd+Shift+P` or `Ctrl+Shift+P`), or via CLI:

```sh
armari import identifier --identifier 2401.12345
```

## 3. Search your library

Type a query in the search bar or press `Cmd+K` (`Ctrl+K`). Results are papers ranked by keyword, full-text, and (optionally) semantic match; each shows its best-matching sections with page numbers, and the palette lists them under **Matched Passages**.

Combine full-text keywords with structured filters:

```text
tag:ml year:>=2023 attention
```

From the CLI:

```sh
armari paper search --query "attention mechanism" --filter "year:>=2022"
armari paper search --query "kv cache quantization" --mode forest
```

Because `offline` mode runs the built-in FTS5 keyword index and static `fast` embeddings (`minishlab/potion-multilingual-128M`) locally once model weights are present, keyword search works out of the box and hybrid search runs locally without calling an external API.

## 4. Read and annotate

Select a paper and press `Enter` (or click **Read** in the detail pane) to open the built-in PDF reader.

- Select text in the PDF to create a highlight or underline annotation, pick a semantic color, and attach a comment.
- Use the region tool to capture a figure or equation as an image annotation.
- Open the **Notes** panel to write Markdown notes linked to the paper; changes auto-save after a short pause.

<img src="../../assets/screenshots/reader-dark.png#gh-dark-mode-only" alt="armari PDF reader">
<img src="../../assets/screenshots/reader-light.png#gh-light-mode-only" alt="armari PDF reader">

To export annotations for a PDF attachment from the CLI as Markdown:

```sh
armari annotation export --attachment-id <attachment-id>
```

## 5. Export a citation

Press `Cmd+Shift+P` (`Ctrl+Shift+P`) anywhere to open the **Quick Paste** floating window. Search for your paper and press:

- `Enter` to copy the citation key (for example `smith2024attention`).
- `Cmd+Enter` (`Ctrl+Enter`) to copy a BibTeX entry.
- `Shift+Enter` to copy a formatted reference.

From the CLI, format references with any built-in CSL 1.0.2 style (`apa`, `gb-t-7714-2015`, `ieee`, `chicago-author-date`) or export BibTeX, BibLaTeX, RIS, or CSL-JSON:

```sh
armari citation format --all --style ieee
armari citation export --all --format bibtex > refs.bib
```

## Next steps

- [Library & import](../use/library.md): organize with folders, tags, smart filters, and Zotero migration.
- [Search](../use/search.md): learn the full filter syntax and reranking options.
- [MCP integration](../integrate/mcp.md): expose your library to Claude Code, OpenAI Codex, or Cursor.
