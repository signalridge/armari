# 故障排查

定位启动报错、数据库锁定、配置失效、缺失向量模型以及 PDF 渲染异常。

## 先运行 armari doctor

在终端执行 `armari doctor`。该命令会在不启动守护进程、不解锁系统钥匙串的前提下检查 `config.toml`、密钥后端、数据目录文件系统、数据库、守护进程状态、库绑定和已配置模型：

```sh
armari doctor
armari doctor --json
```

| 检查项 | 状态 | 说明 |
|---|---|---|
| `config` | `warn` / `fail` | TOML 语法错误、安全配置节校验失败、未知配置键，或 `config_version` 高于当前版本 |
| `secrets` | `fail` | `plaintext_file` 缺失或目录/文件权限过宽（须满足目录 `0700`、文件 `0600`） |
| `data_dir` | `fail` | 数据目录不存在、不可读或位于网络文件系统（NFS/SMB/CIFS/9p/sshfs）上 |
| `databases` | `warn` / `fail` | `armari.db` 或 `device.db` 缺失或为空（需运行 `armari library init`） |
| `daemon` | `warn` / `fail` | 常驻守护进程未启动，或进程存活但 `/readyz` 未就绪 |
| `library_open` | `fail` | 数据库中的 `library_uuid` 与 `device.db` 记录不匹配 |
| `library_cloud_sync` | `warn` | 附件目录位于 iCloud Drive 或 OneDrive 等云盘同步文件夹内 |
| `embedding` / `ai_*` | `warn` / `fail` | 内置模型尚未下载、校验和不匹配，或非本机回环 AI 地址未使用 `https://` |

## 安装与启动问题

### macOS 提示“已损坏”或“来自未识别的开发者”

手动下载的压缩包采用临时签名（ad-hoc），未做公证。运行以下命令清除隔离标记：

```sh
xattr -dr com.apple.quarantine /Applications/armari.app
```

或在**系统设置 > 隐私与安全性**中点击**仍要打开**。

### 较旧版本 macOS 上界面错位或空白

armari 需要 macOS 13 Ventura 及以上版本，且 WebView 须搭载 Safari/WebKit 16.2+（依赖 CSS `:has`、`@container` 和 `color-mix`）。

### 启动提示数据库结构不匹配（`schemaMismatch`）

若数据库的 `schema_version` 高于当前构建（请升级 armari），或缺少/无法识别结构指纹（如早期测试库），armari 会拒绝打开并保持原文件不动。对于可迁移的旧版本数据库，armari 会在同目录先自动备份为 `*.pre-v<N>-to-v<M>.bak`，再执行前向增量迁移。

### 升级后的索引重建

跨版本结构升级（如 0.2 的论文级索引迁移）时，armari 会先写出迁移前备份（`armari.db.pre-v*-to-v*.bak`），清理旧派生表并在后台重建全文与论文向量索引。重建期间检索可能显示 `indexBuilding` 或 `semanticUnavailable` 提示，完成后自动消除。若文献库规模较大，可先停止守护进程再执行离线并行重建：

```sh
armari daemon stop
armari index rebuild --offline --workers 4
```

### 数据目录被判定为网络文件系统

armari 默认禁止将 SQLite 数据目录放在 NFS、SMB、CIFS、9p、Ceph、AFS 或 sshfs 挂载点。建议通过 `--data` 或 `ARMARI_DATA_DIR` 将数据目录留在本地磁盘，仅把 PDF 附件目录（`--library-dir`）放到共享存储中。如确需强制放行，可在 `armari library init`、`armari serve` 或 `armari doctor` 中附加 `--allow-network-fs`（需自行承担锁风险）。

## 配置与守护进程

### config.toml 告警或部分功能被关闭

- **语法错误或非法 `config_version`**：armari 会保留磁盘原文件不动，并以内置安全默认值启动（所有高权限能力关闭）。修正语法后执行 `armari setting reload` 或重启即可恢复。
- **安全相关配置节报错**（`privacy`、`secrets`、`mcp.tools`、`mcp.http_*`、`remote`）：仅关闭对应能力，不影响其余配置生效。
- **`config_version` 高于当前版本**：以只读模式加载已知字段并拒绝写入，防止旧版本覆盖新配置。

### 守护进程无响应或无法重启

检查状态并查看 `<dataDir>/logs/` 下的日志：

```sh
armari daemon status --json
armari daemon restart
```

当 macOS 桌面端正在运行时，`armari daemon stop` 与 `armari daemon restart` 会被拒绝；此时请从菜单栏或按 `Cmd+Q` 退出桌面端。

## 检索、模型与阅读器

### 语义检索退化为纯关键词检索（`semanticUnavailable`）

语义检索依赖可用向量模型。使用默认内置 `fast` 档位时，请在联网环境下下载一次模型（或离线导入）：

```sh
armari embed status
armari embed fetch fast
```

如模型校验显示 `verified: false`，可执行完整校验或重新下载：

```sh
armari embed verify --full
```

### 阅读器内中日韩字符显示缺失

当 PDF 使用未内嵌的中日韩字体时，阅读器会向系统字体目录查询对应字库（支持 `gb2312`、`big5`、`shiftjis`、`hangeul`）。如页面顶部弹出缺少字符集警告，请在系统中安装对应字体包（例如 Linux 上的 `fonts-noto-cjk`）并重新打开文档。

## 日志与反馈问题

守护进程、MCP 与解析器的滚动日志位于 `<dataDir>/logs/`（见[文件布局](../reference/files.md)）。如需临时开启详细调试日志：

```sh
armari config set logging.level=debug
```

对外分享日志时请保持 `logging.include_content = false`（默认值），以免包含摘要、笔记或 PDF 正文。前往 [GitHub Issues](https://github.com/signalridge/armari/issues) 提交问题时，请附上脱敏后的 `armari doctor --json` 输出、相关日志片段以及操作系统版本。
