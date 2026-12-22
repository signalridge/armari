# 存储与密钥

armari 将应用状态（`dataDir`）、用户附件文件（`libraryDir`）、配置文件（`config.toml`）与敏感凭据（`[secrets]`）严格隔离，使备份、多库切换与无头部署更加可控。

## 数据目录与附件目录

- **`dataDir`**：存放 `device.db`（本机文献库注册表、隐私规则、OAuth 客户端和令牌）、`armari.db`（默认库 SQLite + FTS5 + int8 向量）、`libraries/<name>/armari.db`（额外命名库）、下载的 `models/`、`sync/`、`logs/`、`backups/` 以及守护进程 Unix Socket（`daemon.sock`）。
- **`libraryDir`**：存放受管 PDF（`papers/<2-hex-shard>/<paper_id>/<filename>`）与解析缓存（`derived/<sha256>/<parser>-<version>-<config_hash>/`）。通过 CLI 创建的新库如不指定路径，附件默认放在 `<dataDir>/libraries/<name>/library/`。

不要将 `dataDir` 或 SQLite 数据库放入 iCloud Drive、Dropbox、OneDrive 等云盘目录，也不要放在 NFS/SMB 网络挂载上。跨同步客户端或网络文件系统的 SQLite WAL 并发锁容易损坏数据库；`armari doctor` 会主动检测并提醒这类风险。

在守护进程维护锁保护下迁移受管附件目录：

```sh
armari library move --target-dir /Volumes/Research/armari-library
```

初始化并操作额外命名库：

```sh
armari library init --library work --library-dir ~/work-papers
armari -L work paper counts
```

## 备份与恢复

由于运行中的数据库启用了 WAL 模式，切勿在应用或守护进程运行时直接用 `cp` 复制 `armari.db`，请改用在线热备份命令：

```sh
armari backup /path/to/backup-2026-12-13
```

传入 `--include-linked` 可同时复制外部链接附件的实体文件。需要将备份恢复到全新的空数据目录时（先确认无守护进程占用目标目录）：

```sh
armari restore /path/to/backup-2026-12-13 /path/to/new-data-dir
```

## 密钥存储后端

API 密钥、HTTP 令牌和同步凭据绝不写入 SQLite 或 `config.toml` 明文字段，而是交由四种密钥后端之一管理（在 `config.toml` 中通过 `[secrets] backend` 配置；环境变量仅支持 `ARMARI_SECRET_STORE=memory` 用于测试与临时沙箱，其余取值一律忽略）：

| 后端 | 适用环境 | 行为说明 |
|---|---|---|
| `keychain` | macOS / 桌面 Linux / Windows | 调用系统钥匙串、Secret Service 或凭据管理器 |
| `headless_readonly` | 无头 Linux、systemd、Docker | 只读扫描 `ARMARI_SECRET_<SLOT_UPPER>` 环境变量或 `$CREDENTIALS_DIRECTORY/<slot>` |
| `plaintext_file` | 无钥匙串服务的服务器 | 将密钥 JSON 存放在 `secrets.file_path`（须满足目录 `0700`、文件 `0600`） |
| `memory` | 自动化测试与临时沙箱 | 仅保存在进程内存中，退出即销毁 |

保持 `backend = ""` 即可自动选择（桌面环境优先系统钥匙串，无头服务器回退到环境变量或凭据目录）。通过 CLI 管理可写密钥槽：

```sh
armari secret list
armari secret set --slot llm_api_key --value "sk-..."
armari secret rotate --slot mcp_http_token
armari secret delete --slot mineru_api_token
```

## 在 `config.toml` 中引用密钥

在 `[services.*]` 或 `[mcp].http_token` 中配置密钥时，使用仅含单一键的 `SecretRef` 表（v1 拒绝执行命令的 `command` 引用）：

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

标准密钥槽名称包括：`embedding_api_key`、`llm_api_key`、`openai_api_key`、`anthropic_api_key`、`gemini_api_key`、`rerank_api_key`、`mcp_http_token`、`semanticscholar_api_key`、`openalex_api_key`、`pubmed_api_key`、`alphaxiv_api_key`、`mineru_api_token` 与 `paddleocr_api_token`。

## 相关页面

- [环境变量参考](../reference/environment.md)：`ARMARI_DATA_DIR`、`ARMARI_LIBRARY_DIR`、`ARMARI_SECRET_*` 与仅限测试的 `ARMARI_SECRET_STORE=memory`。
- [文件与目录参考](../reference/files.md)：数据库、PDF、模型与备份目录清单。
