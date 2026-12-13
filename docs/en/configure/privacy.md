# Privacy and network modes

armari starts in `offline` mode and enforces outbound rules centrally before any HTTP client dials a remote host.

<img src="../../assets/diagrams/privacy-modes-dark.svg#gh-dark-mode-only" alt="armari outbound privacy gate">
<img src="../../assets/diagrams/privacy-modes-light.svg#gh-light-mode-only" alt="armari outbound privacy gate">

## Network modes

Every outbound request passes through a four-level policy check:

| Mode | Loopback services (`127.0.0.1` / `localhost`) | Public metadata APIs (DOIs, arXiv, OpenAlex, OA PDFs) | Remote AI / cloud parsers / title search |
|---|---|---|---|
| `offline` | Blocked (except local `file://` sync remotes) | Blocked | Blocked |
| `no_upstream` | Allowed | Blocked | Blocked |
| `identifiers_only` | Allowed | DOI / arXiv ID lookups and OA PDF downloads allowed | Blocked |
| `identifiers_and_title` | Allowed | All metadata & title lookups allowed | Allowed when enabled by feature switches |

Note that `127.0.0.1`, `::1`, and `localhost` endpoints (such as a local Ollama, GROBID, Docling, or MinerU container) remain permitted under `no_upstream`, while `offline` blocks even loopback network calls.

## Outbound feature switches

In addition to the coarse network mode, seven fine-grained boolean toggles under `[privacy]` in `config.toml` gate individual capabilities (all default to `true`, so turning on a network mode enables only the switches you leave enabled):

- `scrape_identifier`: look up metadata by DOI or arXiv ID.
- `scrape_title`: query Crossref, DBLP, OpenAlex, and similar sources by title and authors.
- `download_pdf`: download open-access PDFs for papers with verified OA evidence or arXiv IDs.
- `layout_parse`: send non-Private PDFs to configured external layout parsers.
- `embedding`: send non-Private text to configured external embedding providers.
- `extract`: send non-Private text to configured external LLMs.
- `update_check`: check for application updates against `runtime.source_url`.

Set `crossref_mailto` to an address of your choice if you want polite-pool Crossref headers sent on metadata queries.

## Per-library overrides

You can keep sensitive libraries strictly `offline` while allowing identifier lookups in a general reading library:

```sh
# Global default
armari privacy set --default-network-mode no_upstream

# Override for a single named library
armari -L lab-reading privacy set --library-network-mode identifiers_only
```

Inspect active global and per-library settings at any time:

```sh
armari privacy get --json
```

## Private items and domain approvals

Papers marked **Private** receive strict local-only treatment regardless of network mode:

- Never queried on external title, identifier, or citation graph endpoints.
- Never sent to external non-loopback parsers, embedders, or LLMs.
- Excluded from default `sync` snapshots (unless `--include-private` is explicitly set) and hidden from remote MCP callers (local MCP callers require `mcp-policy set --private-visible`).

Sensitive outbound actions such as sync remotes and custom site scraping also require an explicit domain/URL approval stored in `device.db`. Manage approvals with:

```sh
armari approval list
armari approval grant --purpose sync --target-url https://github.com/you/armari-library.git
armari approval revoke --approval-id <approval-id>
```

## Related pages

- [Services](services.md): configure loopback vs. cloud parsers and AI providers.
- [MCP integration](../integrate/mcp.md): configure per-library MCP write and Private visibility policies.
- [Multi-device sync](../use/sync.md): how Private items and remote approvals interact with sync.
