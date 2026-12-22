# 文件与目录

armari 将配置文件、SQLite 运行状态与用户附件文件存放在相互独立的目录中。

<img src="../../assets/diagrams/data-layout-dark.svg#gh-dark-mode-only" alt="armari 存储目录结构树：分离 config.toml、dataDir 数据库与运行时文件及 libraryDir 附件与解析缓存">
<img src="../../assets/diagrams/data-layout-light.svg#gh-light-mode-only" alt="armari 存储目录结构树：分离 config.toml、dataDir 数据库与运行时文件及 libraryDir 附件与解析缓存">

## 各系统默认路径

| 类别 | macOS | Linux | Windows |
|---|---|---|---|
| `config.toml` | `~/.config/armari/config.toml` | `${XDG_CONFIG_HOME:-~/.config}/armari/config.toml` | `%APPDATA%\armari\config.toml` |
| `dataDir` | `~/Library/Application Support/armari` | `${XDG_DATA_HOME:-~/.local/share}/armari` | `%APPDATA%\armari` |
| 默认 `libraryDir` | `~/armari` | `~/armari` | `%USERPROFILE%\armari` |

通过 `armari library init --library <name>` 新建的命名库，若未另传 `--library-dir`，默认将附件放在 `<dataDir>/libraries/<name>/library/` 下。

## `dataDir` 内部结构

```text
dataDir/
├── device.db                 # 设备级文献库注册表、OAuth 客户端、令牌与域名批准
├── armari.db                 # 默认文献库 SQLite 数据库（含 -wal、-shm）
├── armari.db.pre-v1-to-v2.bak  # 自动生成的迁移前备份（7 天后清理）
├── libraries/
│   └── <name>/
│       ├── armari.db         # 命名文献库数据库
│       └── library/          # 该命名库的默认附件根目录
├── models/                   # 通过 SHA-256 校验的内置向量与重排序模型
├── sync/
│   └── <remote_id>/          # 独立 Git / LFS 工作仓库或 WebDAV 缓存目录
├── parse-services/           # 解析服务探活缓存与临时文件
├── backups/                  # 同步前自动保留的安全快照（pre-sync-*.db）
├── logs/                     # 按大小轮转的守护进程、MCP 与解析日志
├── daemon.sock               # 常驻守护进程 Unix Socket（可由 --runtime-dir 单独指定）
├── daemon.json               # 运行中守护进程的发现记录（pid、version、socket）
└── armari.lock               # 单实例文件锁
```

桌面应用或 `armari serve` 运行期间切勿直接拷贝 `*.db` 文件；请统一使用 `armari backup <dest-dir>` 生成一致快照。

## `libraryDir` 内部结构

```text
libraryDir/
├── papers/
│   └── <2-hex-shard>/
│       └── <paper_id>/
│           └── <filename>.pdf
└── derived/
    └── <sha256>/
        └── <parser>-<version>-<config_hash>/
            ├── doc.json      # 规范化的章节、段落与 PDF 矩形坐标
            └── raw.*         # 外部解析器原始输出（如 TEI XML 或 Markdown）
```

- **受管与链接附件**：使用受管模式导入时 PDF 放入 `papers/<2-hex-shard>/<paper_id>/`；使用链接模式则保留在原位置，仅计算哈希并将提取产物缓存于 `derived/`。
- **派生产物缓存**：解析结果按文件 SHA-256、解析器名称、版本号与生效配置哈希分桶缓存；更换向量模型或重建检索索引时无需重新解析 PDF 版面。
- **同步冲突副本**：多端并发修改同一引用键下的不同附件时，双方文件均会被保留，冲突副本附加 `-conflict-<sha8>` 后缀以免丢失数据。

## 相关页面

- [存储与密钥](../configure/storage-and-secrets.md)：迁移附件目录、在线备份与密钥后端。
- [配置项参考](../configure/settings.md)：`config.toml` 配置段落详解。
- [CLI 参考](cli.md)：`--config`、`--data`、`--library-dir` 与 `--runtime-dir` 说明。
