# CLI reference

The `armari` binary serves both interactive terminal usage and automated scripts. Run `armari <command> --help` (or `armari <noun> <verb> --help`) for exact flags on any operation.

## Global flags

All subcommands accept these global flags anywhere on the command line:

| Flag | Default | Description |
|---|---|---|
| `-L`, `--library <name>` | default library | Target a named library instead of the default one |
| `--library-dir <path>` | per-library | Override the attachment library directory |
| `--config <path>` | OS config path | Override `config.toml` path (fails if missing when passed explicitly) |
| `--data <path>` | OS data dir | Override the application data directory (`dataDir`) |
| `--runtime-dir <path>` | same as `--data` | Override the directory holding daemon sockets and locks |
| `--json` | `false` | Emit compact JSON on stdout |
| `-q`, `--quiet` | `false` | Suppress non-essential diagnostic output on stderr |
| `--no-input` | `false` | Fail rather than prompt interactively |
| `-y`, `--yes` | `false` | Confirm destructive actions non-interactively |
| `--dry-run` | `false` | Preview validation and planned writes without mutating state |
| `-v`, `--version` | — | Print build version and exit |
| `-h`, `--help` | — | Show help for any command |

## Standalone commands

| Command | Summary |
|---|---|
| `armari serve` | Run the headless resident daemon (`--auto`, `--version`, `--idle-timeout`, `--drain-linger`, `--standby-interval`, `--http-listen`, `--remote-listen`, `--allow-network-fs`) |
| `armari mcp` | Run the stdio MCP thin client forwarding to the resident daemon (`--log-file`) |
| `armari daemon {start,stop,restart,status}` | Manage the background windowless daemon |
| `armari healthcheck` | Probe whether the resident daemon is ready without auto-starting it |
| `armari doctor` | Inspect local config, databases, secret store, cloud-sync warnings, and library bindings |
| `armari config {list,get,set,unset}` | Read or atomically update `config.toml` via the resident daemon |
| `armari embed {profiles,status,fetch,import,verify}` | Manage pinned SHA-256 built-in embedding and reranker models |
| `armari library {init,list,move,rename,delete,sync-organized}` | Initialize, list, rename, delete, or relocate libraries; reconcile an organized folder tree from CSV |
| `armari backup [<dest-dir>]` | Create a consistent online backup of SQLite databases and files (`--include-linked`) |
| `armari restore <backup-dir> <new-data-dir>` | Restore a backup archive into a new empty data directory |
| `armari eval {search,metadata}` | Run built-in retrieval quality and metadata accuracy benchmarks |
| `armari completion {bash,zsh,fish,powershell}` | Print shell completion scripts |

## Operation command groups (`armari <noun> <verb>`)

| Area | Command groups |
|---|---|
| Library & files | `paper`, `attachment`, `import`, `metadata`, `scrape`, `note`, `annotation`, `annotation-template`, `collection`, `collection-bib`, `tag`, `smart-filter`, `library-setting` |
| Reading, search & citations | `search`, `index`, `citation`, `citation-style`, `citation-template`, `reference`, `graph`, `comparison`, `extraction`, `extraction-schema`, `extraction-edit`, `llm`, `model` |
| Discovery, feeds & sync | `discover`, `discover-auth`, `feed`, `scholar`, `site`, `subscription`, `sync`, `sync-conflict`, `sync-remote` |
| Privacy, MCP & auth | `app`, `approval`, `audit`, `job`, `locale`, `mcp-client`, `mcp-policy`, `notice`, `oauth-client`, `passkey`, `privacy`, `secret`, `service`, `setting`, `skill`, `token` |

## Exit codes

| Code | Condition |
|---|---|
| `0` | Success (includes `doctor` warnings) |
| `1` | Internal error, I/O error, or unhealthy `healthcheck` |
| `2` | Invalid argument, unsupported operation, or malformed payload |
| `3` | Permission, scope, authentication, or privacy policy denial |
| `4` | Resource not found |
| `5` | Conflict, duplicate, stale cursor, or schema mismatch |
| `6` | Unavailable daemon, timeout, or upstream rate limit |
| `7` | `job wait` or `--wait` finished with `failed` or `canceled` |
| `130` | Canceled via `SIGINT` |

## Related pages

- [Operations & CLI reference](operations.md): generated table of every operation, MCP tool, flag, and exit code.
- [CLI automation](../integrate/cli.md): scripting patterns, `jq` pipelines, and background job waiting.
- [Environment reference](environment.md): environment variables that override CLI flags or defaults.
