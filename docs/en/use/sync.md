# Multi-device sync

Synchronize library metadata, notes, annotations, collections, tags, extraction edits, and managed PDFs across devices using Git (+ Git LFS) or WebDAV.

> **Opt-in preview feature:** Multi-device sync is gated behind the environment variable `ARMARI_FEATURE_REMOTE_SYNC=1` and is off by default. All 10 `sync*` operations return `policyDenied` when the flag is not set.

<img src="../../assets/diagrams/sync-flow-dark.svg#gh-dark-mode-only" alt="armari multi-device sync flow: pre-sync snapshot and Private redaction, Git/LFS or WebDAV exchange, 3-way merge, and crash-safe SQLite journal">
<img src="../../assets/diagrams/sync-flow-light.svg#gh-light-mode-only" alt="armari multi-device sync flow: pre-sync snapshot and Private redaction, Git/LFS or WebDAV exchange, 3-way merge, and crash-safe SQLite journal">

## Supported backends

| Backend (`--kind`) | Transport | Notes |
|---|---|---|
| `git` | External `git` and `git-lfs` CLIs | Isolated repo under `<dataDir>/sync/<remote_id>/git-repo/`; never initializes `.git` inside your attachment folder |
| `huggingface` | Git + Git LFS over Hugging Face dataset repos | Normalizes `--hugging-face-user` and `--hugging-face-repo`; checks repository visibility |
| `webdav` | Built-in Go HTTP client | Content-addressed objects (`objects/<sha[:2]>/<sha256>`) with `.armari-manifest.json` and restic-style lock leases; requires server `ETag` support and a pre-existing base folder |

Public Git and Hugging Face repositories refuse PDF uploads by default (`ErrPublicRepoPDFRefused`) unless you explicitly pass `--allow-public-metadata-only`.

## Setting up a sync remote

1. Launch armari (or `armari serve`) with `ARMARI_FEATURE_REMOTE_SYNC=1`.
2. For HTTPS Git, Hugging Face, or WebDAV remotes, set the library network mode to `identifiers_only` or higher and approve the remote URL for `purpose = "sync"` (`file://` Git remotes work while `offline` or `no_upstream`):

```sh
armari privacy set --library-network-mode identifiers_only
armari approval grant --purpose sync --target-url https://github.com/you/armari-library.git
```

3. Add the remote (access tokens are stored in the OS secret store, never in SQLite or `.git/config`):

```sh
armari sync-remote create \
  --kind git \
  --url https://github.com/you/armari-library.git \
  --branch main \
  --token "<pat>"
```

4. Run a sync cycle and wait for completion:

```sh
armari sync run --wait
```

Optional flags on `sync-remote create` / `update` include `--on-demand-pdf` (sync metadata only and fetch PDFs when requested with `armari sync download`), `--convert-linked-to-managed`, `--auto-sync-interval-minutes` (0 = manual, up to 43200), and `--include-private` (off by default).

## Three-way merge and conflicts

Before every sync, armari writes a safety snapshot (`pre-sync-*.db`, keeping the latest 3) under `<dataDir>/backups/`.

- **Single-value fields**: latest `updated_at` timestamp wins.
- **Tags, collections, creators, annotations, and extraction edits**: merged by set or key.
- **Concurrent note edits**: the newer note stays active, and the older text is saved as a new note titled `# Conflict copy (<device>)` so nothing is lost.
- **Attachment hash conflicts or duplicate citation keys**: both files are preserved (`-conflict-<sha8>` suffix with `role="other"`), and conflicts are logged in `sync_conflicts`.

List and resolve conflicts:

```sh
armari sync-conflict list
armari sync-conflict resolve --id <conflict-id> --choice kept   # or discarded
```

## Privacy and safety guarantees

- With `IncludePrivate = false` (default), papers marked Private are stripped from snapshots, Git trees, and WebDAV uploads.
- On WebDAV servers, self-signed TLS certificates are rejected, and any existing `linked` files on disk with a mismatched hash are backed up as `-conflict-<sha8>` rather than overwritten.
- Sync applies a crash-safe materialization journal in SQLite before copying or removing files in your library folder.
