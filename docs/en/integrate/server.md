# Headless server

Run armari continuously on a Linux server or container with `armari serve`. The headless daemon serves the local Unix socket, an optional loopback MCP/HTTP listener, an optional remote HTTPS endpoint with OAuth 2.1 and WebAuthn passkeys, and an embedded Web UI.

## Local daemon vs. remote server

<img src="../../assets/diagrams/server-topology-dark.svg#gh-dark-mode-only" alt="armari headless server topology: local daemon.sock UDS, loopback 127.0.0.1:43115 HTTP/MCP, and remote HTTPS listener with OAuth 2.1, passkeys, and PATs">
<img src="../../assets/diagrams/server-topology-light.svg#gh-light-mode-only" alt="armari headless server topology: local daemon.sock UDS, loopback 127.0.0.1:43115 HTTP/MCP, and remote HTTPS listener with OAuth 2.1, passkeys, and PATs">

- **Local resident daemon (`armari serve` / `armari daemon start`)**: Listens on `<dataDir>/daemon.sock` for the local CLI and `armari mcp`. If `[mcp] http_enabled = true`, it also serves loopback Streamable HTTP on `127.0.0.1:43115`.
- **Remote HTTPS server (`[remote] enabled = true`)**: Exposes `/api/v1/*`, `/mcp`, OAuth 2.1 endpoints, and (optionally) the Web UI on a configurable address (`remote.listen`) using native TLS or a TLS-terminating reverse proxy.

Keep data directories on local filesystems (`ext4`, `xfs`, APFS). SQLite WAL locks on NFS or SMB network mounts are unsafe; `armari serve` refuses network filesystems unless `--allow-network-fs` is explicitly passed.

## Configuring remote access

Add a `[remote]` block to `config.toml` (all keys in `[remote]` require a daemon restart):

```toml
[remote]
enabled = true
listen = "127.0.0.1:8443"
public_url = "https://armari.example.com"
trusted_proxies = ["127.0.0.1/32", "::1/128"]
web_ui_enabled = true
allow_dynamic_registration = false
```

- **Behind Caddy or Nginx**: Keep `listen = "127.0.0.1:8443"`, omit `tls_cert` / `tls_key`, set `trusted_proxies` to your proxy CIDR(s), and forward `Host`, `X-Forwarded-For`, and `X-Forwarded-Proto` over HTTPS.
- **Direct TLS**: Bind `listen = "0.0.0.0:8443"` and set `tls_cert = "/path/to/fullchain.pem"` and `tls_key = "/path/to/privkey.pem"`.
- **`public_url` rules**: Must be an origin only (no path suffix) and use `https://` unless the host is loopback (`localhost` / `127.0.0.1` / `::1`).
- **Network mode prerequisite**: Newly initialized libraries default to `offline` mode. `armari serve` skips starting the remote listener when every bound library is `offline`; switch at least one library to `no_upstream` (or `identifiers_only` / `identifiers_and_title`):

```sh
armari privacy set --library-network-mode no_upstream
```

## Authentication for remote clients

Remote callers never receive implicit local owner trust. Authenticate them using scoped credentials:

- **Personal access tokens (`armp_...`)**: Mint library-scoped tokens with an explicit lifetime and optional MCP tool allowlist:

```sh
armari token create \
  --label "laptop-claude" \
  --scopes armari:read,armari:content \
  --ttl-days 90 \
  --json
```

Save the returned `armp_` secret immediately; only its hash is stored. Manage tokens with `armari token list`, `armari token issue` (derive a short-lived token), and `armari token revoke`.

- **OAuth 2.1 clients**: Register PKCE or confidential clients with `armari oauth-client create` (or enable `allow_dynamic_registration = true` for DCR / CIMD clients).
- **Web UI passkeys**: Register and manage WebAuthn passkeys via `armari passkey list` / `armari passkey revoke`.

## Running with systemd

The repository includes unit templates in `deploy/armari.service` (system service) and `deploy/armari.user.service` (user service):

```sh
# System-wide service example
sudo useradd --system --home-dir /var/lib/armari --create-home armari
sudo -u armari ARMARI_DATA_DIR=/var/lib/armari armari library init --library-dir /var/lib/armari/library
sudo cp deploy/armari.service /etc/systemd/system/armari.service
sudo systemctl enable --now armari
```

For systemd services, pass API keys with `LoadCredential=llm_api_key:/etc/armari/llm.key` (readable automatically via `$CREDENTIALS_DIRECTORY`) or set `[secrets] backend = "headless_readonly"` with `ARMARI_SECRET_*` variables.

Check liveness in monitoring scripts or unit health checks without starting another process:

```sh
armari healthcheck --json
```

## Running with Docker

`Dockerfile` builds a static `CGO_ENABLED=0` multi-stage image running as non-root `USER 65532:65532` with `ARMARI_DATA_DIR=/var/lib/armari/data`, `ARMARI_LIBRARY_DIR=/var/lib/armari/library`, and a single persistent volume at `/var/lib/armari`. In headless mode, secrets default to read-only `ARMARI_SECRET_*` environment variables (or `$CREDENTIALS_DIRECTORY`); mount a `config.toml` and set `ARMARI_CONFIG` when customizing server settings.

Initialize a host directory (writable by UID/GID `65532:65532`) once, then start `armari serve` with a read-only root filesystem:

```sh
mkdir -p ./armari-vol/data ./armari-vol/library
sudo chown -R 65532:65532 ./armari-vol

docker run --rm --read-only --tmpfs /tmp \
  -v "$(pwd)/armari-vol:/var/lib/armari" \
  ghcr.io/signalridge/armari:latest library init

docker run -d --name armari --read-only --tmpfs /tmp \
  -v "$(pwd)/armari-vol:/var/lib/armari" \
  -p 127.0.0.1:43115:43115 \
  ghcr.io/signalridge/armari:latest serve --http-listen 0.0.0.0:43115
```

`deploy/compose.yaml` separately starts the optional local PDF layout parsers (`grobid` and `docling-serve` bound to `127.0.0.1`), not the `armari` server container:

```sh
docker compose -f deploy/compose.yaml up -d
```

## Related pages

- [Storage and secrets](../configure/storage-and-secrets.md): configure `headless_readonly` and `plaintext_file` secret backends.
- [Environment reference](../reference/environment.md): `ARMARI_SERVE_LISTEN`, `ARMARI_DRAIN`, and `ARMARI_SECRET_*` variables.
- [Settings](../configure/settings.md): full `[remote]` and `[mcp]` options.
