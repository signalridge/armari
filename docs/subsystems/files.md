# 附件存储、文件引用与配置目录（files & config）

负责应用目录解析、`settings` 表配置读写，以及附件在文件库与磁盘上的存放、命名、状态核验、`FileRef` 构造与回收站物理清理。

## 职责和边界

- **`internal/platform/config`**
  - 按平台解析数据目录（[DataDir](../../internal/platform/config/dirs.go)）、默认文件库目录（[DefaultLibraryDir](../../internal/platform/config/dirs.go)）与活动文件库目录（[ResolveLibraryDir](../../internal/platform/config/dirs.go)）。
  - 配置读写（`config.toml`）见 [config 子系统](config.md)；每库 SQLite `settings` 表的泛型 JSON 读写在 [libkv.go](../../internal/app/wire/libkv.go)（`dbSettingGet` / `dbSettingSet` / `dbSettingDelete` 与 `LibraryLinkMode` 等类型化封装）。
  - **边界**：不保存任何密钥（API key、MCP HTTP 令牌、同步凭据等必须由系统钥匙串管理，`settings` 表只放库级非密钥选项）。
- **`internal/domain/files`**
  - 管理 `attachments` 表的增删改查及磁盘文件操作：`managed` 分片存储与模板命名、[DetectContentType](../../internal/domain/files/content.go) 文件头 MIME 检测、流式 SHA-256 拷贝与原子改名、[BuildFileRef](../../internal/domain/files/store.go) / [MainFileRef](../../internal/domain/files/store.go)、[CheckAttachmentState](../../internal/domain/files/store.go) / [CheckAllStates](../../internal/domain/files/store.go)、显式重命名（[RenameByTemplate](../../internal/domain/files/store.go)）、`linked` 转 `managed`（[ConvertToManaged](../../internal/domain/files/store.go)）、重新指定路径（[RelinkAttachment](../../internal/domain/files/store.go)）、库目录校验、切换与迁移（[VerifyManagedLibraryFiles](../../internal/domain/files/store.go) / [SwitchManagedLibraryFiles](../../internal/domain/files/store.go) / [MigrateManagedLibraryFiles](../../internal/domain/files/store.go)）与安全物理清理（[FlushPendingDeletes](../../internal/domain/files/store.go) / [PurgePaperAttachments](../../internal/domain/files/store.go) / [DeleteManagedFile](../../internal/domain/files/store.go)）。
  - **边界**：不创建 `papers` 草稿、不执行重复论文跳转（由 `internal/domain/importer` 编排，可调用 [PrepareAttachment](../../internal/domain/files/store.go) + [InsertAttachmentTx](../../internal/domain/files/store.go) 在同一事务内完成），不解析 PDF 文本或调度流水线任务。

## 数据的唯一来源

- **配置与目录**：SQLite `settings` 表是持久化非敏感配置的唯一来源；环境变量 `ARMARI_DATA_DIR` 与 `ARMARI_LIBRARY_DIR` 仅作运行时覆盖（用于测试与开发）。
- **附件记录与状态**：SQLite `attachments` 表是附件元数据、`sha256`、`size`、`mtime` 与 `state` 的唯一来源；磁盘文件仅用于实际字节存储与校验。
  - `managed` 模式的 `attachments.path` 永远存相对于文件库根目录的 `/` 分隔路径（`papers/<2位十六进制分片>/<paper_id>/<文件名>`），绝对路径每次由 [ResolvePath](../../internal/domain/files/store.go) / [BuildFileRef](../../internal/domain/files/store.go) 按当前文件库目录现算。
  - `linked` 模式的 `attachments.path` 存本地绝对路径。

## `settings` 键名清单

所有键均以 JSON 值存入 `settings(key, value)`（键名由各使用处直接给出，读写入口见 [libkv.go](../../internal/app/wire/libkv.go)）：

| 键名常量 | 键名字符串 | JSON 类型 / Go 类型 | 默认行为 | 用途 |
|---|---|---|---|---|
| `KeyNetworkMode` | `network_mode` | `NetworkMode` (`"offline"` \| `"identifiers_only"` \| `"identifiers_and_title"`) | 未设置时返回 `("offline", false)` | 联网隐私模式 |
| `KeyLibraryDir` | `library_dir` | `string` | `~/armari`（Windows 为 `%USERPROFILE%\armari`；可被 `ARMARI_LIBRARY_DIR` 覆盖） | 文件库根目录 |
| `KeyLinkMode` | `attachment_link_mode` | `string` (`"managed"` \| `"linked"`) | `"managed"` | 默认附件存放模式 |
| `KeyFilenameTemplate` | `filename_template` | `string` | `"{author}{year}-{title}"` | managed 附件命名模板 |
| `KeyCitekeyTemplate` | `citekey_template` | `string` | `"{author}{year}{title}"` | 引用键模板 |
| `KeyMCPAllowedDirs` | `mcp_allowed_dirs` | `[]string` | `nil`（默认拒绝全部目录） | MCP `import_file` 允许目录 |
| `KeyMCPHTTPEnabled` | `mcp_http_enabled` | `bool` | `false` | MCP 本地 HTTP 开关 |
| `KeyMCPHTTPPort` | `mcp_http_port` | `int` (`0..65535`) | `0` | MCP HTTP 监听端口 |
| `KeyMCPAllowedOrigins` | `mcp_allowed_origins` | `[]string` | `nil` | MCP HTTP 允许的 `Origin` |
| `KeyMCPWriteTools` | `mcp_write_tools` | `MCPWriteTools` | 各项均 `false` | MCP 写入工具逐项开关 |
| `KeyCrossrefMailto` | `crossref_mailto` | `string` | `""` | Crossref 可选联系邮箱 |
| `KeyUpdateCheckEnabled` | `update_check_enabled` | `bool` | `true` | 启动/定期更新检查开关 |
| `KeyPauseOnBattery` | `pause_on_battery` | `bool` | `false` | 电池供电时暂停解析/embedding |
| `KeyPrivacyFeatures` | `privacy_features` | `PrivacyFeatures` | `DefaultPrivacyFeatures()`（全开，受联网模式与私密约束） | 各功能数据流独立开关 |
| `KeyServices` | `services` | `ServicesConfig` | 空结构体 | 外部解析/embedding/LLM 服务地址与已确认的非回环地址列表 |
| `KeySync` | `sync` | `SyncConfig` | `Enabled: false` | 远程同步非密钥配置：类型、地址、提交者、私密/linked 策略等 |
| `KeyUI` | `ui` | `UIConfig` | 空结构体 | 前端语言与主题等界面偏好 |

## 主要运行路径

1. **目录解析**（[dirs.go](../../internal/platform/config/dirs.go)）
   - `DataDir()`：优先 `ARMARI_DATA_DIR`；否则 macOS 取 `~/Library/Application Support/armari`，Windows 取 `%AppData%\armari`（忽略相对/无盘符路径，回退 `%USERPROFILE%\AppData\Roaming\armari`），Linux 取 `$XDG_DATA_HOME/armari`（忽略相对路径，回退 `~/.local/share/armari`）。
   - `DefaultLibraryDir()`：优先 `ARMARI_LIBRARY_DIR`；否则取 `<Home>/armari`（不放在常被 iCloud/OneDrive 同步的 `Documents` 下）。`ARMARI_LIBRARY_DIR` 只用于给默认库（`default`）的设备配对播种（`ensureDeviceLibraryBinding`、`armari library init`）；配对建立后 `Container.LibraryDir` 只读配对，其他库永不被它改向，各自默认落在自己数据目录的 `library/`。
   - `ResolveLibraryDir()`：`ARMARI_LIBRARY_DIR` > `settings["library_dir"]` > `DefaultLibraryDir()`。
2. **附件导入**（[Import](../../internal/domain/files/store.go) / [PrepareAttachment](../../internal/domain/files/store.go)）
   - [InspectFile](../../internal/domain/files/content.go) 或 [copyAtomicallyWithHash](../../internal/domain/files/content.go) 读取文件头最多 512 字节识别 `content_type`（`%PDF-` 前缀判为 `application/pdf`，不看扩展名）；`role == "main"` 强制要求 `application/pdf`。
   - `managed`：在目标分片目录 `papers/<shard>/<paper_id>/` 创建临时文件 `.armari-tmp-*`，边复制边计算 SHA-256 与字节数，`Sync` + `Close` 后重新读盘回读哈希并与源字节核对（不一致返回 `ErrReadbackMismatch`），再持进程内 `allocMu` 互斥锁检查目录内大小写无关重名（必要时追加 `-2`、`-3` 并保证 UTF-8 总长度 ≤ 120 字节；`<名>.armari-pending` 同样占用 `<名>`），把临时文件改名为 `<最终名>.armari-pending`（暂存态，最终路径此时不存在）。`PrepareAttachment*` 在返回前立即把它改名发布到最终路径；`StageAttachment` 返回 [StagedAttachment](../../internal/domain/files/store.go)，由调用方先提交数据库，再 `Publish()`（原子改名），提交前任何失败都 `Discard()`。移动导入用后者：暂存复制 → 回读核对 → 数据库提交 → 原子发布 → 删除源文件。测试注入点是 `StageHooks`（`AfterCopy`、`AfterReadback`），应用层再加 `BeforeCommit`、`BeforePublish`（`ops.ImportTestHooks`）。
   - 崩溃窗口（已提交、未发布）：行存在而最终文件缺失、`.armari-pending` 仍在且哈希与行一致时，[CheckAttachmentState](../../internal/domain/files/check_relink.go)（`check_files` 任务与 `attachment.check` 都经过它）完成改名；哈希不符不发布。没有对应行、且超过 1 小时的 `.armari-pending` 是未提交导入的残留，由 `CollectCheckUpdates` 末尾的 [SweepOrphanPending](../../internal/domain/files/check_relink.go) 删除。源文件在发布成功之前从不删除。
   - `linked`：记录规范化绝对路径与当前 `sha256`/`size`/`mtime`，不复制文件。
3. **命名与截断**（[FormatFilename](../../internal/domain/files/naming.go) / [SanitizeFilename](../../internal/domain/files/naming.go)）
   - 默认模板 `{author}{year}-{title}`（支持 `{first_author}`、`{title_words}` 别名）；去除控制字符与跨平台非法字符 `< > : " / \ | ? *`；屏蔽 Windows 保留设备名（`CON`/`PRN`/`AUX`/`NUL`/`COM1..9`/`COM¹..³`/`LPT1..9`/`LPT¹..³`，含带扩展名及截断后匹配）；按 UTF-8 rune 边界截断至 ≤ 120 字节（为扩展名和 `-2`/`-3` 预留字节预算）。
4. **FileRef 构造**（[BuildFileRef](../../internal/domain/files/store.go) / [MainFileRef](../../internal/domain/files/store.go)）
   - 按 `att.LinkMode` 现算绝对路径，在 `ok`、`missing`、`changed`、`remote` 四种状态下均返回有效 `path` 与记录的 `sha256`；无主附件时 `MainFileRef` 返回 `nil`。
5. **显式操作与清理**
   - [RenameByTemplate](../../internal/domain/files/store.go)：仅对 `managed` 附件按模板重命名，并同步更新 `attachments.path`（DB 失败时尝试回滚）。参与备份/清理互斥协议：持有 `AcquireTrashPurgeLock()` 且无其他附件引用旧路径（或同文件大小写重命名）时直接 `os.Rename`；若备份锁占用（`ErrLockBusy`）或存在共享引用，则在保留旧文件的前提下通过硬链接/原子复制落盘新路径，并在同一写事务中将不再被引用的旧相对路径写入 `pending_file_deletes` 延迟到备份结束后清理。
   - [ConvertToManaged](../../internal/domain/files/store.go)：将 `linked` 附件原子复制到分片目录并更新为 `managed`，保留外部原文件。
   - [RelinkAttachment](../../internal/domain/files/store.go)：为 `missing` 附件重新指定路径并恢复为 `ok`。`managed` 附件在写事务内将不再被引用的旧相对路径写入 `pending_file_deletes`，提交后尽力调用 [FlushPendingDeletes](../../internal/domain/files/store.go)（遇 `ErrLockBusy` 时保留旧文件待后续清理）。
   - [DeleteManagedFile](../../internal/domain/files/store.go) / [PurgePaperAttachments](../../internal/domain/files/store.go)：仅在回收站清理时由调用方触发；`PurgePaperAttachments` 获取 `AcquireTrashPurgeLock()` 后在单事务内删除 `attachments` 行并将无引用路径入队 `pending_file_deletes` 再调用 [FlushPendingDeletesLocked](../../internal/domain/files/store.go)；`DeleteManagedFile` 先校验相对路径无越界并用 `os.OpenRoot` 约束在文件库根目录内删除（防符号链接逃逸），且永不删除 `linked` 外部文件。

## 状态转换

```mermaid
stateDiagram-v2
    [*] --> ok: 导入 / 重连 / 同步落地
    [*] --> remote: 同步元数据仅拉取清单
    ok --> ok: size 与 mtime 未变（跳过哈希）
    ok --> ok: mtime 变但 sha256 一致（更新 mtime）
    ok --> changed: size 或 mtime 变且 sha256 不一致（保留原 sha256/size）
    ok --> missing: 磁盘文件不存在
    changed --> missing: 磁盘文件被移除
    missing --> ok: 原文件恢复或 RelinkAttachment
    remote --> remote: 磁盘尚无文件
    remote --> ok: 文件下载就绪且 sha256 一致
```

- [CheckAllStates](../../internal/domain/files/store.go) 先在无写锁的情况下完成所有磁盘 `Stat` 与必要时的重哈希，再将变更批量合并进单次 `db.WithTx` 提交，避免在持写锁期间执行磁盘 I/O。每条 `UPDATE` 都带比较并交换（compare-and-set）守卫：`WHERE id = ? AND path = ? AND sha256 = ? AND state = ?`，取值为检查时读到的旧值；检查期间被重新指定路径、改名或转换的行会被跳过（不覆盖），下一轮再检查。[ApplyCheckUpdatesTx](../../internal/domain/files/check_relink.go) 返回 `([]int, error)`（实际生效的更新序号），[ResetUnapplied](../../internal/domain/files/check_relink.go) 把被跳过的结果还原为旧状态，因此 `PapersChanged` 只通知真正变更的行。

## 重要约束

- **密钥隔离**：`settings` 表严禁写入密钥；密钥只进系统钥匙串（[secret](secret.md)），`settings` 仅保存库级非密钥选项。
- **扩展名不可信**：`content_type` 仅由文件头字节决定，伪装成 `.pdf` 的 HTML 等非 PDF 文件无法作为 `main` 附件导入。
- **删盘队列与备份互斥**：[DeleteAttachment](../../internal/domain/files/store.go)、[PurgePaperAttachments](../../internal/domain/files/store.go)、[RelinkAttachment](../../internal/domain/files/store.go) 与备份期间的 [RenameByTemplate](../../internal/domain/files/store.go) 均在同一写事务中将不再被引用的 `managed` 相对路径写入 `pending_file_deletes`；[FlushPendingDeletes](../../internal/domain/files/store.go) / [FlushPendingDeletesLocked](../../internal/domain/files/store.go) 在 `AcquireTrashPurgeLock()` 互斥保护下执行删盘并在失败时保留记录以便重试，永不删除 `linked` 外部文件。
- **更换文件库目录校验与切换**：[VerifyManagedLibraryFiles](../../internal/domain/files/store.go) 仅用于纯目录核验：若 `pending_file_deletes` 非空或存在无 `sha256` 校验值的条目则拒绝（不再从数据库重读 `settings.library_dir` 猜测旧根，也不得仅按文件大小通过校验）。不搬运文件的人工切根请使用 [SwitchManagedLibraryFiles](../../internal/domain/files/store.go)`(ctx, db, oldLibDir, newLibDir, hooks)`：在单一 `AcquireTrashPurgeLock()` 互斥区间内先后完成：基于 `store.SameDirectoryStatus` 的目录判同（身份未知且无在库附件时会在创建 `absNew` 后复检；同目录直接走提交与运行态钩子）、按调用方显式传入的 `oldLibDir` 排空 `pending_file_deletes`、对缺失数据库 `sha256` 的条目从可读 `oldLibDir` 源文件现算期望校验值（若既无库内 `sha256` 又无可信旧根源文件则在 `Commit` 前拒绝切换）、校验 `newLibDir` 的全部在库 `managed` 文件，以及 `hooks.Commit` / `hooks.VerifyEffectiveRoot` / `hooks.AfterCommit`。[MigrateManagedLibraryFiles](../../internal/domain/files/store.go) / [MigrateManagedLibraryFilesWithHooks](../../internal/domain/files/store.go) 同样在 `AcquireTrashPurgeLock()` 下使用 `store.SameDirectoryStatus` 并在 `MkdirAll(absNew)` 后复检未知目录身份；不同目录则先按旧根清空 `pending_file_deletes` 再迁移；发布时优先 `Link`，不支持硬链接时在独占创建 `O_CREATE|O_EXCL` 目标文件后立即将平台文件身份（[`store.PublishFileIdentity`](../../internal/platform/store/publish_claim.go)）写入 `settings['files.migrate_publish_claim']` 再拷贝字节（崩溃重启仅在 [`store.VerifyAndRemoveClaimedPartialInRoot`](../../internal/platform/store/publish_claim.go) 证明磁盘文件仍属同卷同文件号且未被外部替换/篡改时清理半成品，证据不足时保留既有文件并报 `ErrAttachmentConflict`）；仅 `Commit` 失败时回滚本次新建文件，`Commit` 成功后不再回滚目标副本，且仅在 `VerifyEffectiveRoot` 通过后才删除旧根独立文件，`AfterCommit` 出错保留新根副本以便重试。
- **不自动重命名**：元数据补全或修改后不会自动重命名已存文件，仅由用户显式调用 [RenameByTemplate](../../internal/domain/files/store.go) 触发。

## 失败时的行为

- **`settings` JSON 损坏或无效值**：`dbSettingGet`（[libkv.go](../../internal/app/wire/libkv.go)）与 [ResolveLibraryDir](../../internal/platform/config/dirs.go) 显式返回错误，不把解析失败静默当作空值或回退默认值（如 `mcp_allowed_dirs` 读出错误时调用方应按全部拒绝处理）。
- **磁盘 I/O 权限错误**：[CheckAttachmentState](../../internal/domain/files/store.go) 仅在 `os.ErrNotExist`（或非普通文件）时判为 `missing`；权限不足等 `Stat`/哈希错误返回给调用方并记入 `CheckResult.Error`，不误标为 `missing` 或 `changed`。
- **`changed` 状态不覆盖基线**：检测到内容哈希变化时，保留原 `sha256`、`size` 和 `mtime`，使旧派生解析数据与定位结构仍可与旧哈希对应。
- **越界与符号链接路径**：[DeleteManagedFile](../../internal/domain/files/store.go) 与 [ResolvePath](../../internal/domain/files/store.go) 拒绝空路径、绝对路径、`..` 逃逸路径及穿透文件库根目录的符号链接。

## 验证命令

```sh
make check
CGO_ENABLED=1 go test -race -count=1 ./internal/platform/config ./internal/domain/files
```
