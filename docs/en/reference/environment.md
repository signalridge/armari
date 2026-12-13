# Environment variables

CLI flags take precedence over environment variables, which take precedence over platform defaults and `config.toml` fallbacks.

## Paths and storage

| Variable | Effect | Equivalent CLI flag |
|---|---|---|
| `ARMARI_CONFIG` | Path to `config.toml` | `--config` |
| `ARMARI_DATA_DIR` | Application state directory (`device.db`, `armari.db`, logs, models) | `--data` |
| `ARMARI_LIBRARY_DIR` | Managed attachment directory (`papers/`, `derived/`) | `--library-dir` |
| `ARMARI_MODELS_DIR` | Override model directory for retrieval evaluation suites | — |
| `ARMARI_PDFIUM_CACHE_DIR` | Directory where the PDFium WASM cache is stored | — |

To override the daemon runtime socket/lock directory, pass `--runtime-dir` on the CLI (it defaults to `dataDir`). On Linux, armari honors `XDG_CONFIG_HOME` (for `config.toml`) and `XDG_DATA_HOME` (for `dataDir`). On macOS, `config.toml` always defaults to `~/.config/armari/config.toml` and `dataDir` defaults to `~/Library/Application Support/armari`, ignoring `XDG_*` unless an explicit `ARMARI_*` override is set. On Windows, `APPDATA` sets the base config and data directory.

## Daemon and runtime behavior

| Variable | Values | Effect |
|---|---|---|
| `ARMARI_SERVE_LISTEN` | `host:port` | Override the remote HTTP listen address for the current `armari serve` run without writing `config.toml` |
| `ARMARI_DRAIN` | integer seconds or Go duration (e.g. `10s`) | Graceful drain timeout before closing HTTP connections on shutdown (default `7s`) |
| `ARMARI_FEATURE_REMOTE_SYNC` | `1` or `true` | Enable the opt-in multi-device `sync` preview commands and UI |

## Secrets and client integration

| Variable | Backend / consumer | Effect |
|---|---|---|
| `ARMARI_SECRET_STORE` | Secret store router | Set to `memory` for tests/disposable sandboxes (all other values are ignored; configure `[secrets] backend` in `config.toml`) |
| `ARMARI_SECRET_<SLOT_UPPER>` | `headless_readonly` backend | Provide a read-only secret value without touching the keychain |
| `CREDENTIALS_DIRECTORY` | systemd `LoadCredential=` | Directory scanned by `headless_readonly` for `<slot>` credential files |
| `ARMARI_MCP_TOKEN` | MCP client configs | Referenced by generated HTTP snippets (`Authorization: Bearer ${ARMARI_MCP_TOKEN}`) |

Supported `ARMARI_SECRET_<SLOT_UPPER>` variable names:

- `ARMARI_SECRET_EMBEDDING_API_KEY`
- `ARMARI_SECRET_LLM_API_KEY`
- `ARMARI_SECRET_OPENAI_API_KEY`
- `ARMARI_SECRET_ANTHROPIC_API_KEY`
- `ARMARI_SECRET_GEMINI_API_KEY`
- `ARMARI_SECRET_RERANK_API_KEY`
- `ARMARI_SECRET_MCP_HTTP_TOKEN`
- `ARMARI_SECRET_SEMANTICSCHOLAR_API_KEY`
- `ARMARI_SECRET_OPENALEX_API_KEY`
- `ARMARI_SECRET_PUBMED_API_KEY`
- `ARMARI_SECRET_ALPHAXIV_API_KEY`
- `ARMARI_SECRET_MINERU_API_TOKEN`
- `ARMARI_SECRET_PADDLEOCR_API_TOKEN`

To reference arbitrary environment variable names (such as `OPENAI_API_KEY`) inside `config.toml`, use a `SecretRef` entry like `api_key = { env = "OPENAI_API_KEY" }`.

## Related pages

- [Storage and secrets](../configure/storage-and-secrets.md): backend comparison and `SecretRef` syntax.
- [Files reference](files.md): default directories across macOS, Linux, and Windows.
- [Headless server](../integrate/server.md): systemd and Docker environment setup.
