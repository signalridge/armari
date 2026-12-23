# Online discovery and subscriptions

Search external academic databases directly from armari, save searches or RSS/Atom feeds as subscriptions, and triage incoming papers into your library.

## Online discovery (`discover`)

Open **Discover** in the sidebar (or run `armari discover search`) to query up to ten external sources in parallel, deduplicate results across sources, and see which papers are already in your library.

| Source ID | Source | Default on | Notes |
|---|---|---|---|
| `arxiv` | arXiv Atom API | Yes | Preprints and open-access PDFs |
| `openalex` | OpenAlex `/works` | Yes | Optional `openalex_api_key` slot |
| `crossref` | Crossref `/works` | Yes | Optional polite-pool `crossref_mailto` |
| `openreview` | OpenReview API v2 | Yes | Conference submissions and PDFs |
| `semanticscholar` | Semantic Scholar Graph API | With key | Enabled by default when `semanticscholar_api_key` is set |
| `europepmc` | Europe PMC | No | Biomedical and life sciences |
| `pubmed` | NCBI PubMed E-utilities | No | Optional `pubmed_api_key` slot (3 req/s rate limit) |
| `dblp` | DBLP publication search | No | Off by default due to upstream anti-bot challenges |
| `lacuna` | Lacuna Research (remote MCP) | No | Read-only MCP tool `search_lacuna` |
| `alphaxiv` | alphaXiv (remote MCP) | No | Requires your own alphaXiv account (OAuth or `alphaxiv_api_key`) |

In the UI, each checked source streams results into the list as it responds, and **Stop** cancels in-flight source queries. Deduplication merges results by DOI, arXiv ID, or normalized title and year, and flags items matching your local library (`InLibrary` or possible title match).

```sh
armari discover search --keywords "speculative decoding" --year-from 2023 --sources arxiv,openalex
```

### Privacy requirements for discovery

- `offline` and `no_upstream` modes block all discovery requests.
- `identifiers_only` permits only pure DOI or arXiv ID queries (`privacy.scrape_identifier`), blocking keyword, title, and author searches.
- `identifiers_and_title` permits keyword, author, and year searches. Each external source host also requires per-library outbound approval (`purpose = "discover"`).

### Connecting alphaXiv

To search `alphaxiv`, connect your account in **Discover** (via browser OAuth or by saving an API key) or run:

```sh
armari discover-auth begin --source alphaxiv
armari discover-auth wait --flow-id <flow-id>
```

Because every alphaXiv search consumes your account assistant quota, `alphaxiv` cannot be used in automated subscriptions.

## Subscriptions and feed triage

Turn any discovery query into a recurring subscription from **Discover > Save as Subscription**, or subscribe to any RSS 2.0 / Atom 1.0 feed URL (for example an arXiv category feed or journal TOC):

```sh
armari subscription create --kind rss --name "cs.CL" --feed-url "https://rss.arxiv.org/rss/cs.CL" --interval-minutes 1440
armari subscription create --kind query --name "KV cache" --query "kv cache" --sources arxiv,openalex
```

- RSS feeds use conditional HTTP GET (`ETag` and `Last-Modified`) and require outbound approval for `purpose = "feed"`.
- New items land in the feed triage inbox (`armari feed list`) without cluttering your main library until you click **Add to Library** (`armari feed add --entry-id <entry-id>`).
- An entry is marked as read after it has been open for two seconds. It stays in the list while you read it, even when only unread entries are shown.
- Background scheduling checks due subscriptions based on `interval_minutes` (default `1440`, once per day) and updates `last_attempted_at` with backoff on upstream errors.
