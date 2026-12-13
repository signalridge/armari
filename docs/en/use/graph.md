# Citation graph

Explore local citation links extracted from parsed references and run budgeted 1-hop online expansions through OpenAlex or Semantic Scholar.

<img src="../../assets/screenshots/graph-dark.png#gh-dark-mode-only" alt="armari citation graph">
<img src="../../assets/screenshots/graph-light.png#gh-light-mode-only" alt="armari citation graph">

## Local graph vs. online expansion

- **Local read operations (`graph get`, `graph neighbors`, `graph paths`, `graph context`)**: strictly offline. They read parsed references (`refs`), in-library matches (`refs.matched_paper_id`), and previously cached external nodes (`graph_nodes`, `graph_edges`).
- **1-hop online expansion (`graph expand`)**: queries OpenAlex and/or Semantic Scholar for up to 20 non-private seed papers at a time within strict request, node, and edge budgets, caching results locally for 7 days.

Multi-hop traversal (`depth` 1 to 3 in `graph get`, `max-hops` 1 to 6 in `graph paths`) always runs locally against the SQLite graph tables and cached expansion edges.

## Reading and navigating the graph

Open the **Graph** view in the desktop or Web UI, choose seed papers (or a folder), and switch between **Map** (deterministic force-directed canvas) and **Node list**.

Keyboard shortcuts inside the Map canvas:

| Key | Action |
|---|---|
| `Arrow` keys | Move between connected papers |
| `PageUp` / `PageDown` | Cycle through all visible papers (including unconnected nodes) |
| `Enter` / `Space` | Select the focused paper |
| `o` | Open the paper in the reader or library detail view |
| `e` | Expand 1 hop online from the focused paper |
| `+` / `-` / `0` | Zoom in, zoom out, and fit to view |
| `Esc` | Clear selection |

CLI equivalents:

```sh
armari graph get --seeds '[{"id":"<paper-id>"}]' --depth 2 --direction both
armari graph paths --from '{"id":"<id1>"}' --to '{"id":"<id2>"}' --max-hops 4
armari graph context --id <id1> --peer '{"id":"<id2>"}' --direction outgoing
```

## Expanding 1 hop online

Online expansion requires:

1. Library network mode set to `identifiers_only` or `identifiers_and_title`.
2. Outbound approval granted for `purpose = "graph"` on `https://api.openalex.org` and/or `https://api.semanticscholar.org` (click **Approve** in the Graph expansion dialog, or use `armari approval grant --purpose graph --target-url https://api.openalex.org`).
3. Non-private seed papers that carry a DOI, arXiv ID, OpenAlex ID, or Semantic Scholar ID.

```sh
armari graph expand \
  --seeds '[{"doi":"10.1145/3442188.3445922"}]' \
  --direction both \
  --max-requests 4 --max-nodes 100 --max-edges 200 \
  --wait
```

Defaults and hard caps per expansion run:

- `--max-requests`: default `4`, max `50`.
- `--max-nodes`: default `100`, max `500`.
- `--max-edges`: default `200`, max `1000`.

If a run hits `--max-nodes` or `--max-edges`, armari keeps the fetched nodes and edges without writing the 7-day completion watermark so you can re-run or raise the budget later.

## Privacy and quota handling

- Only normalized identifiers (DOI, arXiv ID, OpenAlex ID, S2 ID) are sent upstream. Paper titles, notes, and full text never leave your device during graph expansion.
- Private papers are rejected before queuing and before every HTTP request. Any cached external node matching a private paper's identifiers is hidden from remote and MCP callers.
- You can configure optional `openalex_api_key` and `semanticscholar_api_key` slots under **Settings > Secrets** (or `armari secret set`) for higher upstream rate limits. When OpenAlex returns a `daily_budget` 429 limit, armari defers the job and retries automatically after the budget reset window (or sooner if you add an API key).
