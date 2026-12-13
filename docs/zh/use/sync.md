# 多设备同步

通过 Git（配合 Git LFS）或 WebDAV 在多台设备之间同步文献元数据、笔记、批注、文件夹、标签、结构化提取修订以及受管 PDF。

> **实验性预览功能：** 多设备同步默认关闭，需要通过环境变量 `ARMARI_FEATURE_REMOTE_SYNC=1` 开启。未设置该变量时，所有 `sync*` 操作都会返回 `policyDenied`。

<img src="../../assets/diagrams/sync-flow-dark.svg#gh-dark-mode-only" alt="armari 多设备同步数据流：同步前快照与私密条目剥离、Git/LFS 或 WebDAV 远端交换、三路合并及物化日志落盘">
<img src="../../assets/diagrams/sync-flow-light.svg#gh-light-mode-only" alt="armari 多设备同步数据流：同步前快照与私密条目剥离、Git/LFS 或 WebDAV 远端交换、三路合并及物化日志落盘">

## 支持的同步后端

| 后端（`--kind`） | 传输方式 | 说明 |
|---|---|---|
| `git` | 外部 `git` 与 `git-lfs` 命令 | 独立工作仓库位于 `<dataDir>/sync/<remote_id>/git-repo/`，绝不向附件目录中写入 `.git` |
| `huggingface` | Hugging Face 数据集仓库（Git + Git LFS） | 自动规范化 `--hugging-face-user` 与 `--hugging-face-repo`，并检查仓库可见性 |
| `webdav` | 内置 Go HTTP 客户端 | 内容寻址对象存储（`objects/<sha[:2]>/<sha256>`）配合 `.armari-manifest.json` 与租约锁；要求服务端支持 `ETag` 且基础目录已存在 |

公开可见的 Git 或 Hugging Face 仓库默认禁止上传 PDF（触发 `ErrPublicRepoPDFRefused`），除非显式开启 `--allow-public-metadata-only` 仅同步元数据。

## 配置同步远端

1. 携带 `ARMARI_FEATURE_REMOTE_SYNC=1` 启动桌面端或 `armari serve`。
2. 对于 HTTPS Git、Hugging Face 或 WebDAV 远端，需将当前库联网模式调整为 `identifiers_only` 或更高，并批准 `purpose = "sync"`（`file://` 本地 Git 远端在 `offline` 与 `no_upstream` 下也可使用）：

```sh
armari privacy set --library-network-mode identifiers_only
armari approval grant --purpose sync --target-url https://github.com/you/armari-library.git
```

3. 创建同步远端（访问令牌保存在系统密钥库中，绝不写入 SQLite 或 `.git/config`）：

```sh
armari sync-remote create \
  --kind git \
  --url https://github.com/you/armari-library.git \
  --branch main \
  --token "<pat>"
```

4. 执行同步并等待完成：

```sh
armari sync run --wait
```

`sync-remote create` / `update` 还支持 `--on-demand-pdf`（仅同步元数据，需要时用 `armari sync download` 按需拉取 PDF）、`--convert-linked-to-managed`、`--auto-sync-interval-minutes`（0 表示仅手动，最高 43200）及 `--include-private`（默认关闭）。

## 三路合并与冲突处理

每次同步前，armari 会在 `<dataDir>/backups/` 自动生成一份安全快照（`pre-sync-*.db`，保留最近 3 份）。

- **单值字段**：按最新的 `updated_at` 时间戳胜出。
- **标签、文件夹、作者、批注与提取修订**：按集合或键合并。
- **并发编辑同一篇笔记**：较新版本保持为当前内容，较旧文本保存为名为 `# Conflict copy (<device>)` 的新笔记，确保两端工作都不丢失。
- **附件哈希冲突或引用键撞车**：两份文件同时保留（额外版本附加 `-conflict-<sha8>` 后缀且 `role="other"`），并在 `sync_conflicts` 中记录待处理冲突。

查看与裁决冲突：

```sh
armari sync-conflict list
armari sync-conflict resolve --id <conflict-id> --choice kept   # 或 discarded
```

## 隐私与数据安全保证

- 当 `IncludePrivate = false`（默认）时，私密文献在生成快照、写入 Git 树和上传 WebDAV 前会被彻底剥离。
- 访问 WebDAV 时拒绝自签名 TLS 证书；遇到与本地已有链接文件哈希不一致的情况，会将本地文件另存为 `-conflict-<sha8>` 备份而不会直接覆盖。
- 文件落盘前在 SQLite 中记录可崩溃恢复的物化日志，保证目录状态与数据库事务一致。
