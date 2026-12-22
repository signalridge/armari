# Search

Search across titles, authors, abstracts, notes, annotations, and parsed PDF full text using keyword retrieval, semantic vectors, or both fused together.

<img src="../../assets/screenshots/search-dark.png#gh-dark-mode-only" alt="armari search results">
<img src="../../assets/screenshots/search-light.png#gh-light-mode-only" alt="armari search results">

## How results are ranked

Results are always ranked at the paper level, each with best-matching section, note, or annotation snippets and page locators. In the desktop app, the `Cmd+K` (`Ctrl+K`) palette also lists those snippets under **Matched Passages**.

1. **Stage 1 (L1 wide recall, top 200 per lane)**: runs four lanes in parallel — `meta` (`paper_fts` across titles, authors, abstracts, venues, tags, notes, and annotations), `body-AND` and `body-NEAR` (`paper_body_fts`), and optional `vec` (one paper-level embedding per paper in `paper_embeddings`).
2. **Stage 2 (L2 in-paper BM25 + weighted RRF)**: scores blocks in candidate papers and fuses all lanes with weighted Reciprocal Rank Fusion (`meta` `1.0`, `body` `0.5`, `vec` `0.7`, `L2` `1.0`).

Use `--mode forest` to return a cross-paper sub-forest of matching outline nodes (up to 30 nodes with ancestor context), or inspect individual papers with `outline`, `get-content`, `grep`, and `render`:

```sh
armari paper search --query "retrieval augmented generation" --limit 20
armari paper search --query "kv cache eviction" --mode forest
armari paper outline --id <paper-id>
armari paper get-content --id <paper-id> --node s0001
armari paper grep --ids <paper-id> --pattern "kv cache"
armari paper render --id <paper-id> --page 3 --out p3.png
```

## Query syntax

Search boxes, smart filters, and CLI `--filter` / `--query` flags share one query parser. Operator precedence is parentheses `(...)`, prefix `-` (exclude), uppercase `OR`, and space-separated implicit `AND`.

| Field | Examples | Values and operators |
|---|---|---|
| `tag` | `tag:ml`, `-tag:survey` | Tag name |
| `year` | `year:2024`, `year:>=2022` | `=`, `>`, `>=`, `<`, `<=` |
| `added` | `added:7d`, `added:2026-12`, `added:>=2026-01-01` | Year, month, or day with `=`, `>`, `>=`, `<`, `<=`; or a period up to now (`7d`, `2w`, `3m`, `1y`) without operators |
| `title` | `title:attention` | Title substring |
| `author` | `author:vaswani`, `author:"Y. Bengio"` | Author name substring |
| `venue` | `venue:neurips` | Venue or short venue |
| `key` | `key:vaswani2017attention` | Exact citation key, case-insensitive, optional `@` |
| `rating` | `rating:>=4` | `0` to `5` with `=`, `>`, `>=`, `<`, `<=` |
| `is` | `is:unread`, `is:private`, `is:retracted` | `unread`, `reading`, `read`, `flagged`, `private`, `draft`, `needs_review`, `ok`, `retracted`, `concern`, `unfiled` (in no folder) |
| `has` | `has:pdf`, `has:note`, `has:doi` | `pdf`, `attachment`, `note`, `notes`, `abstract`, `doi`, `arxiv`, `annotation`, `tag` |
| `type` | `type:conference` | `article`, `conference`, `preprint`, `book`, `chapter`, `thesis`, `report`, `other` |
| `collection` | `collection:reading-list` | Folder name or ID |
| `origin` | `origin:mcp` | Import origin (exact or prefix match) |
| `sha256` | `sha256:a1b2c3d4` | Attachment SHA-256 prefix (8 to 64 hex chars) |

Example combining grouping, negation, and quotes:

```text
(tag:nlp OR tag:llm) year:>=2023 "speculative decoding" -survey
```

Prefix any filter with `-` to invert it: `-added:7d` finds papers added more than a week ago, and `-has:tag` finds untagged papers.

Do not mix metadata field predicates and full-text terms inside the same `OR` expression (for example `tag:ml OR attention` is a syntax error); keep filters in the implicit `AND` chain outside full-text `OR` groups.

## Matching any word and CJK behavior

- **Match any word**: plain multi-word queries default to `AND`. When a plain multi-word query returns zero results on the first page and an `OR` rewrite would match, the UI offers a one-click **Match any word** option (`--match-any` on the CLI).
- **CJK tokenization**: SQLite FTS5 indexes unigrams and bigrams for Chinese, Japanese, and Korean text in titles, notes, annotations, and paper text. Common single-term and all-term CJK technical queries expand to include English equivalents when matching the built-in bilingual term table.

## Built-in embeddings and reranking

Hybrid search combines lexical lanes (`paper_fts` and `paper_body_fts`, top 200 each) with paper-level int8 embeddings (`paper_embeddings`, top 200) and in-paper BM25 via weighted RRF. When `services.embedding.provider` is `"builtin"` (the default `fast` profile using `minishlab/potion-multilingual-128M`, 256d), all indexing and query embedding run locally in-process.

<img src="../../assets/diagrams/hybrid-search-dark.svg#gh-dark-mode-only" alt="armari paper-level hybrid search pipeline: L1 meta, body, and paper vector lanes feeding L2 in-paper BM25, weighted RRF, optional reranking, and ranked papers or forest mode">
<img src="../../assets/diagrams/hybrid-search-light.svg#gh-light-mode-only" alt="armari paper-level hybrid search pipeline: L1 meta, body, and paper vector lanes feeding L2 in-paper BM25, weighted RRF, optional reranking, and ranked papers or forest mode">

If semantic retrieval is unavailable (for example, before downloading the built-in model or while a new model is reindexing in the background), search falls back to keyword-only results with a warning banner (`semanticUnavailable` or `indexBuilding`).

To turn off semantic indexing for a specific library (suppressing `semanticUnavailable` warnings):

```sh
armari library-setting set --key indexing.semantic_enabled --value false
```

You can enable optional cross-encoder reranking over the top RRF candidates (default top 10, maximum 30) using the built-in `BAAI/bge-reranker-base` model or a remote reranker (`cohere`, `jina`, `voyage`, `siliconflow`, `rerank-compatible`). Search hits involving Private papers skip remote rerankers automatically.

## Offline reindex

To rebuild full-text and paper-level indexes at high throughput on large libraries (or after upgrading), stop the daemon and run an offline parallel rebuild:

```sh
armari daemon stop
armari index rebuild --offline --workers 4
```

Optional flags include `--drop-derived`, `--retry-failed`, `--exclude-venue`, and `--semantic=false`.

## Finding related papers

Select a paper to compare its single paper-level vector (title, abstract, top-level headings) and shared local citations against the rest of your library:

```sh
armari paper related --paper '{"citationKey":"vaswani2017attention"}' --limit 10
```
