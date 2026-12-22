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
# Search papers and print matched paper IDs, snippet pages, and titles
armari paper search --query "kv cache quantization" --json \
  | jq -r '.data[] | "\(.paperId)\tp.\(.snippets[0].locator.page // "-")\t\(.title)"'

# List papers updated in a named library, 50 at a time
armari -L lab-reading paper list --filter 'year:>=2024 tag:systems' --limit 50 --json

# Export BibTeX for a collection
armari citation export --format bibtex --collection col_01abc...
```

When you enqueue long-running work such as PDF parsing, embedding rebuilds, or remote sync, wait for completion cleanly:

```sh
job_id=$(armari import file --path /path/to/paper.pdf --json | jq -r '.queuedJobs[0].id // empty')
[ -n "$job_id" ] && armari job wait --id "$job_id"
```

## Exit codes

Process exit codes (`0`–`7` and `130`) map deterministically from `internal/platform/errs`. See [CLI reference](../reference/cli.md#exit-codes) and the generated [Operations reference](../reference/operations.md#exit-codes) for the full code mapping.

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
