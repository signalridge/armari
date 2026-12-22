# Files and directories

armari separates configuration, SQLite application state, and user attachment files into distinct directories.

<img src="../../assets/diagrams/data-layout-dark.svg#gh-dark-mode-only" alt="armari directory layout separating config.toml, dataDir SQLite and runtime files, and libraryDir papers and derived cache">
<img src="../../assets/diagrams/data-layout-light.svg#gh-light-mode-only" alt="armari directory layout separating config.toml, dataDir SQLite and runtime files, and libraryDir papers and derived cache">

## Default paths by operating system

| Artifact | macOS | Linux | Windows |
|---|---|---|---|
| `config.toml` | `~/.config/armari/config.toml` | `${XDG_CONFIG_HOME:-~/.config}/armari/config.toml` | `%APPDATA%\armari\config.toml` |
| `dataDir` | `~/Library/Application Support/armari` | `${XDG_DATA_HOME:-~/.local/share}/armari` | `%APPDATA%\armari` |
| Default `libraryDir` | `~/armari` | `~/armari` | `%USERPROFILE%\armari` |

Additional named libraries created via `armari library init --library <name>` default their attachment directory to `<dataDir>/libraries/<name>/library/` unless `--library-dir` specifies another location.

## Inside `dataDir`

```text
dataDir/
├── device.db                 # Device-wide libraries registry, OAuth clients, tokens, approvals
├── armari.db                 # Default library SQLite database (+ -wal, -shm)
├── armari.db.pre-v1-to-v2.bak  # Automatic pre-migration backup (pruned after 7 days)
├── libraries/
│   └── <name>/
│       ├── armari.db         # Named library SQLite database
│       └── library/          # Default attachment root for this named library
├── models/                   # SHA-256 verified built-in embedding & reranker weights
├── sync/
│   └── <remote_id>/          # Isolated Git / LFS working repo or WebDAV sync cache
├── parse-services/           # Service probe cache and temporary parser artifacts
├── backups/                  # Pre-sync safety snapshots (pre-sync-*.db)
├── logs/                     # Rotating daemon, MCP, and parser logs
├── daemon.sock               # Resident daemon Unix domain socket (or in --runtime-dir)
├── daemon.json               # Running daemon discovery record (pid, version, socket)
└── armari.lock               # Single-instance lock file
```

Never copy active SQLite files directly while the desktop app or `armari serve` is running. Use `armari backup <dest-dir>` instead so SQLite WAL state and managed attachments stay consistent.

## Inside `libraryDir`

```text
libraryDir/
├── papers/
│   └── <2-hex-shard>/
│       └── <paper_id>/
│           └── <filename>.pdf
└── derived/
    └── <sha256>/
        └── <parser>-<version>-<config_hash>/
            ├── doc.json      # Canonical extracted sections, paragraphs, and bbox locators
            └── raw.*         # Raw parser output (for example TEI XML or Markdown)
```

- **Managed vs. linked files**: Importing with copy mode places PDFs under `papers/<2-hex-shard>/<paper_id>/`. Linked files stay at their original path on disk and are only hashed and parsed into `derived/`.
- **Derived artifact cache**: Parsed document artifacts are keyed by file SHA-256, parser name, parser version, and active config hash. Re-indexing or changing embedding models reuses cached parse artifacts without re-running PDF layout parsing.
- **Sync conflict files**: When two devices edit different files under the same citation key or path during `sync`, both copies are kept alongside a `-conflict-<sha8>` suffix so no attachment is overwritten.

## Related pages

- [Storage and secrets](../configure/storage-and-secrets.md): moving attachment folders, backups, and secret stores.
- [Settings](../configure/settings.md): `config.toml` section and key reference.
- [CLI reference](cli.md): global `--config`, `--data`, `--library-dir`, and `--runtime-dir` flags.
