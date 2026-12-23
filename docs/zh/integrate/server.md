# 无头服务端

在 Linux 服务器或容器中运行 `armari serve`，即可持续托管本地 Unix Socket、可选回环 MCP/HTTP 接口、支持 OAuth 2.1 与 WebAuthn 通行密钥的远程 HTTPS 服务端，以及内嵌 Web UI。

## 本地守护进程与远程服务端

<img src="../../assets/diagrams/server-topology-dark.svg#gh-dark-mode-only" alt="armari 无头服务端拓扑：本机 daemon.sock UDS、回环 127.0.0.1:43115 HTTP/MCP 与支持 OAuth 2.1、通行密钥和 PAT 的远程 HTTPS 监听">
<img src="../../assets/diagrams/server-topology-light.svg#gh-light-mode-only" alt="armari 无头服务端拓扑：本机 daemon.sock UDS、回环 127.0.0.1:43115 HTTP/MCP 与支持 OAuth 2.1、通行密钥和 PAT 的远程 HTTPS 监听">

- **本地常驻守护进程（`armari serve` / `armari daemon start`）**：监听 `<dataDir>/daemon.sock` 服务本机 CLI 与 `armari mcp`。若配置 `[mcp] http_enabled = true`，同时在 `127.0.0.1:43115` 提供回环 Streamable HTTP 接口。
- **远程 HTTPS 服务端（`[remote] enabled = true`）**：在 `remote.listen` 指定地址上暴露 `/api/v1/*`、`/mcp`、OAuth 2.1 端点与（可选的）Web UI，支持原生 TLS 或放在反向代理之后终止 TLS。

请将数据目录留在本地磁盘文件系统（`ext4`、`xfs`、APFS）上。SQLite WAL 锁在 NFS 或 SMB 网络挂载点上并不安全；`armari serve` 默认拒绝在网络文件系统上启动，除非显式传入 `--allow-network-fs`。

## 配置远程访问

在 `config.toml` 中添加 `[remote]` 段落（该段落全部配置项均需重启守护进程生效）：

```toml
[remote]
enabled = true
listen = "127.0.0.1:8443"
public_url = "https://armari.example.com"
trusted_proxies = ["127.0.0.1/32", "::1/128"]
web_ui_enabled = true
allow_dynamic_registration = false
```

- **放在 Caddy 或 Nginx 之后**：保持 `listen = "127.0.0.1:8443"`，留空 `tls_cert` / `tls_key`，将 `trusted_proxies` 设为反代网段 CIDR，并确保反代通过 HTTPS 转发 `Host`、`X-Forwarded-For` 和 `X-Forwarded-Proto`。
- **直接启用 TLS**：监听 `listen = "0.0.0.0:8443"` 并指定 `tls_cert = "/path/to/fullchain.pem"` 与 `tls_key = "/path/to/privkey.pem"`。
- **`public_url` 约束**：只能填写根源地址（不能带路径后缀），且除本机回环地址（`localhost` / `127.0.0.1` / `::1`）外必须使用 `https://`。
- **联网模式前提**：新建文献库默认处于 `offline` 模式。若所有已绑定文献库均为 `offline`，`armari serve` 会跳过启动远程监听；至少需将一个文献库切换为 `no_upstream`（或 `identifiers_only` / `identifiers_and_title`）：

```sh
armari privacy set --library-network-mode no_upstream
```

## 远程鉴权方式

远程调用者不会继承本地桌面拥有者权限，必须凭显式授予的凭据访问：

- **个人访问令牌（`armp_...`）**：签发绑定特定文献库、作用域和过期时间的长期令牌，还可选配 MCP 工具白名单：

```sh
armari token create \
  --label "laptop-claude" \
  --scopes armari:read,armari:content \
  --ttl-days 90 \
  --json
```

请立即保存返回的 `armp_` 明文令牌，服务端数据库仅留存摘要哈希。后续可通过 `armari token list`、`armari token issue`（从现有 PAT 派生短生命周期子令牌）与 `armari token revoke` 进行管理。

- **OAuth 2.1 客户端**：使用 `armari oauth-client create` 预注册 PKCE 公开客户端或机密客户端，或通过 `allow_dynamic_registration = true` 开启 DCR / CIMD。
- **Web UI 通行密钥（Passkey）**：登录 Web UI 时使用 WebAuthn 通行密钥认证，可通过 `armari passkey list` / `armari passkey revoke` 查看或吊销已绑定设备。

## 使用 systemd 部署

仓库内提供了系统级模板 `deploy/armari.service` 与用户级模板 `deploy/armari.user.service`：

```sh
# 系统级服务初始化示例
sudo useradd --system --home-dir /var/lib/armari --create-home armari
sudo -u armari ARMARI_DATA_DIR=/var/lib/armari armari library init --library-dir /var/lib/armari/library
sudo cp deploy/armari.service /etc/systemd/system/armari.service
sudo systemctl enable --now armari
```

在 systemd 单元中，可通过 `LoadCredential=llm_api_key:/etc/armari/llm.key` 注入密钥（`headless_readonly` 会自动读取 `$CREDENTIALS_DIRECTORY`），或直接传入 `ARMARI_SECRET_*` 环境变量。

在监控脚本或单元健康检查中确认服务就绪，无需额外拉起进程：

```sh
armari healthcheck --json
```

## 使用 Docker 部署

仓库根目录的 `Dockerfile` 以 `CGO_ENABLED=0` 构建静态无 root 镜像，容器以 `USER 65532:65532` 运行，默认设置 `ARMARI_DATA_DIR=/var/lib/armari/data`、`ARMARI_LIBRARY_DIR=/var/lib/armari/library` 并声明持久化卷 `/var/lib/armari`（无 `/config` 卷）。无头模式下密钥默认使用 `headless_readonly`，直接读取 `ARMARI_SECRET_*` 环境变量（或 `$CREDENTIALS_DIRECTORY`）；如需自定义 `config.toml`，可将其挂载进容器并通过 `ARMARI_CONFIG` 指定路径。

准备由 `65532:65532` 拥有的宿主机目录并完成初始化后，即可启用只读根文件系统运行服务端：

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

`deploy/compose.yaml` 仅用于启动可选的本地 PDF 版面解析服务（`grobid` 与 `docling-serve`，绑定在 `127.0.0.1`），不包含 `armari` 主服务容器：

```sh
docker compose -f deploy/compose.yaml up -d
```

## 相关页面

- [存储与密钥](../configure/storage-and-secrets.md)：了解 `headless_readonly` 与 `plaintext_file` 密钥后端。
- [环境变量参考](../reference/environment.md)：`ARMARI_SERVE_LISTEN`、`ARMARI_DRAIN` 与 `ARMARI_SECRET_*` 列表。
- [配置项参考](../configure/settings.md)：`[remote]` 与 `[mcp]` 完整键说明。
