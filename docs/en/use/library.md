# Library and import

Import PDFs, identifiers, bibliography files, and Zotero libraries, then organize your papers with folders, tags, smart filters, and multiple libraries.

<img src="../../assets/screenshots/library-dark.png#gh-dark-mode-only" alt="armari library workspace">
<img src="../../assets/screenshots/library-light.png#gh-light-mode-only" alt="armari library workspace">

## Importing papers

### PDFs and folders

Drag PDF files or folders onto the main window, press `Cmd+O` (`Ctrl+O`) for files, or `Cmd+Shift+O` (`Ctrl+Shift+O`) for a folder. armari checks the `%PDF-` magic header (file extensions alone are not trusted), computes the SHA-256 digest to deduplicate identical PDFs, and runs local text parsing in the background.

In `managed` mode (default), armari copies the PDF into `<libraryDir>/papers/<shard>/<paper_id>/` using the configured filename template (`{author}{year}-{title}` by default). In `linked` mode, armari stores a reference to the original path without copying bytes.

From the CLI:

```sh
armari import file --path /path/to/paper.pdf
armari import file --path /path/to/folder --link-mode linked --tags ml,2025
```

Pass `--move-source` (in `managed` mode) to delete the source file only after the database commit and readback SHA-256 verification succeed.

### DOIs, arXiv IDs, PMIDs, and bibliography files

Press `Cmd+I` (`Ctrl+I`) to open the Import dialog and paste DOIs, arXiv IDs, PMIDs, or web addresses, one per line, or BibTeX, RIS, EndNote, or CSL-JSON text. A DOI or arXiv ID pasted into **Quick Paste** (`Cmd+Shift+P`) can also be imported from there.

```sh
armari import identifier --identifier 10.1145/3442188.3445922
armari import identifier --identifier "PMID: 20729678"
armari import bibliography --path refs.bib --preserve-citation-keys
```

Supported bibliography extensions are `.bib`, `.bibtex`, `.ris`, `.enw` (EndNote), `.csl.json`, `.json`, and `.csl`.

When a BibTeX entry has a `file` field (written by JabRef, Better BibTeX, Zotero, and Mendeley), armari attaches the PDFs it names. Relative paths start at the `.bib` file's folder. Pass `--link-mode linked` to leave the PDFs where they are instead of copying them.

### Zotero 7 migration

Choose **File > Import from Zotero...** in the desktop menu (or run `armari import zotero`) to migrate from a Zotero 7 `zotero.sqlite` database or a Zotero/Paperlib CSV export.

1. Run a dry-run preview first (`--dry-run`) to inspect item counts, missing attachments, and duplicate conflicts (`skip` or `keep_both`).
2. Confirm with the returned `--plan-token` to import papers, nested collections, colored tags, HTML notes converted to Markdown, and native Zotero 7 PDF annotations without opening the source `zotero.sqlite` for writing.

```sh
armari import zotero --path ~/Zotero/zotero.sqlite --dry-run
armari import zotero --path ~/Zotero/zotero.sqlite --plan-token <token> --wait
```

## Metadata enrichment and field locking

When the library network mode allows it (`identifiers_only` or `identifiers_and_title`), armari enriches imported drafts from upstream academic APIs. Any metadata field you edit manually is recorded under `field_sources` as `"user"`; later automatic enrichments never overwrite user-locked fields.

## Organizing and cleaning up

- **Status and rating**: papers move through `draft`, `needs_review` (shown in the Needs Review view and macOS Dock badge), and `ok`. Track reading state (`unread`, `reading`, `read`), star ratings (`0` to `5`), and flags.
- **Folders (collections)**: nested hierarchy with cycle protection. A paper can belong to multiple folders.
- **Tags and smart filters**: attach tags manually (`source = 'user'`) or via auto-enrichment (`source = 'auto'`). Smart filters save search queries (including nested parent/child filters whose conditions intersect). Tag names ignore case, so `ML` and `ml` are one tag. To merge two tags, rename one to the other's name: the edit dialog then offers **Merge tags**, and the CLI takes `armari tag update --merge`.
- **Deduplication and merging**: armari detects candidate duplicates by normalized DOI, normalized arXiv ID, or normalized title plus year within 1 year. Use `paper merge` (or the Merge dialog) to combine attachments, notes, tags, folders, and annotations into one record.
- **Trash**: deleted items stay in Trash for 30 days by default before permanent purge removes their managed PDF files.

### Keyboard shortcuts in the paper list

| Key | Action |
|---|---|
| `J` / `K` or `Down` / `Up` | Next or previous paper |
| `Shift+J` / `Shift+K` or `Shift+Down` / `Shift+Up` | Extend the selection |
| `Cmd+A` (`Ctrl+A`) | Select all loaded papers |
| `Enter` | Open in the reader |
| `F` | Flag or unflag |
| `E` | Edit metadata |
| `Delete` or `Backspace` | Move to Trash |

`F` and `Delete` act on every selected paper.

## Multiple libraries, backup, and restore

Create additional libraries with `armari library init -L <name>` and switch between them from the status bar switcher in the desktop app, or pass `-L <name>` on the CLI. Rename or delete libraries via the desktop switcher menu or with `armari library rename` / `armari library delete` (see [CLI reference](../reference/cli.md)).

Back up and restore an entire library (database plus managed attachments; pass `--include-linked` to bundle linked files as managed copies):

```sh
armari backup /path/to/backup-dir
armari restore /path/to/backup-dir /path/to/new-data-dir
```

Backups strip rebuildable derived data (parsed paper text `paper_docs`, full-text indexes `paper_fts`/`paper_body_fts`, `paper_embeddings`, graph tables, and the job queue) so archives stay compact; restoring sets a rebuild flag so indexes regenerate cleanly on next start.
