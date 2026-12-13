# 环境变量

命令行参数优先级高于环境变量，环境变量高于平台默认路径与 `config.toml` 回退值。

## 路径与存储位置

| 变量名 | 作用 | 对应 CLI 参数 |
|---|---|---|
| `ARMARI_CONFIG` | 指定 `config.toml` 路径 | `--config` |
| `ARMARI_DATA_DIR` | 应用状态目录（`device.db`、`armari.db`、日志、模型） | `--data` |
| `ARMARI_LIBRARY_DIR` | 受管附件目录（`papers/`、`derived/`） | `--library-dir` |
| `ARMARI_MODELS_DIR` | 为检索评测套件覆盖内置模型查找目录 | - |
| `ARMARI_PDFIUM_CACHE_DIR` | 自定义 PDFium WebAssembly 缓存目录 | - |

如需覆盖守护进程 Unix Socket 与锁文件目录，请通过 CLI 参数 `--runtime-dir` 指定（默认与 `dataDir` 相同）。在 Linux 上遵循 `XDG_CONFIG_HOME`（配置）与 `XDG_DATA_HOME`（数据）。在 macOS 上忽略 `XDG_*`，固定默认 `~/.config/armari/config.toml` 与 `~/Library/Application Support/armari`，除非显式设置了 `ARMARI_*` 变量。Windows 上由 `APPDATA` 决定基础目录。

## 服务端与运行时开关

| 变量名 | 取值 | 作用 |
|---|---|---|
| `ARMARI_SERVE_LISTEN` | `host:port` | 临时覆盖本次 `armari serve` 监听地址，不写回 `config.toml` |
| `ARMARI_DRAIN` | 整数秒或 Go 时长（如 `10s`） | 关闭服务端前等待在途 HTTP 请求排空的宽限时长（默认 `7s`） |
| `ARMARI_FEATURE_REMOTE_SYNC` | `1` 或 `true` | 开启实验性多设备 `sync` 命令与界面入口 |

## 密钥与客户端集成

| 变量名 | 适用组件 | 作用 |
|---|---|---|
| `ARMARI_SECRET_STORE` | 密钥路由层 | 仅支持设为 `memory`（用于测试与临时沙箱）；其余值一律忽略，正式环境请在 `config.toml` 配置 `[secrets] backend` |
| `ARMARI_SECRET_<SLOT_UPPER>` | `headless_readonly` 后端 | 以环境变量形式只读提供单个密钥槽内容 |
| `CREDENTIALS_DIRECTORY` | systemd `LoadCredential=` | `headless_readonly` 自动读取该目录下以 `<slot>` 命名的密钥文件 |
| `ARMARI_MCP_TOKEN` | MCP 客户端配置片段 | 用于生成的 HTTP 配置模板（`Authorization: Bearer ${ARMARI_MCP_TOKEN}`） |

支持的 `ARMARI_SECRET_<SLOT_UPPER>` 变量全表：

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

如需在 `config.toml` 中引用自定义名称的环境变量（如 `OPENAI_API_KEY`），可在配置中使用 `{ env = "OPENAI_API_KEY" }`。

## 相关页面

- [存储与密钥](../configure/storage-and-secrets.md)：密钥后端对比与 `SecretRef` 写法。
- [文件与目录参考](files.md)：三大操作系统默认目录结构。
- [无头服务端](../integrate/server.md)：systemd 与 Docker 部署示例。
