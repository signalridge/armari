# Search

Search across titles, authors, abstracts, notes, annotations, and parsed PDF full text using keyword retrieval, semantic vectors, or both fused together.

<img src="../../assets/screenshots/search-dark.png#gh-dark-mode-only" alt="armari search results">
<img src="../../assets/screenshots/search-light.png#gh-light-mode-only" alt="armari search results">

## By Paper vs. By Passage

Use the toolbar toggle (or the `paper search` and `passage search` commands) to pick how results are grouped:

- **By Paper**: combines metadata FTS5 (`paper_fts`) and top passage scores using Reciprocal Rank Fusion (RRF), returning each matching paper with up to three highlighted excerpts.
- **By Passage**: searches chunked body text, abstracts, notes, and annotation quotes/comments (`chunk_fts` + `embeddings` via RRF). Each passage hit includes a `Locator` with attachment SHA-256, page number, and PDF bounding rectangles so clicking it jumps straight to that spot in the reader.

```sh
armari paper search --query "retrieval augmented generation" --limit 20
armari passage search --query "kv cache eviction" --max-tokens 2000
```

## Query syntax

Search boxes, smart filters, and CLI `--filter` / `--query` flags share one query parser. Operator precedence is parentheses `(...)`, prefix `-` (exclude), uppercase `OR`, and space-separated implicit `AND`.

| Field | Examples | Values and operators |
|---|---|---|
| `tag` | `tag:ml`, `-tag:survey` | Tag name |
| `year` | `year:2024`, `year:>=2022` | `=`, `>`, `>=`, `<`, `<=` |
| `author` | `author:vaswani`, `author:"Y. Bengio"` | Author name substring |
| `venue` | `venue:neurips` | Venue or short venue |
| `rating` | `rating:>=4` | `0` to `5` with `=`, `>`, `>=`, `<`, `<=` |
| `is` | `is:unread`, `is:private`, `is:retracted` | `unread`, `reading`, `read`, `flagged`, `private`, `draft`, `needs_review`, `ok`, `retracted`, `concern` |
| `has` | `has:pdf`, `has:note`, `has:doi` | `pdf`, `attachment`, `note`, `notes`, `abstract`, `doi`, `arxiv` |
| `type` | `type:conference` | `article`, `conference`, `preprint`, `book`, `chapter`, `thesis`, `report`, `other` |
| `collection` | `collection:reading-list` | Folder name or ID |
| `origin` | `origin:mcp` | Import origin (exact or prefix match) |
| `sha256` | `sha256:a1b2c3d4` | Attachment SHA-256 prefix (8 to 64 hex chars) |

Example combining grouping, negation, and quotes:

```text
(tag:nlp OR tag:llm) year:>=2023 "speculative decoding" -survey
```

Do not mix metadata field predicates and full-text terms inside the same `OR` expression (for example `tag:ml OR attention` is a syntax error); keep filters in the implicit `AND` chain outside full-text `OR` groups.

## Matching any word and CJK behavior

- **Match any word**: plain multi-word queries default to `AND`. When a plain multi-word query returns zero results on the first page and an `OR` rewrite would match, the UI offers a one-click **Match any word** option (`--match-any` on the CLI).
- **CJK tokenization**: SQLite FTS5 indexes unigrams and bigrams for Chinese, Japanese, and Korean text in titles, notes, annotations, and chunks. Common single-term and all-term CJK technical queries expand to include English equivalents when matching the built-in bilingual term table.

## Built-in embeddings and reranking

Hybrid search fuses top-200 keyword candidates and top-200 int8 vector candidates via RRF. When `services.embedding.provider` is `"builtin"` (the default `fast` profile using `minishlab/potion-multilingual-128M`, 256d), all indexing and query embedding run locally in-process.

<img src="../../assets/diagrams/hybrid-search-dark.svg#gh-dark-mode-only" alt="armari hybrid search pipeline from query parsing to FTS5 and int8 vectors, RRF fusion, optional reranking, and passage locators">
<img src="../../assets/diagrams/hybrid-search-light.svg#gh-light-mode-only" alt="armari hybrid search pipeline from query parsing to FTS5 and int8 vectors, RRF fusion, optional reranking, and passage locators">

If semantic retrieval is unavailable (for example, before downloading the built-in model or while a new model is reindexing in the background), search falls back to keyword-only results with a warning banner (`semanticUnavailable` or `indexBuilding`).

You can enable optional cross-encoder reranking over the top RRF candidates (default top 10, maximum 30) using the built-in `BAAI/bge-reranker-base` model or a remote reranker (`cohere`, `jina`, `voyage`, `siliconflow`, `rerank-compatible`). Search hits involving Private papers skip remote rerankers automatically.

## Finding related papers

Select a paper to compute its normalized chunk centroid and inspect related papers in your library by cosine similarity and shared local citations:

```sh
armari paper related --paper '{"citationKey":"vaswani2017attention"}' --limit 10
```
