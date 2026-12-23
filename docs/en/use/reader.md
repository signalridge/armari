# PDF reader and annotations

Read PDFs directly inside armari with streaming page loading, system CJK fallback fonts, text and region annotations, and Markdown notes.

<img src="../../assets/screenshots/reader-dark.png#gh-dark-mode-only" alt="armari PDF reader">
<img src="../../assets/screenshots/reader-light.png#gh-light-mode-only" alt="armari PDF reader">

## How the built-in reader works

The reader runs PDFium compiled to WebAssembly inside a dedicated Web Worker (`@embedpdf/pdfium`).

- **Range streaming**: pages load in 256 KiB HTTP `Range` chunks inside a 4 MiB worker LRU cache (broken cross-reference tables fall back to whole-file caching while open). Closing the document releases the worker and its linear memory.
- **System CJK fallback fonts**: when a PDF references non-embedded CJK fonts (`gb2312`, `big5`, `shiftjis`, `hangeul`), armari scans your OS font directories and serves matching system fonts over local `armari-font://` or `/api/v1/fonts/*` endpoints. If a charset is missing on your system, a warning banner names the missing charset.
- **Paper surface**: in dark mode, switch between white paper and a warm dark paper surface from the reader toolbar. Reading position and surface choice persist per attachment in local storage.

## Creating and managing annotations

Select a tool from the reader toolbar or select text directly on the page:

- **Highlight, underline, and note**: select text or place a sticky note, pick a semantic color, and add a comment. Annotations save immediately to SQLite and their quoted text and comments are indexed with the paper, so search finds them and shows the matching annotation as a snippet.
- **Region capture (`image`)**: drag a box over a figure, table, or equation to save a cropped PNG preview attached to the annotation. Previews appear in the annotation sidebar and can be copied, downloaded, or embedded into Markdown exports.
- **Sidebar tabs**: switch between thumbnails, document outline, and annotations filtered by color or type.
- **Copy with citation**: after selecting text, or in an annotation, copy the quote together with its citation key and page, such as `“…” [@smith2024attention, p. 5]`. If Quick Paste is set to LaTeX keys, the quote uses `\cite[p.~5]{…}`.

## Links and navigation

Links inside the PDF are clickable. A citation, figure, or section link jumps to its target; go back with `Cmd+[` (`Alt+Left`) and forward with `Cmd+]` (`Alt+Right`), or use the toolbar arrows. Web links show their address and ask before they open in your browser.

## Embedded PDF annotations (import and export)

Use the reader toolbar menu (or CLI) to exchange annotations with external PDF viewers using standard PDF `/Annot` objects (`/Highlight`, `/Underline`, `/Squiggly`, `/Text`, `/FreeText`, `/Square`):

```sh
armari annotation import-pdf --attachment-id <id>
armari annotation export-pdf --attachment-id <id> --dest-path /path/to/annotated.pdf
```

`annotation export-pdf` always writes to a new copy and refuses to overwrite managed files in your library directory. In the headless Web UI, download an annotated copy from `/api/v1/attachments/{id}/annotated-pdf`.

## Exporting annotations to Markdown

Export all annotations for an attachment as Markdown (optionally embedding region capture images):

```sh
armari annotation export --attachment-id <id>
```

You can customize the Markdown output using annotation templates (`armari annotation-template get` / `set`).

## Notes editor

Open the **Notes** panel beside the PDF to write Markdown notes tied to the paper. Changes auto-save after 220 ms of inactivity. If a note fails to save, the local draft stays intact with an error banner until saved. You can also convert a Markdown attachment into a paper note with `armari note from-attachment`.

Notes created or edited via CLI or MCP refresh live in an open reader window when the paper event arrives.
