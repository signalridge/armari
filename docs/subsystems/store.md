# store：数据库、初始化、进程锁、备份与恢复

## 职责和边界

`internal/platform/store` 负责管理主数据库 `<dataDir>/armari.db` 的生命周期、结构指纹校验、跨进程文件锁、在线一致性快照、跨进程变更通知以及完整备份与恢复。

- **拥有**：SQLite 连接池配置（`WAL`、`foreign_keys`、`busy_timeout`）、读写分离、`armari.lock` 共享/独占锁、`0001_init.sql` 建库与 SHA-256 结构指纹校验、跨进程 `PRAGMA data_version` 轮询、`armari backup` / `armari restore` 的数据目录与文件库持久化操作。
- **不拥有**：业务领域查询与事务语义（`library` 等领域包）、文档解析与索引重建任务的具体调度（`pipeline`，通过读取 `settings` 中的 `restore.needs_rebuild` 标记接手）、桌面/CLI 默认目录解析（`config` / `app`）。

## 数据的唯一来源

- **结构定义**：`migrations/` 下连续编号的 SQL 迁移序列（基线 [migrations/0001_init.sql](../../migrations/0001_init.sql) 与后续 `0002_*.sql`…）嵌入于 [migrations.go](../../migrations/migrations.go) 的 `FS`（测试可通过 `Options.Migrations` / `RestoreOptions.Migrations` 注入；编号必须从 `0001` 起严格连续且无缺口）。
- **结构指纹**：运行时对 `0001..N` 每一步去除 SQL 注释与多余空白后计算的累计 SHA-256 十六进制摘要（单文件 `0001_init.sql` 时与历史指纹完全一致），建库或迁移后写入 `meta` 表的 `schema_fingerprint` 与 `schema_version` 键。
- **备份清单与校验真相**：备份目录中的 `manifest.json`（含 `schema_fingerprint` 与 `schema_version`）必须与备份数据库快照 `armari.db` 内的 `meta.schema_fingerprint`、`meta.schema_version` 及 `attachments` 表逐项一致；允许恢复历史兼容版本备份（在暂存阶段自动前向迁移至当前版本），拒绝未来版本或篡改指纹的备份。
- **恢复后重建信号**：`settings` 表中的键 `SettingNeedsRebuild`（`"restore.needs_rebuild"`）。

## 主要运行路径

### 打开与自动迁移

- **正常打开**：[`Open`](../../internal/platform/store/store.go) 创建 `dataDir`（若不存在），在 `armari.lock` 上获取共享锁，调用 [`loadMigrations`](../../internal/platform/store/migrate.go) 读取连续编号迁移计划并计算各版本累计结构指纹，随后调用 [`inspectSchema`](../../internal/platform/store/migrate.go) 以只读模式检查既有库：
  - 已有表结构且 `schema_version` 低于当前版本、同时 `meta.schema_fingerprint` 与该历史版本的累计指纹精确匹配：释放共享锁、申请独占锁（不可得则返回 `ErrLockBusy`）、复核状态、先通过 `VACUUM INTO` 在同目录原子写出升级前备份 `<db>.pre-v<old>-to-v<new>.bak`，再调用 [`migrateSchema`](../../internal/platform/store/migrate.go) 在单连接单事务内（事务外临时关闭 `foreign_keys` 以兼容 SQLite 12 步建表重构）按序执行待迁移脚本、更新 `meta.schema_version`/`meta.schema_fingerprint` 并在提交前跑 `PRAGMA foreign_key_check` 与 `PRAGMA integrity_check`（任意失败整批回滚并保留备份），最后降级回共享锁复核。
  - 已有表结构但 `meta.schema_fingerprint` 缺失、与已知版本不符，或 `schema_version` 高于当前程序支持版本：立即返回 `ErrSchemaMismatch`（错误信息包含 `dataDir` 路径），绝不自动删除、改名或改写任何文件字节。
  - 尚无表结构（文件不存在、0 字节或空库）：升级独占锁、调用 [`initSchema`](../../internal/platform/store/migrate.go) 在单事务内按序执行全部迁移 `1..N` 并写入 `meta.schema_fingerprint`、`meta.schema_version` 与 `meta.library_uuid`，提交前跑完整性校验，最后降级回共享锁复核。
  - 打开单连接写入池 `Writer()`（`_txlock=immediate`）和并发只读池 `Reader()`（`query_only=ON`）。读池由 [`configureReaderPool`](../../internal/platform/store/store.go) 限定：每个只读连接的页缓存为 512 KiB（`readerCacheKiB`），空闲连接最多保留 4 个且 30 s 后关闭。每个 SQLite 连接各有私有页缓存，默认 2 MiB × 每 CPU 一个常驻连接，在 1 万篇文献库上占应用空闲内存约 30 MiB。
- **只读检查既有库**：[`OpenExisting`](../../internal/platform/store/store.go) 要求 `dataDir` 和非空且已初始化的 `armari.db` 必须已存在，否则返回 `ErrStoreNotFound` 且不创建目录、锁文件或数据库；接受任意已识别兼容版本（`1..N` 且指纹匹配）以便只读校验 `library_uuid` 或升级前备份，绝不改写文件字节；若指纹缺失、不匹配或版本高于当前支持上限则返回 `ErrSchemaMismatch`。

### 跨进程锁与变更监听

- **共享/独占锁与备份互斥**：[`lock.go`](../../internal/platform/store/lock.go) 使用纯 Go 的 `github.com/gofrs/flock` 锁定 `<dataDir>/armari.lock`；暴露 [`AcquireSharedLock`](../../internal/platform/store/lock.go) 与 [`AcquireExclusiveLock`](../../internal/platform/store/lock.go)。同时通过 `<dataDir>/backup.lock` 与进程内计数协调 [`AcquireBackupLock`](../../internal/platform/store/lock.go)（共享，允许并发备份）与 [`AcquireTrashPurgeLock`](../../internal/platform/store/lock.go)（独占，回收站清理与物理删盘持有），使桌面与 `armari backup` CLI 均受备份/清理互斥约束。
- [`(*DB).WatchChanges`](../../internal/platform/store/watch.go) 在独立只读连接上固定一条物理 `*sql.Conn`，轮询 `PRAGMA data_version` 并在检测到外部提交后通过缓冲通道通知调用方，在 `ctx` 取消或 `Close()` 时退出并等待后台 goroutine 结束。

### 备份与恢复

- **备份** [`(*DB).Backup`](../../internal/platform/store/backup.go)：
  1. 确认目标目录不含 `manifest.json` 与 `armari.db`，通过 `AcquireBackupLock()` 获取 `<dataDir>/backup.lock` 共享锁（覆盖快照至文件复制结束），并用 `os.OpenRoot` 约束目标目录写入边界。
  2. 调用 [`(*DB).Snapshot`](../../internal/platform/store/store.go)（`VACUUM INTO`）生成一致性快照，随后 [`cleanBackupSnapshot`](../../internal/platform/store/backup.go) 在 `journal_mode=DELETE` 下清空派生数据表（`paper_embeddings`、`embeddings`、`embedding_models`、`extractions`、`paper_body_fts`、`chunk_fts`、`paper_fts`、`paper_docs`、`chunks`、`refs`、`parsed_docs`、`sched_jobs`、`river_job`、`cloud_parse_jobs`、`pending_file_deletes` 等）并清除 `settings` 中运行时调度器水位键（`scheduler.state.%`）后执行 `VACUUM`，保留全部用户数据（含 `notes`、`annotations`、`extraction_edits`、`extraction_schemas`、`settings`、`meta`）。随后 [`verifySnapshotIntegrity`](../../internal/platform/store/backup.go) 运行 `PRAGMA integrity_check`、`PRAGMA foreign_key_check` 与业务不变量检查（如 `collections` 父子环、`attachments` 路径/类型/大小校验）；发现问题时仍保留完整备份目录供救援，但将 `Verification.OK` 置为 `false`、累计 `Verification.Errors` 并在 `Verification.Diagnostics` 记录详情。
  3. 计算清理后快照的 SHA-256 与大小，逐条处理快照 `attachments`：`managed` 附件通过 `os.OpenRoot(LibraryDir)` 受限读取；`linked` 附件在 `IncludeLinked=true` 时校验 `attachment_id` 路径分量后从其外部路径读取并复制到 `files/linked/<id>/`；`state='remote'` 记为 `skipped_remote`。
  4. 原子写入 `manifest.json`。
  5. **缺失文件只是警告**（“记入报告”）：受管（或 `IncludeLinked` 的）文件在磁盘上不存在时，条目记为 `status=missing`、`Verification.Missing++`，`Verification.OK` 保持 `true`，备份照常成功。内容与索引哈希不符（用户改过文件）的文件按现状复制，条目记为 `status=changed`（`copied=true`，`ExpectedSHA256` 与 `ActualSHA256` 都记录），计入 `Verification.Changed`，同样不失败（“校验不过的记入报告”）。复制错误、快照完整性问题仍使 `OK=false`。
  6. **备份目标目录必须尚不存在**（`armari backup`、桌面与 resident 同）：`Backup` 用独占 `os.Mkdir` 创建它（缺失的父目录会补建），目录已存在就报错且不碰它。因此本次运行拥有整个目录，失败（返回错误，或结果 `OK=false` 时由 [`CleanupFailedBackup`](../../internal/platform/store/backup.go) 调用）时整个删除；并发备份不会共用、互删目录。桌面默认名 `newBackupDir` 冲突时加数字后缀。目标已含 `manifest.json`/`armari.db` 同样被拒绝。
  7. 只有“打开源文件失败且为不存在”才记 `missing`；目标侧（临时文件、同步、改名）任何错误都是 `status=error`、`OK=false`。当至少有一个“应当存在”的受管文件（行状态不是 `missing`）且这些文件全部打不开、0 个复制成功时整个备份失败并清理（多半是文件库所在磁盘没挂载）；行状态已是 `missing` 的文件不计入“应当存在”，只有这类文件的库可以正常备份。
  8. `changed` 条目的 `ActualSHA256` 只由 `manifest.json` 记录，不在快照库里另有锚点：能挡住位腐烂和备份后误改，挡不住同时改文件和 JSON 的蓄意操作（本威胁模型可接受）。
- **恢复** [`Restore`](../../internal/platform/store/backup.go)：
  1. 通过 [`SameDirectoryStatus`](../../internal/platform/store/backup.go) / [`SameDirectory`](../../internal/platform/store/backup.go)（基于 `os.SameFile` 判同；双方目录均尚未创建时检查最深既有祖先的 `os.SameFile` 与只读大小写敏感探针，若空祖先无磁盘证据，[`SameDirectoryStatus`](../../internal/platform/store/backup.go) 返回 `(false, false, nil)` 而 [`SameDirectory`](../../internal/platform/store/backup.go) 返回 [`ErrDirectoryIdentityUnknown`](../../internal/platform/store/backup.go)，绝不按 `GOOS` 臆测；遇文件或 I/O 错误直接向上返回）校验目标 `newDataDir` 与 `LibraryDir` 均不与 `RestoreOptions.ActiveDataDir`、`ActiveLibraryDir`、`RejectLibraryDirs` 同目录或交叉冲突（包括大小写别名与符号链接）。创建目标目录后，若预检曾遇到身份未知，会在加锁和暂存前再次调用 [`SameDirectory`](../../internal/platform/store/backup.go) 基于真实已建目录复核（拒绝时回滚本次新建空目录），冲突返回 `ErrSameDataDir` / `ErrSameLibraryDir`。
  2. 通过 `os.OpenRoot` 打开备份目录，由 [`loadAndVerifyManifest`](../../internal/platform/store/backup.go) 校验 `manifest.json` 与 `manifest.SchemaFingerprint`（缺失或与当前结构指纹不匹配时立即返回 `ErrSchemaMismatch`）、核对 `armari.db` 哈希与大小、运行 [`verifySnapshotIntegrity`](../../internal/platform/store/backup.go)（`integrity_check`、`foreign_key_check`、业务不变量），并读取快照内 `meta.schema_fingerprint`、`meta.schema_version` 与 `attachments` 表，逐项核对结构指纹一致、ID 集合完整性（无漏项、无重复）、`paper_id`、`link_mode`、`path`、SHA-256、大小及 `Copied` 语义。
  3. 在 `newDataDir` 获取独占锁，以 `os.OpenRoot` 约束 `newDataDir` 与 `LibraryDir`。
  4. 在 `<newDataDir>/.restore-staging/` 中暂存数据库，并用线性追加日志 `journal.jsonl`（头记录绑定 `BackupDBSHA256`、`BackupCreated` 与规范化 `TargetLibraryDir` 身份，每 32 条批量 `Sync`，`IncludeLinked` 转换路径分配时立即同步落盘，耐受尾部残缺行）记录复制进度；若切换了目标文件库目录或备份版本则自动重置暂存状态。
  5. 附件复制到目标 `LibraryDir` 时先写入临时文件并校验 SHA-256 与大小再通过 `Link`（不支持硬链接时原子 `O_CREATE|O_EXCL` 创建目标后立即抓取其平台文件身份 [`PublishFileIdentity`](../../internal/platform/store/publish_claim.go) 连同 `publish_pending: true` 刷入 `journal.jsonl` 再拷贝字节）不覆盖发布：目标已存在时仅复用哈希与大小完全一致的普通文件，或仅在恢复进度日志携带有效 `publish_file` 身份且 [`VerifyAndRemoveClaimedPartialInRoot`](../../internal/platform/store/publish_claim.go) 核验同卷同文件号、非符号链接及零字节创建时间戳/源前缀字节一致时清理自身半成品后重试；证据不足或目标被替换/篡改时保留既有文件并返回 `ErrAttachmentConflict`；失败清理仅删除本次创建且成功清除认领的临时/目标文件。未随备份复制的 `linked` 附件按磁盘实际存在性、大小与 SHA-256 复核（缺失标 `missing`，内容变更标 `changed`，一致保持/更新为 `ok`）。
  6. 全部附件就绪并刷盘进度日志后，以 `journal_mode=DELETE` 在单事务内对暂存库：清空  派生表并清除 `scheduler.state.%` 键、写入 `settings['restore.needs_rebuild'] = '1'` 与目标 `settings['library_dir'] = json(absLibDir)`（保证恢复库不再引用源文件库）、更新转换后的 `managed` 路径与核验后的 `linked` 状态（保留 `state='remote'`），提交并关闭暂存库后，原子 `Rename` 发布为 `<newDataDir>/armari.db` 并删除 `.restore-staging/`。
- **恢复与缺失文件**：`loadAndVerifyManifest` 接受 `Verification.Missing>0`，条目须为 `copied=false, status=missing` 且 `Verification.Missing` 与逐条计数一致；`Restore` 不复制这些文件，并把对应 `attachments.state` 置为 `missing`（之后可由文件检查重新关联）。`status=changed` 条目按 `ActualSHA256/ActualSize` 校验备份内的副本（备份后被篡改仍被拒绝），恢复后行状态为 `changed`（与 `check_files` 一致，行内 sha256 保持原值）。真实损坏（`Mismatch`/`Errors`、存在文件的哈希不符、坏库）仍被拒绝。测试见 [backup_missing_test.go](../../internal/platform/store/backup_missing_test.go)。
- **CLI 入口与 [`Restore`](../../internal/platform/store/restore.go)**：
  - 备份与恢复均由 `internal/transport/cli`（`armari backup <目录>` / `armari restore <备份目录> <新数据目录>`）经 `resident` 守护进程或进程内调用 [`(*DB).Backup`](../../internal/platform/store/backup.go) 与 [`Restore`](../../internal/platform/store/restore.go) 完成；恢复省略库目录时默认恢复至 `<new-data-dir>/library`，并传入 `ActiveDataDir` / `ActiveLibraryDir` 做 [`SameDirectory`](../../internal/platform/store/backup.go) 同/跨角色防重校验。

备份与恢复会清空机器本地的瞬时表：除 `derivedTables` 里的派生表外还有 `pending_file_deletes` 和 `sync_materialization_journal`（后者记录本机暂存目录，换机器恢复后重放会指向不存在或别人的目录）；清空前，有待落盘日志的远端的同步游标（`remotes.last_sync_rev`、`sync_webdav_state`、`meta` 的 `sync:git_imported_rev:<远端 ID>`）一并重置，恢复后的库会重新拉取而不是把未落盘的文件当成已同步。`DB.RLockLibraryRoot` / `LockLibraryRoot` 是进程内的库根读写守卫：导入在“读库根 → 暂存 → 提交 → 发布 → 删除源文件”期间持读锁，库根迁移（`files.MigrateManagedLibraryFiles*`、`SwitchManagedLibraryFiles`）全程持写锁（迁移期间新的导入会阻塞等待，在途导入先完成），因此导入不会把文件落在已被迁移快照的旧库根里。`attachment.import`、`attachment.convert`、开放获取全文抓取等其他写入托管文件的路径目前没有接入该守卫。

## 状态转换

- **恢复暂存与重试**：中断发生在发布 `armari.db` 之前时，`<newDataDir>/armari.db` 尚未出现；再次执行相同 `Restore` 会读取 `.restore-staging/journal.jsonl`（若目标 `LibraryDir` 身份或备份改变则自动重置），跳过或复用已完成且校验通过的文件，避免为已转换的 `linked` 附件重复分配 `-2` 文件名。
- **重建标记的幂等消费**：
  - `Restore` 在发布前写入 `settings['restore.needs_rebuild'] = '1'`。
  - 下游调用方（如 `pipeline`）可通过 [`(*DB).NeedsRebuild`](../../internal/platform/store/store.go) 查询，并通过 [`(*DB).ConsumeRebuildFlag`](../../internal/platform/store/store.go) 在单个写事务内读取标记、排入重建任务并将值置为 `'0'`。回调失败会回滚事务并保留 `'1'`；消费成功后重复调用为空操作。

## 重要约束

- **不自动删改不兼容库**：遇到结构指纹不匹配或缺失的数据库/备份时仅返回 `ErrSchemaMismatch`，程序绝不自动删除、改名或覆盖既有数据库文件或目录。
- **路径与 ID 安全**：`managed` 源目录、备份目录与恢复目录全部通过 `os.OpenRoot` 访问，阻断库内符号链接逃逸；作为路径分量的 `attachment_id` 与 `paper_id` 经 [`validatePathComponent`](../../internal/platform/store/backup.go) 校验；`linked` 源文件保留允许外部绝对路径的语义。
- **库 UUID**：建库时 [`initSchema`](../../internal/platform/store/migrate.go) 在 `meta.library_uuid` 写入一个 UUIDv7，之后不再改；它在库数据库内，所以随备份走，恢复出来的副本带着原库的 UUID（`TestRestoreKeepsLibraryUUID`）。[`(*DB).LibraryUUID`](../../internal/platform/store/library_uuid.go) 读取它，缺失返回 `ErrSchemaMismatch`（旧开发库按 1.0 前规则删数据目录重建）；[`(*DB).CheckLibraryUUID`](../../internal/platform/store/library_uuid.go) 只读比对，不符返回 `ErrLibraryMismatch`（空绑定 UUID 也算不符）。比对由调用方做：`resident.Host.openLibraryAt`（在只读句柄上，拒绝时不写库）与 `wire.VerifyLibraryBinding`。与同步用的 `meta.sync_library_id` 是两回事，互不影响。
- **纯 Go 与跨平台**：全程 `CGO_ENABLED=0`（除 `make race` 需要 `CGO_ENABLED=1`），覆盖 macOS、Linux、Windows 的 `go vet`。

### 常驻进程如何调用恢复

`resident.Host.HandleResidentRestore` 把当前设备 `device.db` 里**所有**库绑定（附件目录与数据库所在目录）连同所选库的目录一并作为 `RejectLibraryDirs` 传入 `Restore`，所以恢复副本不可能与任何已绑定库共用目录（否则清空副本回收站会删掉别的库的 PDF）。恢复写入的 `settings.library_dir` 由未绑定库首次打开时消费：`wire.ensureDeviceLibraryBinding` 在没有显式 `--library-dir` 覆盖时用它创建设备绑定（优先于环境变量与平台默认目录）；`armari serve` 不再把平台默认目录当作显式覆盖传入。

## 失败时的行为

- 源库不存在或未初始化：`OpenExisting` 返回 `ErrStoreNotFound`，不创建目录/锁/数据库。
- 结构指纹缺失或不匹配：`Open`、`OpenExisting` 与 `Restore` 返回 `ErrSchemaMismatch`，不改写源库、备份与目标目录。
- 锁冲突：返回包装了 `ErrLockBusy` 的错误。
- 清单/快照核对失败（含 `integrity_check`、`foreign_key_check`、业务不变量）、目录身份冲突（`ErrSameLibraryDir` / `ErrSameDataDir`）、附件冲突或符号链接逃逸：拒绝恢复并保持既有目标文件逐字节不变；恢复中断时保留 `.restore-staging/` 供原命令重试，不暴露半成品 `armari.db`。

## 验证命令

```sh
CGO_ENABLED=0 go test -count=1 ./internal/platform/store
CGO_ENABLED=1 go test -race -count=1 ./internal/platform/store
make check
```
