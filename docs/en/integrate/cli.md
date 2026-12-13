# CLI automation

Every desktop action and MCP tool in armari runs through the same local host and operation registry, so shell scripts can automate imports, queries, citations, and backups with structured JSON output and deterministic exit codes.

## How the CLI connects

Most subcommands (`armari <noun> <verb>`) act as a thin client over a Unix domain socket in the data directory (or `--runtime-dir`).

- If the desktop app or `armari serve` is already running on that data directory, the CLI sends the request directly to it.
- If no daemon is running, most commands automatically start a windowless background daemon (`armari serve --auto`) that exits after an idle timeout.
- Read-only diagnostics (`armari doctor`, `armari healthcheck`) and `armari daemon status` inspect the environment without auto-starting a daemon.

## Scripting flags and JSON I/O

Place global flags anywhere on the command line:

| Flag | Purpose |
|---|---|
| `--json` | Emit compact JSON on stdout and keep diagnostics on stderr |
| `-q`, `--quiet` | Suppress non-essential diagnostic output |
| `--no-input` | Fail instead of prompting interactively |
| `-y`, `--yes` | Confirm destructive actions non-interactively |
| `--dry-run` | Validate arguments and print the planned operation without writing |
| `-L`, `--library <name>` | Target a named library instead of the default library |
| `--input <json\|@file\|->` | Pass a raw JSON payload, read from a file, or read from stdin |

Common queries and pagination work cleanly with `jq`:

```sh
# Search passages and print matched paper IDs and page numbers
armari passage search --query "kv cache quantization" --json \
  | jq -r '.data[] | "\(.paperId)\tp.\(.locator.page // "-")\t\(.text)"'

# List papers updated in a named library, 50 at a time
armari -L lab-reading paper list --filter 'year>=2024 tag:systems' --limit 50 --json

# Export BibTeX for a collection
armari citation export --format bibtex --collection col_01abc...
```

When you enqueue long-running work such as PDF parsing, embedding rebuilds, or remote sync, wait for completion cleanly:

```sh
job_id=$(armari import file --path /path/to/paper.pdf --json | jq -r '.queuedJobs[0].id // empty')
[ -n "$job_id" ] && armari job wait --id "$job_id"
```

## Exit codes

| Code | Meaning | Typical causes |
|---|---|---|
| `0` | Success (or non-fatal warning) | Operation completed; `doctor` warnings still return `0` |
| `1` | Internal or unexpected failure | I/O failure, unexpected panic recovery, `healthcheck` unhealthy |
| `2` | Invalid input or unsupported action | Bad flag, invalid JSON payload, missing required argument |
| `3` | Permission or policy denial | Privacy gate blocked outbound call, missing scope, write policy disabled |
| `4` | Not found | Unknown paper, collection, citation key, job, or `config.toml` path |
| `5` | Conflict or stale revision | Revision mismatch, duplicate item, ambiguous selector, expired cursor |
| `6` | Temporarily unavailable | Daemon busy, no executor registered, upstream rate limit, timeout |
| `7` | Background job did not succeed | `armari job wait` (or `--wait`) finished with `failed` or `canceled` |
| `130` | Interrupted | Received `SIGINT` |

## Shell completion

Generate completion scripts for your shell:

```sh
# Zsh
armari completion zsh > "${fpath[1]}/_armari"

# Bash
armari completion bash > ~/.local/share/bash-completion/completions/armari

# Fish
armari completion fish > ~/.config/fish/completions/armari.fish
```

## Health checks and backups

Before running automated nightly jobs, verify local environment health and create consistent snapshots:

```sh
armari doctor --json
armari backup /var/backups/armari-$(date +%F)
```

`armari backup` locks the database through the resident daemon and copies `armari.db`, managed PDFs, and derived artifacts into a new non-existent destination directory. Add `--include-linked` to copy externally linked files as well.

## Related pages

- [CLI reference](../reference/cli.md): command families and global flags.
- [Headless server](server.md): run `armari serve` continuously with systemd or Docker.
- [Storage and secrets](../configure/storage-and-secrets.md): customize `--data`, `--library-dir`, and secret backends.
