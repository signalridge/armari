# MCP integration

Connect AI coding assistants and desktop agents to your armari library over standard input/output (`stdio`) or Streamable HTTP.

<img src="../../assets/diagrams/mcp-sequence-dark.svg#gh-dark-mode-only" alt="armari MCP stdio sequence between MCP client, armari mcp thin client, resident daemon over Unix socket, and op.Registry">
<img src="../../assets/diagrams/mcp-sequence-light.svg#gh-light-mode-only" alt="armari MCP stdio sequence between MCP client, armari mcp thin client, resident daemon over Unix socket, and op.Registry">

## Stdio vs. Streamable HTTP

- **Stdio (`armari mcp`)**: The assistant spawns `armari mcp`, which connects over the local Unix socket to the running armari host (or auto-starts a windowless daemon if needed). No HTTP listener or bearer token is required. Use `--log-file` if you need diagnostic logs, since stdout carries the MCP protocol stream.
- **Streamable HTTP (`http://127.0.0.1:43115/mcp`)**: Useful for tools or scripts that connect to a running loopback daemon over HTTP. It binds to loopback (`127.0.0.1` or `::1`) and requires an `Authorization: Bearer` token stored in the `mcp_http_token` secret slot (or `ARMARI_SECRET_MCP_HTTP_TOKEN`).

To enable the local HTTP endpoint and store a token:

```sh
armari config set mcp.http_enabled=true
armari secret set --slot mcp_http_token --value "<your-token>"
armari daemon restart
```

Keep client configs clean by passing the token via an environment variable (`ARMARI_MCP_TOKEN`) rather than hardcoding secrets into project JSON files.

## Client configurations

### Claude Code

Add stdio access from the command line:

```sh
claude mcp add --transport stdio armari -- armari mcp
```

To target a specific data directory or named library:

```sh
claude mcp add --transport stdio armari -- armari mcp -L my-library
```

For Streamable HTTP, place `.mcp.json` in your project root:

```json
{
  "mcpServers": {
    "armari": {
      "type": "streamable-http",
      "url": "http://127.0.0.1:43115/mcp",
      "headers": {
        "Authorization": "Bearer ${ARMARI_MCP_TOKEN}"
      }
    }
  }
}
```

### Claude Desktop

Edit `~/Library/Application Support/Claude/claude_desktop_config.json` on macOS or `%APPDATA%\Claude\claude_desktop_config.json` on Windows:

```json
{
  "mcpServers": {
    "armari": {
      "command": "armari",
      "args": ["mcp"]
    }
  }
}
```

### OpenAI Codex

Add one of the following blocks to `~/.codex/config.toml`:

```toml
# Stdio (recommended on a local workstation)
[mcp_servers.armari]
command = "armari"
args = ["mcp"]
```

```toml
# Streamable HTTP
[mcp_servers.armari]
url = "http://127.0.0.1:43115/mcp"
bearer_token_env_var = "ARMARI_MCP_TOKEN"
```

### Cursor

Add `~/.cursor/mcp.json` (or `.cursor/mcp.json` inside a repository):

```json
{
  "mcpServers": {
    "armari": {
      "command": "armari",
      "args": ["mcp"]
    }
  }
}
```

For Streamable HTTP in Cursor, use `"url": "http://127.0.0.1:43115/mcp"` with `"Authorization": "Bearer ${env:ARMARI_MCP_TOKEN}"`.

## Reading papers with an agent

armari exposes a five-tool agentic RAG workflow so assistants read only the sections and pages they need rather than loading entire PDFs into context:

<img src="../../assets/diagrams/agent-read-loop-dark.svg#gh-dark-mode-only" alt="armari five-tool agentic reading loop: search_papers, get_paper_outline, read_paper with known hash dedupe, search_in_paper, and render_paper_page">
<img src="../../assets/diagrams/agent-read-loop-light.svg#gh-light-mode-only" alt="armari five-tool agentic reading loop: search_papers, get_paper_outline, read_paper with known hash dedupe, search_in_paper, and render_paper_page">

1. **`search_papers`**: Finds candidate papers and highlighted snippets (`mode: "papers"`), or returns a cross-paper sub-forest of up to 30 outline nodes (`mode: "forest"`, which requires the `armari:content` scope).
2. **`get_paper_outline`**: Inspects a paper's hierarchical outline tree, table inventory, and printed page labels without decompressing full text; each node and table carries an 8-character content `hash`.
3. **`read_paper`**: Reads a specific section `node`, 1-based `pages` range, or `table` (`markdown` or `csv`) within a token budget (`maxTokens`, default 4000, max 32000). Pass previously read hashes in `known` for stateless deduplication (`unchanged: true`).
4. **`search_in_paper`**: Runs linear-time Go RE2 regex or literal search across 1 to 20 candidate papers with line numbers and PDF locators.
5. **`render_paper_page`**: Renders a 1-based PDF page (or top-left `crop` rectangle) to PNG for inspecting figures, charts, or equations.

armari also bundles two read-only Claude Code skills (`armari-cited-answers` and `armari-folder-review`) that enforce citation keys, `armari://` links, and read-only tool boundaries:

```sh
# Install into ~/.claude/skills (default user scope)
armari skill install

# Or install into the current project (.claude/skills)
armari skill install --scope project --project-dir .
```

## Tool groups and permissions

All 38 read-only library tools are enabled by default. They cover search and reading (`search_papers`, `get_paper_outline`, `read_paper`, `search_in_paper`, `render_paper_page`, `find_related`, `get_paper`, `list_papers`, `list_notes`, `list_annotations`), citations (`format_citations`, `export_citations`, `check_citations`), and the graph (`get_graph`, `find_graph_paths`, `list_references`). See the generated [Operations reference](../reference/operations.md) for the complete MCP tool table.

Write, import, and outbound network tools are disabled by default. To enable write access on a specific library for local MCP clients, turn on two layers:

1. Enable write tools in the library policy (and optionally grant local import directories or private-item visibility):

```sh
armari mcp-policy get
armari mcp-policy set --write-enabled --add-import-dirs ~/Downloads/papers
```

2. Enable the individual tool in `config.toml` under `[mcp.tools]`:

```toml
[mcp.tools]
import_file = true
create_note = true
apply_tags = true
```

Local-only filesystem tools (`import_file`, `import_identifier`, `import_zotero`, `export_pdf_annotations`, `import_pdf_annotations`) and `add_to_collection` / `remove_from_collection` / `create_note` / `apply_tags` are restricted to local callers. Remote MCP sessions over `/mcp` on the headless server cannot invoke `localOnly` tools or read papers marked Private.

## Troubleshooting MCP connections

- **Client cannot find `armari`**: Provide the absolute binary path (for example `/opt/homebrew/bin/armari` or `~/.local/bin/armari`) in `command`, because GUI apps often omit shell `PATH` additions.
- **Port `43115` refuses connections**: Verify `mcp.http_enabled = true` in `config.toml`, restart the daemon (`armari daemon restart`), and check `armari daemon status --json`.
- **Write tool returns `policyDenied`**: Confirm both `armari mcp-policy set --write-enabled` on the target library and `<tool_name> = true` in `[mcp.tools]`.

## Related pages

- [CLI automation](cli.md): invoke the same operations directly from shell scripts.
- [Headless server](server.md): expose `/mcp` remotely with OAuth 2.1 or scoped personal access tokens.
- [Privacy](../configure/privacy.md): control what metadata MCP tools and remote sessions can access.
