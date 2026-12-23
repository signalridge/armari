# Operations & CLI reference

> This page is generated from the operation registry, Cobra command tree, and error specification by `internal/tools/armari-gen`. Do not edit it by hand.

Complete list of standalone CLI commands, registry-backed operations (CLI commands and MCP tools), flags, and exit codes. Descriptions are sourced directly from the code.

**Totals:** 203 operations across 52 nouns (65 MCP tools: 38 read-only, 27 write/network, 9 local-only on MCP).

## Standalone CLI commands

Built-in CLI commands implemented outside the operation registry (plus top-level `search` alias for `paper search`).

| Command | Flags | Description |
|---|---|---|
| `armari backup [dest-dir]` | `--dest`, `--include-linked` | Back up a library database and files via the resident daemon (dest-dir must not exist yet) |
| `armari config get [key]` | `--key` | Get one configuration key or the full effective snapshot |
| `armari config list [section]` | `--section` | List configuration keys, values, and reload classes |
| `armari config set <key> <value> \| <key>=<value>...` | `--expected-revision` | Set one or more config.toml keys atomically via Manager.Apply |
| `armari config unset <key>...` | `--expected-revision` | Remove one or more keys from config.toml via Manager.Apply |
| `armari daemon restart` | — | Restart the resident daemon |
| `armari daemon start` | — | Start the resident daemon if not already running |
| `armari daemon status` | — | Show resident daemon status (exits 0 with running:false when stopped) |
| `armari daemon stop` | — | Stop the running resident daemon |
| `armari doctor` | `--allow-network-fs` | Diagnose local environment, config.toml, storage, daemon, and library bindings |
| `armari embed fetch [model-or-profile]` | `--force` | Download and verify a pinned built-in embedding or reranker model (subject to privacy consent) |
| `armari embed import <model-or-profile>` | `--from` | Import and SHA-256 verify a model directory offline from local disk |
| `armari embed profiles` | — | List built-in embedding profiles and active configuration |
| `armari embed status [model-or-profile]` | — | Show installation and verification status of built-in models |
| `armari embed verify [model-or-profile]` | `--full` | Verify installed model files against pinned SHA-256 digests |
| `armari eval metadata` | `--testdata` | Evaluate offline scrape pipeline against recorded metadata fixtures |
| `armari eval search` | `--allow-non-loopback`, `--chunks-per-paper`, `--dataset`, `--db`, `--dim`, `--embed-api-key`, `--embed-model`, `--embed-url`, `--fulltext`, `--iters`, `--mode`, `--ollama-model`, `--ollama-url`, `--papers`, `--reuse-db` | Evaluate retrieval quality and latency targets |
| `armari healthcheck` | — | Check whether the resident daemon is ready without starting it |
| `armari library init` | `--allow-network-fs` | Initialize a new empty armari library in the data directory |
| `armari library sync-organized` | `--create-missing`, `--csv`, `--link-mode`, `--role`, `--root` | Sync pre-organized PDF files from a CSV manifest into the library's attachments table (offline) |
| `armari mcp` | `--log-file` | Run the stdio MCP thin client forwarding to the resident daemon |
| `armari restore <backup-dir> <new-data-dir>` | — | Restore a library backup into an empty directory |
| `armari search [query]` | `--all`, `--all-libraries`, `--collection`, `--cursor`, `--disable-keyword`, `--disable-semantic`, `--filter`, `--ids`, `--input`, `--limit`, `--match-any`, `--max-bytes`, `--mode`, `--query`, `--recursive`, `--scope`, `--searches`, `--semantic`, `--smart-filter-id` | Search papers across the library (alias for 'paper search') |
| `armari serve` | `--allow-network-fs`, `--auto`, `--drain-linger`, `--http-listen`, `--idle-timeout`, `--remote-listen`, `--standby-interval`, `--version` | Run the headless resident armari daemon |

## Operation groups

Operations grouped by noun. All CLI commands also accept global flags (`--json`, `-q`, `-L`, `--data`, `--config`, `--dry-run`, `--input`, etc.).

### `annotation`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `annotation.create` | `armari annotation create` | — | `write` | HTTP | `--attachment-id`, `--clear`, `--color`, `--comment`, `--page`, `--page-label`, `--plan-token`, `--rects`, `--request-id`, `--sort-index`, `--text`, `--type` | Create an annotation and synchronize the paper search index in one transaction. |
| `annotation.delete` | `armari annotation delete` | — | `write` | HTTP | `--clear`, `--id`, `--plan-token`, `--request-id` | Delete an annotation and synchronize the paper search index in one transaction. |
| `annotation.export` | `armari annotation export` | — | `read` | — | `--attachment-id`, `--citation-key`, `--template`, `--title` | Export all annotations on a visible attachment as formatted Markdown. |
| `annotation.export-pdf` | `armari annotation export-pdf` | `export_pdf_annotations` | `write` | MCP, HTTP | `--attachment-id`, `--author`, `--clear`, `--confirm-overwrite`, `--dest-path`, `--library-id`, `--plan-token`, `--request-id` | Write an attachment's annotations onto a new PDF copy without overwriting the source PDF unless explicitly confirmed. |
| `annotation.get` | `armari annotation get` | — | `read` | — | `--id` | Get a single PDF annotation by ID. |
| `annotation.import-pdf` | `armari annotation import-pdf` | `import_pdf_annotations` | `write` | MCP, HTTP | `--attachment-id`, `--clear`, `--library-id`, `--plan-token`, `--request-id`, `--skip-text-extraction` | Extract embedded PDF annotations from an attachment PDF and import new deduplicated records. |
| `annotation.list` | `armari annotation list` | `list_annotations` | `read` | — | `--arxiv`, `--attachment-id`, `--citation-key`, `--cursor`, `--doi`, `--id`, `--limit`, `--max-bytes`, `--page`, `--selector`, `--sha256`, `--type` | List PDF annotations for an attachment or visible paper with optional page and type filters. |
| `annotation.update` | `armari annotation update` | — | `write` | HTTP | `--clear`, `--color`, `--comment`, `--expected-revision`, `--id`, `--page`, `--page-label`, `--rects`, `--request-id`, `--sort-index`, `--text` | Update an annotation and synchronize the paper search index in one transaction. |

### `annotation-template`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `annotation-template.get` | `armari annotation-template get` | — | `read` | — | — | Get the configured Markdown export header template for annotations. |
| `annotation-template.set` | `armari annotation-template set` | — | `write` | HTTP | `--clear`, `--plan-token`, `--request-id`, `--template` | Set or clear the configured Markdown export header template for annotations. |

### `app`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `app.get` | `armari app get` | `get_app_info` | `read` | — | — | Get host platform metadata, runtime capabilities, and (when permitted locally) workspace paths. |

### `approval`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `approval.deny` | `armari approval deny` | — | `write` | HTTP | `--clear`, `--library-id`, `--purpose`, `--request-id`, `--target-url` | Record that a target origin is denied for a library outbound purpose, in one step: an active approval is revoked, otherwise a revoked record is stored. Never creates an active approval. |
| `approval.grant` | `armari approval grant` | — | `write` | HTTP | `--clear`, `--library-id`, `--purpose`, `--request-id`, `--target-url` | Approve an external endpoint URL or host for a library outbound purpose. |
| `approval.list` | `armari approval list` | — | `read` | HTTP | `--include-revoked`, `--library-id` | List confirmed outbound non-loopback endpoint and host approvals. |
| `approval.revoke` | `armari approval revoke` | — | `write` | HTTP | `--approval-id`, `--clear`, `--library-id`, `--purpose`, `--request-id`, `--target-url` | Revoke a previously granted outbound approval by ID or target URL. |

### `attachment`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `attachment.check` | `armari attachment check` | — | `write` | HTTP | `--all`, `--clear`, `--id`, `--plan-token`, `--request-id`, `--selector`, `--selector-arxiv`, `--selector-citation-key`, `--selector-doi`, `--selector-id`, `--selector-sha256` | Verify on-disk file presence and digests for visible attachments. |
| `attachment.convert` | `armari attachment convert` | — | `write` | HTTP | `--clear`, `--id`, `--plan-token`, `--request-id` | Convert a linked attachment into managed library storage. |
| `attachment.delete` | `armari attachment delete` | — | `write` | HTTP | `--clear`, `--id`, `--plan-token`, `--request-id` | Delete an attachment, clear its parsed document chunks, and queue safe managed file cleanup in one transaction. |
| `attachment.download` | `armari attachment download` | — | `network` | HTTP | `--id`, `--timeout`, `--wait` | Fetch an on-demand attachment from configured remote sync storage. |
| `attachment.get` | `armari attachment get` | — | `read` | — | `--id` | Get a single attachment belonging to a visible paper. |
| `attachment.import` | `armari attachment import` | — | `write` | HTTP | `--arxiv`, `--citation-key`, `--clear`, `--doi`, `--id`, `--link-mode`, `--move-source`, `--path`, `--plan-token`, `--request-id`, `--role`, `--selector`, `--sha256` | Attach a local file to a visible paper with staging verification, idempotency, and optional moveSource cleanup. |
| `attachment.list` | `armari attachment list` | — | `read` | — | `--arxiv`, `--citation-key`, `--doi`, `--id`, `--selector`, `--sha256` | List attachments for a visible paper with path exposure gated on caller capabilities. |
| `attachment.open` | `armari attachment open` | — | `read` | — | `--id` | Open an attachment file in the host OS default application. |
| `attachment.parse` | `armari attachment parse` | — | `write` | HTTP | `--clear`, `--id`, `--plan-token`, `--request-id` | Re-parse one PDF attachment with the enabled external layout parser (MinerU, PaddleOCR or Docling), subject to the privacy gates; dryRun only reports the parser. |
| `attachment.relink` | `armari attachment relink` | — | `write` | HTTP | `--clear`, `--id`, `--path`, `--plan-token`, `--request-id` | Relink a missing or moved attachment to a new local file path. |
| `attachment.rename` | `armari attachment rename` | — | `write` | HTTP | `--clear`, `--id`, `--plan-token`, `--request-id`, `--template` | Rename a managed attachment file according to the filename template. |
| `attachment.resolve-link` | `armari attachment resolve-link` | — | `read` | — | `--url` | Parse and validate an armari://open?... deep link against visible library attachments. |
| `attachment.reveal` | `armari attachment reveal` | — | `read` | — | `--id` | Reveal an attachment file in the host OS file manager. |

### `audit`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `audit.list` | `armari audit list` | — | `read` | HTTP | `--auth-failed`, `--library-id`, `--limit` | Query privacy-safe remote access and authentication audit log records. |

### `citation`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `citation.check` | `armari citation check` | `check_citations` | `read` | — | `--keys`, `--text` | Verify draft citation keys against visible papers in the library and flag missing, duplicate, or incomplete references. |
| `citation.export` | `armari citation export` | `export_citations` | `read` | — | `--all`, `--collection`, `--filter`, `--format`, `--ids`, `--only-deleted`, `--recursive`, `--scope`, `--smart-filter-id` | Export citations for visible papers in bibtex, biblatex, ris, or csl-json format. |
| `citation.format` | `armari citation format` | `format_citations` | `read` | — | `--all`, `--collection`, `--filter`, `--ids`, `--locale`, `--locators`, `--mode`, `--only-deleted`, `--recursive`, `--scope`, `--smart-filter-id`, `--style` | Format bibliography entries or in-text citations for visible papers using a bundled or user-added CSL 1.0.2 style and locale. |
| `citation.regenerate` | `armari citation regenerate` | `regenerate_citation_key` | `write` | — | `--arxiv`, `--citation-key`, `--clear`, `--doi`, `--expected-revision`, `--id`, `--paper`, `--request-id`, `--selector`, `--sha256`, `--template` | Regenerate and persist a unique citation key for a visible paper. |

### `citation-style`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `citation-style.add` | `armari citation-style add` | — | `write` | HTTP | `--clear`, `--path`, `--request-id` | Add a CSL 1.0.2 citation style from a local .csl file, replacing an earlier copy of the same style. |
| `citation-style.list` | `armari citation-style list` | `list_citation_styles` | `read` | — | — | List bundled and user-added CSL 1.0.2 citation styles and supported locales. |
| `citation-style.remove` | `armari citation-style remove` | — | `write` | HTTP | `--clear`, `--id`, `--request-id` | Remove a user-added CSL citation style. Bundled styles cannot be removed. |

### `citation-template`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `citation-template.get` | `armari citation-template get` | — | `read` | — | — | Get the configured citation key generation template. |
| `citation-template.set` | `armari citation-template set` | — | `write` | — | `--clear`, `--expected-revision`, `--request-id`, `--template` | Set the citation key generation template. |

### `collection`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `collection.add` | `armari collection add` | `add_to_collection` | `write` | MCP, HTTP | `--all`, `--clear`, `--collection`, `--collection-id`, `--filter`, `--ids`, `--plan-token`, `--recursive`, `--request-id`, `--scope` | Add visible papers matching scope to a collection. |
| `collection.create` | `armari collection create` | — | `write` | HTTP | `--clear`, `--default-private`, `--name`, `--parent-id`, `--plan-token`, `--position`, `--request-id` | Create a new collection optionally nested under a parent collection. |
| `collection.delete` | `armari collection delete` | — | `write` | HTTP | `--clear`, `--id`, `--plan-token`, `--request-id` | Delete a collection and its descendant subcollections. |
| `collection.get` | `armari collection get` | — | `read` | — | `--id` | Get a collection by ID with its visible active paper count. |
| `collection.list` | `armari collection list` | `list_collections` | `read` | — | — | List all collections ordered by position and name with visible active paper counts. |
| `collection.move` | `armari collection move` | — | `write` | HTTP | `--clear`, `--expected-revision`, `--id`, `--parent-id`, `--position`, `--request-id` | Move a collection under another parent collection (rejecting cycles). |
| `collection.remove` | `armari collection remove` | `remove_from_collection` | `write` | MCP, HTTP | `--all`, `--clear`, `--collection`, `--collection-id`, `--filter`, `--ids`, `--plan-token`, `--recursive`, `--request-id`, `--scope` | Remove visible papers matching scope from a collection. |
| `collection.update` | `armari collection update` | — | `write` | HTTP | `--clear`, `--default-private`, `--expected-revision`, `--id`, `--name`, `--position`, `--request-id` | Rename or reposition a collection. |

### `collection-bib`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `collection-bib.delete` | `armari collection-bib delete` | — | `write` | HTTP | `--clear`, `--collection-id`, `--library-id`, `--request-id` | Unbind automatic .bib export from a collection without deleting the file on disk. |
| `collection-bib.get` | `armari collection-bib get` | — | `read` | HTTP | `--collection-id`, `--library-id` | Get the device-local automatic .bib export binding for a collection. |
| `collection-bib.list` | `armari collection-bib list` | — | `read` | HTTP | `--library-id` | List device-local automatic .bib export bindings for collections. |
| `collection-bib.set` | `armari collection-bib set` | — | `write` | HTTP | `--clear`, `--collection-id`, `--confirm-overwrite`, `--include-private`, `--library-id`, `--request-id`, `--target-path` | Bind a collection to a local .bib file for atomic auto-export on folder changes. |
| `collection-bib.sync` | `armari collection-bib sync` | — | `write` | HTTP | `--clear`, `--collection-id`, `--library-id` | Synchronize bound collection .bib files atomically, pausing if modified externally. |

### `comparison`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `comparison.get` | `armari comparison get` | `get_comparison` | `read` | — | `--all`, `--collection`, `--cursor`, `--fields`, `--filter`, `--ids`, `--limit`, `--max-bytes`, `--recursive`, `--schema-id`, `--scope` | Build a read-only local extraction comparison table across scoped visible papers. |

### `discover`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `discover.list` | `armari discover list` | `list_discover_sources` | `read` | — | — | List configured online academic discovery providers and their availability. |
| `discover.search` | `armari discover search` | `search_discover` | `network` | — | `--author`, `--clear`, `--cursor`, `--keywords`, `--limit`, `--max-bytes`, `--page-limit`, `--sources`, `--year-from`, `--year-to` | Search online academic databases with deduplication, visibility-checked library matching, and bounded cursor cache. |

### `discover-auth`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `discover-auth.begin` | `armari discover-auth begin` | — | `network` | HTTP | `--source` | Start connecting an alphaXiv account: returns the browser authorization URL (and opens the browser when the caller can). |
| `discover-auth.disconnect` | `armari discover-auth disconnect` | — | `write` | HTTP | `--clear`, `--source` | Disconnect the alphaXiv account on this device and, best effort, revoke its tokens at alphaXiv. |
| `discover-auth.wait` | `armari discover-auth wait` | — | `network` | HTTP | `--flow-id` | Wait (up to 5 minutes) for the browser authorization started by discover-auth.begin to finish. |

### `extraction`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `extraction.apply-tags` | `armari extraction apply-tags` | — | `write` | — | `--arxiv`, `--citation-key`, `--clear`, `--doi`, `--expected-revision`, `--id`, `--plan-token`, `--request-id`, `--schema-id`, `--selector`, `--sha256`, `--tags` | Convert extracted paper card keywords into paper tags marked with source=auto. |
| `extraction.batch` | `armari extraction batch` | — | `write` | — | `--all`, `--clear`, `--collection`, `--filter`, `--force`, `--ids`, `--plan-token`, `--recursive`, `--request-id`, `--schema-id`, `--scope` | Preview LLM call counts (dryRun) or enqueue structured extraction jobs across a visible paper scope. |
| `extraction.confirm` | `armari extraction confirm` | — | `write` | — | `--arxiv`, `--attachment-id`, `--citation-key`, `--clear`, `--doi`, `--expected-revision`, `--id`, `--locator-sha256`, `--page`, `--page-index`, `--page-label`, `--paper`, `--path`, `--quote`, `--rects`, `--request-id`, `--schema-id`, `--schema-version`, `--selector`, `--sha256` | Confirm supporting PDF locator evidence for an extracted field. |
| `extraction.export` | `armari extraction export` | `export_extraction` | `read` | — | `--arxiv`, `--citation-key`, `--doi`, `--format`, `--id`, `--paper`, `--schema-id`, `--selector`, `--sha256` | Export an overlaid extraction result as JSON or Markdown. |
| `extraction.get` | `armari extraction get` | `get_extraction` | `read` | — | `--arxiv`, `--citation-key`, `--doi`, `--id`, `--paper`, `--schema-id`, `--selector`, `--sha256` | Get structured extraction results, verified evidence locators, and user edit overlays for a visible paper. |
| `extraction.list` | `armari extraction list` | — | `read` | — | `--paper-ids`, `--schema-id` | List compact overlaid paper card summaries for visible papers. |
| `extraction.run` | `armari extraction run` | `extract_paper` | `write` | — | `--arxiv`, `--citation-key`, `--clear`, `--doi`, `--expected-revision`, `--force`, `--id`, `--paper`, `--request-id`, `--schema-id`, `--selector`, `--sha256`, `--timeout`, `--wait` | Enqueue structured LLM extraction on the pipeline queue and await completion up to shortWait. |

### `extraction-edit`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `extraction-edit.add` | `armari extraction-edit add` | — | `write` | — | `--arxiv`, `--attachment-id`, `--citation-key`, `--clear`, `--doi`, `--expected-revision`, `--id`, `--locator-sha256`, `--page`, `--page-index`, `--page-label`, `--paper`, `--path`, `--quote`, `--rects`, `--request-id`, `--schema-id`, `--schema-version`, `--selector`, `--sha256`, `--value` | Append an item to an extraction array field in the user edit overlay. |
| `extraction-edit.discard` | `armari extraction-edit discard` | — | `write` | — | `--arxiv`, `--citation-key`, `--clear`, `--doi`, `--expected-revision`, `--id`, `--paper`, `--path`, `--request-id`, `--schema-id`, `--selector`, `--sha256` | Discard a user edit overlay entry. |
| `extraction-edit.keep` | `armari extraction-edit keep` | — | `write` | — | `--arxiv`, `--citation-key`, `--clear`, `--doi`, `--expected-revision`, `--id`, `--paper`, `--path`, `--request-id`, `--schema-id`, `--schema-version`, `--selector`, `--sha256` | Carry forward an orphaned user edit under the current schema version. |
| `extraction-edit.remove` | `armari extraction-edit remove` | — | `write` | — | `--arxiv`, `--citation-key`, `--clear`, `--doi`, `--expected-revision`, `--id`, `--paper`, `--path`, `--request-id`, `--schema-id`, `--schema-version`, `--selector`, `--sha256`, `--value` | Remove an item or field via the user edit overlay. |
| `extraction-edit.set` | `armari extraction-edit set` | — | `write` | — | `--arxiv`, `--attachment-id`, `--citation-key`, `--clear`, `--doi`, `--expected-revision`, `--id`, `--locator-sha256`, `--page`, `--page-index`, `--page-label`, `--paper`, `--path`, `--quote`, `--rects`, `--request-id`, `--schema-id`, `--schema-version`, `--selector`, `--sha256`, `--value` | Set or override a scalar/object field in the user edit overlay. |

### `extraction-schema`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `extraction-schema.list` | `armari extraction-schema list` | `list_extraction_schemas` | `read` | — | — | List available structured extraction schemas. |

### `feed`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `feed.add` | `armari feed add` | `add_feed_entry` | `write` | — | `--clear`, `--entry-id`, `--expected-revision`, `--request-id` | Import a feed entry into the library as a paper. |
| `feed.list` | `armari feed list` | `list_feed` | `read` | — | `--cursor`, `--limit`, `--max-bytes`, `--subscription-id`, `--unread-only` | List feed entries from subscriptions with keyset cursor pagination. |
| `feed.update` | `armari feed update` | `update_feed` | `write` | — | `--clear`, `--ids`, `--read`, `--request-id`, `--subscription-id` | Mark feed entries or a subscription feed as read or unread. |

### `graph`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `graph.context` | `armari graph context` | `get_graph_context` | `read` | — | `--arxiv`, `--citation-key`, `--direction`, `--doi`, `--id`, `--limit`, `--max-bytes`, `--peer`, `--selector`, `--sha256` | Read local references and cached citation contexts and intents for a visible paper (never accesses network). |
| `graph.expand` | `armari graph expand` | `expand_graph` | `network` | — | `--clear`, `--direction`, `--force`, `--max-edges`, `--max-nodes`, `--max-requests`, `--providers`, `--request-id`, `--seeds`, `--timeout`, `--wait` | Expand 1-hop cached citation edges for non-private seed papers via approved external providers within a budget. |
| `graph.get` | `armari graph get` | `get_graph` | `read` | — | `--depth`, `--direction`, `--include-external`, `--include-unmatched-refs`, `--max-bytes`, `--max-nodes`, `--seeds` | Read a local citation subgraph from parsed references and cached external edges (never accesses network). |
| `graph.neighbors` | `armari graph neighbors` | `list_graph_neighbors` | `read` | — | `--arxiv`, `--citation-key`, `--cursor`, `--direction`, `--doi`, `--id`, `--include-external`, `--include-unmatched-refs`, `--limit`, `--max-bytes`, `--node-id`, `--selector`, `--sha256`, `--sort` | List paginated 1-hop citation neighbors for a paper or cached node from local data only. |
| `graph.paths` | `armari graph paths` | `find_graph_paths` | `read` | — | `--directed`, `--from`, `--include-external`, `--max-bytes`, `--max-hops`, `--max-paths`, `--to` | Find shortest citation paths between two visible papers within the local cached graph (never accesses network). |

### `import`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `import.bibliography` | `armari import bibliography` | — | `write` | HTTP | `--clear`, `--collection-id`, `--content`, `--format`, `--link-mode`, `--path`, `--plan-token`, `--preserve-citation-keys`, `--private`, `--request-id`, `--tags` | Import BibTeX, RIS, EndNote or CSL-JSON bibliography content or a local file, attaching the PDFs a local BibTeX file names. |
| `import.clipboard` | `armari import clipboard` | — | `write` | — | `--clear`, `--collection-id`, `--plan-token`, `--private`, `--request-id`, `--tags` | Read plain text from the host OS clipboard and import recognized bibliography or identifiers. |
| `import.file` | `armari import file` | `import_file` | `write` | MCP, HTTP | `--clear`, `--collection-id`, `--link-mode`, `--move-source`, `--path`, `--paths`, `--plan-token`, `--private`, `--request-id`, `--tags` | Import local PDF files into the library with SHA-256 readback, atomic DB/job/receipt commit, and moveSource safety. |
| `import.identifier` | `armari import identifier` | `import_identifier` | `write` | MCP, HTTP | `--clear`, `--collection-id`, `--identifier`, `--plan-token`, `--private`, `--request-id`, `--tags` | Import a paper by DOI, arXiv ID or PMID with ambiguity detection and atomic draft+job creation (A-15, E-05). |
| `import.text` | `armari import text` | — | `write` | HTTP | `--clear`, `--collection-id`, `--plan-token`, `--private`, `--request-id`, `--tags`, `--text` | Parse pasted BibTeX/RIS/CSL-JSON or extracted identifiers and import into the library. |
| `import.zotero` | `armari import zotero` | `import_zotero` | `write` | MCP, HTTP | `--clear`, `--collection-id`, `--conflict-policy`, `--data-dir`, `--format`, `--include-annotations`, `--include-group-libraries`, `--include-notes`, `--library-id`, `--link-mode`, `--linked-base-dir`, `--path`, `--plan-token`, `--preserve-citation-keys`, `--private`, `--request-id`, `--timeout`, `--wait` | Preview or import a Zotero 7 SQLite database or Zotero/Paperlib CSV library into Armari as a cancelable background job. |

### `index`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `index.rebuild` | `armari index rebuild` | `rebuild_index` | `write` | — | `--all-derived`, `--clear`, `--drop-derived`, `--exclude-venue`, `--offline`, `--request-id`, `--retry-failed`, `--semantic`, `--timeout`, `--wait`, `--workers` | Enqueue a full-text or all-derived index rebuild job idempotently. |

### `job`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `job.cancel` | `armari job cancel` | `cancel_job` | `write` | — | `--clear`, `--id`, `--request-id` | Cancel a queued/running job or return the current job when already terminal. |
| `job.get` | `armari job get` | `get_job` | `read` | — | `--id` | Get one background job by ID. |
| `job.list` | `armari job list` | `list_jobs` | `read` | — | `--arxiv`, `--citation-key`, `--cursor`, `--doi`, `--id`, `--kinds`, `--limit`, `--max-bytes`, `--paper`, `--selector`, `--sha256`, `--statuses` | List background pipeline jobs and caller-visible queue statistics with keyset pagination. |
| `job.pause` | `armari job pause` | — | `write` | — | `--clear`, `--request-id` | Pause background pipeline dispatch without aborting running leases. |
| `job.resume` | `armari job resume` | — | `write` | — | `--clear`, `--request-id` | Resume claiming queued background pipeline jobs. |
| `job.retry` | `armari job retry` | `retry_job` | `write` | — | `--clear`, `--id`, `--request-id`, `--status` | Retry a single failed/canceled/skipped job or batch-retry visible failed/skipped jobs. |
| `job.wait` | `armari job wait` | `wait_job` | `read` | — | `--all`, `--id`, `--ids`, `--paper`, `--timeout`, `--timeout-ms` | Wait until one or more background jobs reach a terminal state or timeout elapses. |

### `library`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `library.delete` | `armari library delete` | — | `write` | — | `--clear`, `--library-val`, `--purge-files`, `--request-id` | Unbind a library from this device and optionally delete its database and attachment files. |
| `library.list` | `armari library list` | — | `read` | — | — | List every library bound on this device with its attachment directory, availability, paper count and whether it is the current one. |
| `library.move` | `armari library move` | — | `write` | — | `--clear`, `--request-id`, `--switch-only`, `--target-dir` | Move or switch the managed attachment library directory cleanly under maintenance lock. |
| `library.rename` | `armari library rename` | — | `write` | — | `--clear`, `--library-val`, `--name`, `--request-id` | Rename a bound library on this device without moving its files. |
| `library.switch` | — | — | `write` | — | — | Retarget the desktop UI at another bound library without restarting. |

### `library-setting`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `library-setting.get` | `armari library-setting get` | — | `read` | HTTP | `--key` | Get per-library SQLite settings with filesystem path redaction when required. |
| `library-setting.set` | `armari library-setting set` | — | `write` | HTTP | `--clear`, `--key`, `--request-id`, `--value` | Persist a per-library SQLite setting cleanly. |

### `llm`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `llm.test` | `armari llm test` | — | `network` | HTTP | `--api`, `--base-url`, `--model`, `--preset`, `--provider` | Test LLM endpoint connectivity and credentials while respecting privacy settings and outbound approvals. |

### `locale`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `locale.get` | `armari locale get` | — | `read` | — | — | Get the configured UI language preference, resolved locale, and supported options. |
| `locale.set` | `armari locale set` | — | `write` | HTTP | `--clear`, `--request-id`, `--tag` | Set the UI language preference (en, zh-Hans, zh-Hant, ja, de, or system) and notify the desktop shell. |

### `mcp-client`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `mcp-client.list` | `armari mcp-client list` | — | `read` | HTTP | — | Return copyable MCP client configuration snippets for desktop tools. |

### `mcp-policy`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `mcp-policy.get` | `armari mcp-policy get` | — | `read` | HTTP | `--library-id` | Show a library's local MCP policy on this device: write tools, private-item visibility and allowed import directories. |
| `mcp-policy.set` | `armari mcp-policy set` | — | `write` | HTTP | `--add-import-dirs`, `--clear`, `--library-id`, `--private-visible`, `--remove-import-dirs`, `--request-id`, `--write-enabled` | Change a library's local MCP policy on this device: write tools, private-item visibility and allowed import directories. Never affects remote access. |

### `metadata`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `metadata.apply` | `armari metadata apply` | — | `write` | HTTP | `--abstract`, `--arxiv`, `--arxiv-id`, `--candidate-candidate-token`, `--candidate-doi`, `--candidate-field-sources`, `--candidate-source`, `--candidate-token`, `--citation-key`, `--clear`, `--creators`, `--date`, `--doi`, `--expected-revision`, `--field-sources`, `--id`, `--issue`, `--language`, `--open-access-evidence`, `--open-access-pdf-url`, `--pages`, `--pmid`, `--publisher`, `--query-kind`, `--request-id`, `--reset-external-fields`, `--selector`, `--sha256`, `--similarity`, `--source`, `--status`, `--title`, `--type`, `--url`, `--venue`, `--venue-short`, `--volume`, `--year` | Apply a selected metadata candidate while respecting 'user' locks, recording per-field provenance (B-03), and atomically committing chunks and jobs (E-05). |
| `metadata.candidates` | `armari metadata candidates` | — | `network` | — | `--arxiv-id`, `--doi`, `--query-title`, `--selector`, `--selector-arxiv`, `--selector-citation-key`, `--selector-doi`, `--selector-id`, `--selector-sha256`, `--timeout`, `--wait` | Query configured metadata sources for interactive candidate selection, gated on privacy rules and bound to paperRevision. |

### `model`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `model.cancel` | `armari model cancel` | — | `write` | HTTP | `--clear`, `--model` | Cancel an active built-in model download. |
| `model.download` | `armari model download` | — | `network` | HTTP | `--consent`, `--force`, `--model`, `--request-id` | Start an on-demand download of a pinned built-in model with explicit outbound consent. |
| `model.list` | `armari model list` | `list_models` | `read` | HTTP | — | List built-in embedding/reranker models with install status, sizes, download progress, and re-index status. |
| `model.reindex` | `armari model reindex` | — | `write` | HTTP | `--clear`, `--request-id` | Trigger non-blocking background re-indexing for the configured embedding profile via graceful reload. |
| `model.validate` | `armari model validate` | `validate_model` | `read` | HTTP | `--full`, `--model` | Verify installed built-in model weights against pinned SHA-256 checksums. |

### `note`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `note.create` | `armari note create` | `create_note` | `write` | MCP, HTTP | `--arxiv`, `--body-md`, `--citation-key`, `--clear`, `--doi`, `--id`, `--plan-token`, `--request-id`, `--selector`, `--sha256` | Create a Markdown note on a paper and update the paper search index in one transaction. |
| `note.delete` | `armari note delete` | — | `write` | HTTP | `--clear`, `--id`, `--plan-token`, `--request-id` | Delete a Markdown note and synchronize the paper search index in one transaction. |
| `note.from-attachment` | `armari note from-attachment` | — | `write` | HTTP | `--attachment-id`, `--clear`, `--plan-token`, `--request-id` | Import a Markdown attachment's text into a library note while preserving the attachment. |
| `note.get` | `armari note get` | — | `read` | — | `--id` | Get a single Markdown note by ID. |
| `note.list` | `armari note list` | `list_notes` | `read` | — | `--arxiv`, `--citation-key`, `--doi`, `--id`, `--selector`, `--sha256` | List Markdown notes for a visible paper ordered by creation time. |
| `note.update` | `armari note update` | — | `write` | HTTP | `--body-md`, `--clear`, `--expected-revision`, `--id`, `--request-id` | Update a Markdown note with optimistic revision locking and paper search index synchronization. |

### `notice`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `notice.get` | `armari notice get` | — | `read` | — | — | Get project license, corresponding source URL, and third-party notices. |

### `oauth-client`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `oauth-client.create` | `armari oauth-client create` | — | `write` | HTTP | `--clear`, `--client-id`, `--confidential`, `--name`, `--redirect-uris`, `--request-id`, `--scopes`, `--token-endpoint-auth-method` | Pre-register a local OAuth 2.1 client (public PKCE or confidential with one-time client secret). |
| `oauth-client.list` | `armari oauth-client list` | — | `read` | HTTP | `--include-revoked` | List pre-registered, CIMD, and DCR OAuth 2.1 clients without returning secret hashes. |
| `oauth-client.revoke` | `armari oauth-client revoke` | — | `write` | HTTP | `--clear`, `--client-id`, `--request-id` | Revoke an OAuth 2.1 client and all tokens issued to it. |

### `paper`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `paper.confirm` | `armari paper confirm` | — | `write` | HTTP | `--arxiv`, `--citation-key`, `--clear`, `--doi`, `--expected-revision`, `--id`, `--request-id`, `--selector`, `--sha256` | Mark a draft or needs_review paper as ok and generate a citation key if missing. |
| `paper.counts` | `armari paper counts` | — | `read` | — | `--recent-since` | Return SQLite bucket counts for visible library buckets. |
| `paper.create` | `armari paper create` | — | `write` | HTTP | `--abstract`, `--arxiv-id`, `--citation-key`, `--clear`, `--collections`, `--creators`, `--date`, `--doi`, `--extra`, `--flagged`, `--issue`, `--language`, `--pages`, `--plan-token`, `--pmid`, `--private`, `--publisher`, `--rating`, `--read-status`, `--request-id`, `--status`, `--tags`, `--title`, `--type`, `--url`, `--venue`, `--venue-short`, `--volume`, `--year` | Create a new paper entry, sync FTS/abstract chunks, and enqueue indexing inside one transaction. |
| `paper.delete` | `armari paper delete` | — | `write` | HTTP | `--all`, `--clear`, `--collection`, `--filter`, `--ids`, `--plan-token`, `--recursive`, `--request-id`, `--scope` | Soft-delete visible papers matching scope into trash. |
| `paper.download-pdf` | `armari paper download-pdf` | — | `network` | HTTP | `--arxiv`, `--citation-key`, `--doi`, `--id`, `--request-id`, `--selector`, `--sha256` | Enqueue an open-access PDF download job only when verified open-access evidence or an arXiv ID exists. |
| `paper.duplicates` | `armari paper duplicates` | — | `read` | — | `--arxiv-id`, `--doi`, `--selector`, `--selector-arxiv`, `--selector-citation-key`, `--selector-doi`, `--selector-id`, `--selector-sha256`, `--title`, `--year` | Find active visible candidate duplicate papers by DOI, arXiv ID, or normalized title and year. |
| `paper.get` | `armari paper get` | `get_paper` | `read` | — | `--arxiv`, `--citation-key`, `--doi`, `--id`, `--include-trash`, `--selector`, `--sha256` | Get full metadata, tags, collections, notes, and attachments for a single visible paper. |
| `paper.get-content` | `armari paper get-content` | `read_paper` | `read` | — | `--arxiv`, `--attachment-id`, `--citation-key`, `--cursor`, `--doi`, `--format`, `--id`, `--known`, `--limit`, `--max-bytes`, `--max-tokens`, `--node`, `--pages`, `--paper`, `--selector`, `--sha256`, `--table` | Read lossless text for a section node, 1-based page range, or Markdown/CSV table with stateless known:[hash] deduplication. |
| `paper.grep` | `armari paper grep` | `search_in_paper` | `read` | — | `--case-sensitive`, `--id`, `--ids`, `--include-references`, `--limit`, `--max-bytes`, `--papers`, `--pattern`, `--query` | Run linear-time Go RE2 regex or literal search inside 1 to 20 papers, returning matching lines with PDF locators. |
| `paper.list` | `armari paper list` | `list_papers` | `read` | — | `--added-since`, `--all`, `--collection`, `--cursor`, `--filter`, `--ids`, `--limit`, `--max-bytes`, `--only-deleted`, `--recursive`, `--scope`, `--smart-filter-id`, `--sort` | List visible papers with scope filtering, SQL visibility filtering, and keyset cursor pagination. |
| `paper.merge` | `armari paper merge` | — | `write` | HTTP | `--citation-key`, `--clear`, `--extraction-edit-resolutions`, `--keep-id`, `--plan-token`, `--request-id`, `--source-id`, `--status`, `--take-from-source` | Merge source paper into kept paper (attachments, annotations, notes, tags, collections, refs) atomically. |
| `paper.outline` | `armari paper outline` | `get_paper_outline` | `read` | — | `--arxiv`, `--attachment-id`, `--citation-key`, `--doi`, `--id`, `--max-bytes`, `--max-depth`, `--paper`, `--selector`, `--sha256` | Read a paper's uncompressed outline tree, table inventory, and printed page labels without decompressing full text. |
| `paper.purge` | `armari paper purge` | — | `write` | HTTP | `--arxiv`, `--citation-key`, `--clear`, `--doi`, `--empty-trash`, `--id`, `--plan-token`, `--request-id`, `--retention-days`, `--selector`, `--sha256` | Permanently purge trashed papers from SQLite and flush managed files under the purge lock. |
| `paper.refresh` | `armari paper refresh` | — | `write` | HTTP | `--all`, `--clear`, `--collection`, `--filter`, `--ids`, `--plan-token`, `--recursive`, `--request-id`, `--scope` | Enqueue metadata refresh scrape jobs for visible papers in scope after verifying privacy gates. |
| `paper.related` | `armari paper related` | `find_related` | `read` | — | `--arxiv`, `--citation-key`, `--doi`, `--id`, `--limit`, `--paper`, `--selector`, `--sha256` | Find papers related by paper-level vector similarity and citation links. |
| `paper.render` | `armari paper render` | `render_paper_page` | `read` | — | `--arxiv`, `--attachment-id`, `--citation-key`, `--doi`, `--id`, `--max-edge`, `--out`, `--page`, `--paper`, `--selector`, `--sha256`, `--x1`, `--x2`, `--y1`, `--y2` | Render a single PDF page (or top-left crop) to PNG via the dedicated interactive PDFium worker. |
| `paper.restore` | `armari paper restore` | — | `write` | HTTP | `--all`, `--arxiv`, `--citation-key`, `--clear`, `--collection`, `--doi`, `--filter`, `--id`, `--ids`, `--plan-token`, `--recursive`, `--request-id`, `--scope`, `--selector`, `--sha256` | Restore soft-deleted papers from trash while re-uniquifying citation keys and detecting duplicates. |
| `paper.search` | `armari paper search`, `armari search` | `search_papers` | `read` | — | `--all`, `--all-libraries`, `--collection`, `--cursor`, `--disable-keyword`, `--disable-semantic`, `--filter`, `--ids`, `--limit`, `--match-any`, `--max-bytes`, `--mode`, `--query`, `--recursive`, `--scope`, `--searches`, `--semantic`, `--smart-filter-id` | Search papers with two-stage L1+L2 hybrid retrieval, highlighted excerpts, or cross-paper RIT-RAG sub-forest (mode=forest). |
| `paper.update` | `armari paper update` | — | `write` | HTTP | `--abstract`, `--arxiv-id`, `--citation-key`, `--clear`, `--creators`, `--date`, `--doi`, `--expected-revision`, `--extra`, `--flagged`, `--issue`, `--language`, `--pages`, `--pmid`, `--private`, `--publisher`, `--rating`, `--read-status`, `--request-id`, `--selector`, `--selector-arxiv`, `--selector-citation-key`, `--selector-doi`, `--selector-id`, `--selector-sha256`, `--status`, `--title`, `--type`, `--url`, `--venue`, `--venue-short`, `--volume`, `--year` | Apply RFC 7396 merge-patch updates to a visible paper with optimistic concurrency and field-source locking. |

### `passkey`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `passkey.bootstrap` | `armari passkey bootstrap` | — | `write` | HTTP | `--clear`, `--label`, `--request-id`, `--ttl-seconds` | Generate a locally-issued one-time link for initial owner login and passkey enrollment. |
| `passkey.list` | `armari passkey list` | — | `read` | HTTP | `--include-revoked` | List enrolled owner WebAuthn passkey metadata. |
| `passkey.revoke` | `armari passkey revoke` | — | `write` | HTTP | `--clear`, `--passkey-id`, `--request-id` | Revoke an enrolled owner WebAuthn passkey. |

### `privacy`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `privacy.get` | `armari privacy get` | `get_privacy` | `read` | — | `--library-id` | Inspect current global and per-library network privacy mode and feature switches. |
| `privacy.set` | `armari privacy set` | — | `write` | HTTP | `--clear`, `--crossref-mailto`, `--default-network-mode`, `--download-pdf`, `--embedding`, `--expected-config-revision`, `--expected-policy-revision`, `--extract`, `--layout-parse`, `--library-id`, `--library-network-mode`, `--request-id`, `--scrape-identifier`, `--scrape-title`, `--update-check` | Update global or per-library network privacy mode and outbound feature switches. |

### `reference`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `reference.list` | `armari reference list` | `list_references` | `read` | — | `--arxiv`, `--citation-key`, `--cursor`, `--doi`, `--id`, `--limit`, `--max-bytes`, `--selector`, `--sha256` | List paginated parsed bibliography references for a visible paper, masking invisible matched papers. |
| `reference.rematch` | `armari reference rematch` | — | `write` | HTTP | `--clear`, `--plan-token`, `--request-id` | Queue a background rematch_refs job to re-evaluate matched_paper_id links across all stored references (B-10). |

### `scholar`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `scholar.search` | `armari scholar search` | — | `network` | HTTP | `--arxiv`, `--citation-key`, `--confirm`, `--doi`, `--id`, `--open-browser`, `--paper`, `--selector`, `--sha256`, `--title` | Prepare or open a user-confirmed Google Scholar browser search for a paper title with explicit privacy disclosure. |

### `scrape`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `scrape.apply` | `armari scrape apply` | `apply_metadata_patch` | `write` | — | `--abstract`, `--arxiv-id`, `--candidate-token`, `--clear`, `--creators`, `--date`, `--doi`, `--expected-revision`, `--field-sources`, `--issue`, `--language`, `--open-access-pdf-url`, `--overwrite-user`, `--pages`, `--paper`, `--pmid`, `--publisher`, `--request-id`, `--reset-external-fields`, `--selector`, `--selector-arxiv`, `--selector-citation-key`, `--selector-doi`, `--selector-id`, `--selector-sha256`, `--source`, `--status`, `--title`, `--type`, `--url`, `--venue`, `--venue-short`, `--volume`, `--year` | Apply scraped metadata fields to a visible paper while preserving user-edited fields by default. |
| `scrape.list` | `armari scrape list` | `list_scrape_sources` | `read` | — | — | List configured metadata scrapers and query capabilities. |
| `scrape.run` | `armari scrape run` | `run_scrape` | `write` | — | `--all`, `--clear`, `--collection`, `--expected-revision`, `--filter`, `--ids`, `--recursive`, `--request-id`, `--scope`, `--sources`, `--timeout`, `--wait` | Run metadata scraping across a scope of visible papers. |
| `scrape.search` | `armari scrape search` | `search_scrape_metadata` | `network` | — | `--arxiv-id`, `--authors`, `--clear`, `--doi`, `--paper`, `--selector`, `--selector-arxiv`, `--selector-citation-key`, `--selector-doi`, `--selector-id`, `--selector-sha256`, `--sources`, `--title`, `--year` | Query configured metadata scrapers for candidate matches without mutating the library. |
| `scrape.site` | `armari scrape site` | `scrape_site` | `network` | — | `--adapter`, `--arxiv`, `--citation-key`, `--doi`, `--id`, `--paper`, `--selector`, `--sha256`, `--url` | Scrape bibliographic meta tags from an article webpage URL subject to outbound approval gates. |

### `search`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `search.suggest` | `armari search suggest` | — | `read` | — | `--limit`, `--prefix` | Autocomplete search prefixes across visible tags, collections, and papers. |

### `secret`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `secret.delete` | `armari secret delete` | — | `write` | HTTP | `--clear`, `--request-id`, `--slot` | Delete a secret from a slot. |
| `secret.get` | `armari secret get` | — | `read` | HTTP | `--slot` | Check whether a single secret slot is configured without returning its value. |
| `secret.list` | `armari secret list` | — | `read` | HTTP | `--slots` | Inspect status of configured secret slots without returning plaintext values. |
| `secret.rotate` | `armari secret rotate` | — | `write` | HTTP | `--clear`, `--generate`, `--request-id`, `--slot`, `--value` | Rotate a secret slot with a supplied or generated token without echoing stored credentials. |
| `secret.set` | `armari secret set` | — | `write` | HTTP | `--clear`, `--request-id`, `--slot`, `--value` | Write a secret value to a slot in the OS keychain or configured secret store. |

### `service`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `service.list` | `armari service list` | `list_services` | `read` | — | — | List configured AI and document-parsing services without exposing credentials. |
| `service.probe` | `armari service probe` | `probe_services` | `network` | — | — | Probe live reachability of configured LLM, embedding, and parser endpoints. |

### `setting`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `setting.apply` | `armari setting apply` | — | `write` | HTTP | `--changes`, `--clear`, `--expected-revision`, `--request-id` | Atomically apply configuration changes to config.toml with per-key outcomes. |
| `setting.get` | `armari setting get` | — | `read` | HTTP | `--key` | Get one configuration key or the full sanitized configuration snapshot. |
| `setting.list` | `armari setting list` | — | `read` | HTTP | `--section` | List configuration keys, reload requirements, and sanitized values. |
| `setting.reload` | `armari setting reload` | — | `write` | HTTP | `--clear`, `--request-id` | Reload configuration from config.toml on disk. |

### `site`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `site.list` | `armari site list` | — | `read` | — | — | List data-driven per-site publisher and repository metadata adapters. |

### `skill`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `skill.install` | `armari skill install` | — | `write` | HTTP | `--clear`, `--project-dir`, `--request-id`, `--scope`, `--skills`, `--target-dir` | Explicitly install Armari's read-only Agent Skills for Claude Code without enabling write tools. |
| `skill.list` | `armari skill list` | — | `read` | HTTP | `--project-dir`, `--scope`, `--target-dir` | List Armari's built-in read-only Agent Skills and their Claude Code installation status. |
| `skill.uninstall` | `armari skill uninstall` | — | `write` | HTTP | `--clear`, `--project-dir`, `--request-id`, `--scope`, `--skills`, `--target-dir` | Explicitly uninstall Armari's read-only Agent Skills from Claude Code without altering MCP config. |

### `smart-filter`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `smart-filter.create` | `armari smart-filter create` | — | `write` | HTTP | `--clear`, `--name`, `--parent-id`, `--plan-token`, `--query`, `--request-id` | Validate a library query and save it as a smart filter. |
| `smart-filter.delete` | `armari smart-filter delete` | — | `write` | HTTP | `--clear`, `--id`, `--plan-token`, `--request-id` | Delete a saved smart filter by ID. |
| `smart-filter.get` | `armari smart-filter get` | — | `read` | — | `--id` | Get a saved smart filter by ID. |
| `smart-filter.list` | `armari smart-filter list` | — | `read` | — | — | List all saved smart filters ordered by name. |
| `smart-filter.move` | `armari smart-filter move` | — | `write` | HTTP | `--clear`, `--expected-revision`, `--id`, `--parent-id`, `--plan-token`, `--request-id` | Move a smart filter under another parent filter (or root), preventing cycles. |
| `smart-filter.update` | `armari smart-filter update` | — | `write` | HTTP | `--clear`, `--expected-revision`, `--id`, `--name`, `--parent-id`, `--query`, `--request-id` | Validate query syntax and update an existing smart filter. |

### `subscription`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `subscription.create` | `armari subscription create` | `create_subscription` | `write` | — | `--clear`, `--enabled`, `--expected-revision`, `--feed-url`, `--id`, `--interval-minutes`, `--kind`, `--name`, `--query`, `--request-id`, `--sources` | Create a saved-query or RSS/Atom feed subscription. |
| `subscription.delete` | `armari subscription delete` | `delete_subscription` | `write` | — | `--clear`, `--expected-revision`, `--id`, `--request-id` | Delete a subscription and its cached feed entries. |
| `subscription.get` | `armari subscription get` | `get_subscription` | `read` | — | `--id` | Get one subscription by ID with unread entry count. |
| `subscription.list` | `armari subscription list` | `list_subscriptions` | `read` | — | — | List configured saved-query and RSS/Atom feed subscriptions. |
| `subscription.refresh` | `armari subscription refresh` | `refresh_subscription` | `network` | — | `--id`, `--include-disabled`, `--request-id`, `--timeout`, `--wait` | Fetch latest items for one or all subscriptions. |
| `subscription.update` | `armari subscription update` | `update_subscription` | `write` | — | `--clear`, `--enabled`, `--expected-revision`, `--feed-url`, `--id`, `--interval-minutes`, `--name`, `--query`, `--request-id`, `--sources` | Update subscription settings such as name, query, feedUrl, enabled, or refresh interval. |

### `sync`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `sync.download` | `armari sync download` | — | `network` | HTTP | `--attachment-id`, `--collection-id`, `--recursive`, `--remote-id`, `--request-id` | Download one remote-only PDF attachment or all remote PDFs in a collection with SHA-256 verification. |
| `sync.get` | `armari sync get` | — | `read` | HTTP | `--conflict-limit`, `--include-conflicts`, `--probe-tools` | Inspect configured sync remotes, unresolved conflicts, storage footprint, and (when requested) git/git-lfs tooling. |
| `sync.run` | `armari sync run` | — | `network` | HTTP | `--remote-id`, `--request-id`, `--timeout`, `--wait` | Enqueue and run a remote library synchronization cycle via the resident scheduler. |

### `sync-conflict`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `sync-conflict.list` | `armari sync-conflict list` | — | `read` | HTTP | `--cursor`, `--include-resolved`, `--limit`, `--remote-id` | List sync conflicts recorded during three-way merges. |
| `sync-conflict.resolve` | `armari sync-conflict resolve` | — | `write` | HTTP | `--choice`, `--clear`, `--id`, `--request-id` | Resolve a sync conflict by keeping the winning value or restoring the discarded value. |

### `sync-remote`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `sync-remote.check` | `armari sync-remote check` | — | `network` | HTTP | `--hugging-face-repo`, `--hugging-face-user`, `--id`, `--token`, `--url` | Check repository public/private visibility on GitHub, Hugging Face, or self-hosted hosts. |
| `sync-remote.create` | `armari sync-remote create` | — | `write` | HTTP | `--allow-public-metadata-only`, `--auto-sync-interval-minutes`, `--branch`, `--clear`, `--committer-email`, `--committer-name`, `--confirmed-not-public`, `--convert-linked-to-managed`, `--enabled`, `--hugging-face-repo`, `--hugging-face-user`, `--include-private`, `--kind`, `--on-demand-pdf`, `--request-id`, `--token`, `--url`, `--username` | Add a Git (+ LFS, including Hugging Face datasets) or WebDAV sync remote. |
| `sync-remote.delete` | `armari sync-remote delete` | — | `write` | HTTP | `--clear`, `--id`, `--request-id` | Remove a configured sync remote and clear its stored access token. |
| `sync-remote.list` | `armari sync-remote list` | — | `read` | HTTP | — | List configured Git (+ LFS) and WebDAV sync remotes. |
| `sync-remote.update` | `armari sync-remote update` | — | `write` | HTTP | `--allow-public-metadata-only`, `--auto-sync-interval-minutes`, `--branch`, `--clear`, `--committer-email`, `--committer-name`, `--confirmed-not-public`, `--convert-linked-to-managed`, `--enabled`, `--expected-revision`, `--id`, `--include-private`, `--on-demand-pdf`, `--request-id`, `--token`, `--username` | Update mutable options or credentials for a configured sync remote. |

### `tag`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `tag.apply` | `armari tag apply`, `armari tag add`, `armari tag remove` | `apply_tags` | `write` | MCP, HTTP | `--add`, `--all`, `--clear`, `--collection`, `--filter`, `--ids`, `--plan-token`, `--recursive`, `--remove`, `--request-id`, `--scope` | Batch-add and batch-remove tags across papers matching scope. |
| `tag.create` | `armari tag create` | — | `write` | HTTP | `--clear`, `--color`, `--name`, `--plan-token`, `--request-id` | Create a new global tag definition. |
| `tag.delete` | `armari tag delete` | — | `write` | HTTP | `--clear`, `--id`, `--plan-token`, `--request-id` | Delete a global tag and update affected paper FTS entries atomically. |
| `tag.get` | `armari tag get` | — | `read` | — | `--id`, `--name` | Get a tag by ID or exact name with its visible active paper count. |
| `tag.list` | `armari tag list` | `list_tags` | `read` | — | — | List all tags ordered by name with visible active paper counts. |
| `tag.set` | `armari tag set` | — | `write` | HTTP | `--arxiv`, `--citation-key`, `--clear`, `--doi`, `--id`, `--plan-token`, `--request-id`, `--selector`, `--sha256`, `--tags` | Replace all tags on a single visible paper atomically. |
| `tag.update` | `armari tag update` | — | `write` | HTTP | `--clear`, `--color`, `--expected-revision`, `--id`, `--merge`, `--name`, `--request-id` | Rename or recolor a tag and sync affected paper FTS entries inside one transaction. |

### `token`

| Operation | CLI command | MCP tool | Effect | Local only | Flags | Description |
|---|---|---|---|---|---|---|
| `token.create` | `armari token create` | — | `write` | HTTP | `--clear`, `--label`, `--library-id`, `--request-id`, `--scopes`, `--tool-allowlist`, `--ttl-days` | Create a personal access token (armp_) bound to a library with fixed scopes and expiry. |
| `token.issue` | `armari token issue` | — | `write` | HTTP | `--clear`, `--label`, `--parent-token-id`, `--request-id`, `--scopes`, `--tool-allowlist`, `--ttl-seconds` | Derive a short-lived token bounded by an existing PAT's lifetime, scopes, and tool allowlist. |
| `token.list` | `armari token list` | — | `read` | HTTP | `--include-revoked`, `--library-id` | List stored remote token metadata without returning token values or hashes. |
| `token.revoke` | `armari token revoke` | — | `write` | HTTP | `--clear`, `--family-id`, `--reason`, `--request-id`, `--token-id` | Immediately revoke a remote token (and derived children) or an entire OAuth grant family. |

## Exit codes

Process exit codes mapped from `internal/platform/errs`.

| Exit code | HTTP status | Codes |
|---|---|---|
| `0` | `200` | `candidateCapReached`, `deprecated`, `indexBuilding`, `notProcessed`, `partialResults`, `semanticUnavailable`, `truncatedByBudget` |
| `1` | `500` | `internal` |
| `2` | `400` | `budgetTooSmall`, `invalidArgument`, `unsupported` |
| `3` | `401`, `403` | `confirmationRequired`, `forbidden`, `insufficientScope`, `policyDenied`, `unauthenticated` |
| `4` | `404` | `notFound` |
| `5` | `409`, `410` | `alreadyExists`, `ambiguousSelector`, `conflict`, `cursorExpired`, `planChanged`, `requestIdConflict`, `revisionConflict`, `schemaMismatch`, `staleCursor` |
| `6` | `429`, `503`, `504` | `busy`, `noExecutor`, `rateLimited`, `timeout`, `unavailable` |
| `7` | — | `job wait` / `--wait` finished with `failed` or `canceled` |
| `130` | `503` | `canceled` |

## Related pages

- [CLI reference](cli.md): global flags and command group overview.
- [CLI automation](../integrate/cli.md): scripting patterns and JSON I/O.
- [MCP integration](../integrate/mcp.md): stdio/HTTP clients and permission policies.
