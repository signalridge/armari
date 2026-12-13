# Storage and secrets

armari separates mutable application state (`dataDir`), user attachment files (`libraryDir`), configuration (`config.toml`), and credentials (`[secrets]`). Keeping these boundaries clear makes backups, multi-library setups, and headless deployments predictable.

## Data directory vs. library directory

- **`dataDir`**: Stores `device.db` (library registry, privacy rules, OAuth clients, tokens), `armari.db` (the default library SQLite database + FTS5 + int8 vectors), additional libraries under `libraries/<name>/armari.db`, downloaded `models/`, `sync/`, `logs/`, `backups/`, and the daemon Unix socket (`armari.sock`).
- **`libraryDir`**: Stores managed PDFs (`papers/<2-hex-shard>/<paper_id>/<filename>`) and extracted parse artifacts (`derived/<sha256>/<parser>-<version>-<config_hash>/`). Named libraries created via the CLI default to `<dataDir>/libraries/<name>/library/`.

Avoid putting `dataDir` or SQLite files inside cloud-synced folders (iCloud Drive, Dropbox, OneDrive) or on NFS/SMB network mounts. Concurrent SQLite WAL locking across synced or network filesystems risks database corruption; `armari doctor` flags cloud-synced paths and network mounts automatically.

To move your managed attachment directory cleanly while the daemon holds a maintenance lock:

```sh
armari library move --target-dir /Volumes/Research/armari-library
```

To create and target an additional library:

```sh
armari library init --library work --library-dir ~/work-papers
armari -L work paper counts
```

## Backups and restores

Because active libraries use SQLite WAL mode, never copy `armari.db` with `cp` while the app or daemon is running. Use the online backup command:

```sh
armari backup /path/to/backup-2026-12-13
```

Add `--include-linked` to copy linked (external) attachments alongside managed PDFs. To restore into a fresh empty data directory (while no daemon is running on it):

```sh
armari restore /path/to/backup-2026-12-13 /path/to/new-data-dir
```

## Secret storage backends

Secrets are never written into SQLite databases or plain `config.toml` fields. Every API key, HTTP bearer token, and sync credential sits behind one of four secret backends configured via `[secrets] backend` in `config.toml` (`ARMARI_SECRET_STORE=memory` is the sole environment override, reserved for tests and disposable sandboxes; all other `ARMARI_SECRET_STORE` values are ignored):

| Backend | Intended environment | Behavior |
|---|---|---|
| `keychain` | macOS / desktop Linux / Windows | Uses the OS Keychain, Secret Service, or Credential Manager |
| `headless_readonly` | Headless Linux, systemd, Docker | Reads `ARMARI_SECRET_<SLOT_UPPER>` environment variables or `$CREDENTIALS_DIRECTORY/<slot>` (read-only) |
| `plaintext_file` | Headless hosts without a secret daemon | Stores secrets JSON in `secrets.file_path` (parent dir `0700`, file `0600`) |
| `memory` | Tests and disposable sandboxes | Ephemeral in-process map; nothing persisted to disk |

Leave `backend = ""` for automatic selection (OS keychain on desktop, or read-only env/credentials when headless without a keychain). Manage mutable secret slots via CLI:

```sh
armari secret list
armari secret set --slot llm_api_key --value "sk-..."
armari secret rotate --slot mcp_http_token
armari secret delete --slot mineru_api_token
```

## Referencing secrets in `config.toml`

When configuring `[services.*]` or `[mcp].http_token` in `config.toml`, use a `SecretRef` table with exactly one source key (`command` refs are rejected):

```toml
[services.llm]
provider = "openai"
model = "gpt-4o-mini"
api_key = { env = "OPENAI_API_KEY" }

[services.embedding]
provider = "jina"
api_key = { store = "embedding_api_key" }

[mcp]
http_token = { file = "/run/secrets/armari_mcp_token" }
```

The standard secret slots are `embedding_api_key`, `llm_api_key`, `openai_api_key`, `anthropic_api_key`, `gemini_api_key`, `rerank_api_key`, `mcp_http_token`, `semanticscholar_api_key`, `openalex_api_key`, `pubmed_api_key`, `alphaxiv_api_key`, `mineru_api_token`, and `paddleocr_api_token`.

## Related pages

- [Environment reference](../reference/environment.md): `ARMARI_DATA_DIR`, `ARMARI_LIBRARY_DIR`, `ARMARI_SECRET_*`, and the test-only `ARMARI_SECRET_STORE=memory` override.
- [Files reference](../reference/files.md): exact on-disk layout of databases, PDFs, models, and backups.
