# Troubleshooting

Diagnose startup failures, database locks, configuration errors, missing embedding models, and PDF rendering issues.

## Start with armari doctor

Run `armari doctor` from a terminal. It checks `config.toml`, the secret backend, the data directory filesystem, database files, daemon status, library bindings, and configured AI/embedding models without starting the daemon or unlocking the OS keychain.

```sh
armari doctor
armari doctor --json
```

| Check | Status | Meaning |
|---|---|---|
| `config` | `warn` or `fail` | Invalid TOML syntax, security section errors, unknown keys, or a `config_version` newer than this build |
| `secrets` | `fail` | Missing or overly broad permissions on `plaintext_file` (must be `0700` dir / `0600` file) |
| `data_dir` | `fail` | Data directory missing, unreadable, or placed on a network filesystem (NFS/SMB/CIFS/9p/sshfs) |
| `databases` | `warn` or `fail` | `armari.db` or `device.db` missing or empty (`armari library init` needed) |
| `daemon` | `warn` or `fail` | Resident daemon stopped, or running while `/readyz` reports not ready |
| `library_open` | `fail` | Database `library_uuid` does not match its binding in `device.db` |
| `library_cloud_sync` | `warn` | Attachment directory sits inside iCloud Drive or OneDrive |
| `embedding` / `ai_*` | `warn` or `fail` | Built-in model not downloaded yet, checksum mismatch, or non-loopback AI URL without `https://` |

## Installation and startup

### macOS says armari is damaged or from an unidentified developer

Manually downloaded zips are ad-hoc signed and not notarized. Clear the quarantine flag:

```sh
xattr -dr com.apple.quarantine /Applications/armari.app
```

Or open **System Settings > Privacy & Security** and click **Open Anyway**.

### Blank or broken desktop layout on older macOS

armari requires macOS 13 Ventura or newer with Safari/WebKit 16.2 or newer. Earlier macOS versions lack CSS `:has`, `@container`, and `color-mix` support.

### Schema mismatch on startup (`schemaMismatch`)

armari refuses to open a database whose `schema_version` is newer than this build (upgrade armari), or one with no or an unrecognized schema fingerprint (for example pre-release test databases). Older compatible databases are migrated forward automatically after writing a `*.pre-v<N>-to-v<M>.bak` backup next to the database file.

### After upgrading

When upgrading across a schema change (such as the v0.2 paper-level index migration), armari writes a pre-migration backup (`armari.db.pre-v*-to-v*.bak`), drops old derived tables, and rebuilds full-text and paper-level embeddings in the background. While rebuilding, searches may show `indexBuilding` or `semanticUnavailable` warnings and clear automatically once complete. For large libraries, stop the daemon and run a parallel offline rebuild:

```sh
armari daemon stop
armari index rebuild --offline --workers 4
```

### Network filesystem error on data directory

armari blocks SQLite data directories on NFS, SMB, CIFS, 9p, Ceph, AFS, and sshfs mounts. Move the data directory to local disk using `--data` or `ARMARI_DATA_DIR`, while keeping your PDF attachment folder (`--library-dir`) on shared storage if needed. To override the check at your own risk, pass `--allow-network-fs` to `armari library init`, `armari serve`, or `armari doctor`.

## Configuration and daemon

### config.toml warnings or disabled sections

- **Syntax error or invalid `config_version`**: armari falls back to built-in defaults (all security capabilities disabled) and leaves the file untouched on disk. Fix the syntax error and run `armari setting reload` (or restart).
- **Security section error** (`privacy`, `secrets`, `mcp.tools`, `mcp.http_*`, `remote`): only that capability is turned off until the invalid key or value is fixed.
- **Newer `config_version`**: armari loads known fields read-only and refuses all config writes so it never strips newer settings.

### Daemon will not respond or restart

Check whether the daemon is running and inspect logs under `<dataDir>/logs/`:

```sh
armari daemon status --json
armari daemon restart
```

Note that `armari daemon stop` and `armari daemon restart` are rejected while the desktop app holds the daemon socket; quit the desktop app from the menu bar or `Cmd+Q` instead.

## Search, models, and reader

### Semantic search falls back to keyword-only (`semanticUnavailable`)

Semantic retrieval requires an active embedding model. With the default `builtin` `fast` profile, download the model files once when online (or import them offline):

```sh
armari embed status
armari embed fetch fast
```

If an integrity check fails (`verified: false`), re-verify or re-download:

```sh
armari embed verify --full
```

### Missing CJK glyphs in the PDF reader

When a PDF uses non-embedded CJK fonts, the reader fetches matching system fallback fonts from your OS font directories. If a warning banner lists missing charsets (for example `shiftjis` or `gb2312`), install a matching CJK system font (such as `fonts-noto-cjk` on Linux) and reopen the document.

## Logs and reporting a bug

Rotating daemon, MCP, and parser logs live under `<dataDir>/logs/` (see [Files and directories](../reference/files.md)). To capture verbose diagnostics temporarily:

```sh
armari config set logging.level=debug
```

Keep `logging.include_content = false` (the default) when sharing logs so abstracts, notes, and PDF text remain omitted. When opening an issue on [GitHub Issues](https://github.com/signalridge/armari/issues), attach the redacted output of `armari doctor --json` together with the relevant log snippet and your OS version.
