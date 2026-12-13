# library 子系统

文献库核心领域层，负责条目、作者、标签、文件夹、笔记、智能过滤器、查询列表、全文索引同步、引用键生命周期、回收站以及去重与合并。

## 职责与边界

- **所属包**：`internal/domain/library`（查询语法解析与编译位于子包 `internal/domain/library/query`）。
- **依赖方向**：只依赖 `*store.DB`（`internal/platform/store`）、`internal/domain/ftsindex`、`internal/domain/library/query`、`internal/domain/cite`、`internal/domain/ident` 与 `internal/domain/model`，不引入 `mygo`。
- **事务与文件边界**：所有写操作通过 `*store.DB.WithTx` 在单写连接事务内完成；**不直接删除磁盘上的附件文件**——回收站清理仅删除数据库记录并返回 `managed` 附件相对路径，由 `internal/domain/files` 执行物理删除。

## 数据的唯一来源

| 数据 | 唯一来源 | 说明 |
|---|---|---|
| 条目及关联关系 | SQLite `papers`、`creators`、`paper_creators`、`tags`、`paper_tags`、`collections`、`collection_papers`、`notes`、`smart_filters`、`annotations` | 见 [migrations/0001_init.sql](../../migrations/0001_init.sql)；`tags`/`collections`/`smart_filters`/`annotations` 含 `revision` 乐观锁与自动递增触发器；`papers`/`notes`/`paper_tags`/`collection_papers` 含 `origin` 溯源列；`smart_filters` 含层级 `parent_id` |
| 条目全文索引 | `paper_fts`（无内容 FTS5 表，rowid 等于 `papers.seq`） | 内容由 Go 在写事务内调用 `ftsindex` 同步或重建 |
| 字段锁定状态 | `papers.field_sources`（JSON 映射，`field -> source`） | 值为 `"user"` 表示用户锁定；外部元数据重抓取可配合 `ResetExternalFields` 清除未锁定外部字段与自动标签 |
| 疑似重复标记 | `papers.extra["suspected_duplicates"]` | 候选重复条目 ID 列表 |
| 附件路径唯一约束 | `attachments_path`（`UNIQUE INDEX ON attachments(path)`） | 防止同路径并发或重复入库冲突；单事务附件入库前先原子 fsync + rename 落盘，失败删除已放文件 |

## 主要运行路径

- **仓储读写与字段锁定**（[papers.go](../../internal/domain/library/papers.go)）：
  - `Store.CreatePaper` / `Store.CreatePaperTx` / `Store.CreatePaperWithOriginTx`：分配 UUIDv7 `id` 与单调整数 `seq`，记录条目 `origin`（默认 `"user"`；`paper.create`、`import.file`、`import.identifier` 与 `import.bibliography` 传入调用方溯源如 `"mcp:<client>"`），归一化 `doi` / `arxiv_id`（版本号存入 `extra.arxiv_version`），写入关联 `creators`（按 `role` 顺序编号 `position`）、`tags`、`collections`，并在 `deleted_at IS NULL` 时同步 `paper_fts`。
  - `Store.UpdatePaper` / `Store.UpdatePaperTx`：用户编辑入口，通过 `PaperUpdate` 更新字段（支持 `ExtraPatch` 做 RFC 7396 Merge Patch），并将编辑过的元数据字段在 `field_sources` 中设为 `"user"`。
  - `Store.ApplyEnrichment` / `Store.ApplyEnrichmentTx`：补全入口，接受 `source` 与 `EnrichmentPatch`，跳过所有 `field_sources[field] == "user"` 的锁定字段；当 `ResetExternalFields = true` 时，先清空非 `"user"` 锁定的外部字段及纯 `'auto'` 来源标签再写入新值；支持通过 `EnrichmentPatch.FieldSources` 按字段记录逐字段来源（默认回落至 `source`，拒绝 `"user"`，修复 B-03）；`AutoTags` 以 `source = 'auto'` 写入，不降级已有的 `'user'` 标签。
- **Op 层统一编排**（`internal/app/ops`）：
  - `RegisterAll` 覆盖 `paper`、`attachment`、`import`、`tag`、`collection`、`smart-filter`、`note`、`annotation`、`annotation-template`、`reference` 与 `metadata` 全部 11 组领域操作（68 个 op），并通过 `op.RunIdempotentProjected`、小接口 [`JobEnqueuer`](../../internal/app/ops/common.go)（由 [`Container.OpsJobEnqueuer()`](../../internal/app/wire/ops_enqueuer.go) 实现）与 `*Tx` 领域原语将数据库写入、`chunk.Replace*Tx`、任务入队与幂等回执统一纳入单一 SQLite 写事务（E-05 / A-06）。
  - 任务路由与调度接入（R1d 已合入 `main`，与 R2c 解耦边界）：`ops` 仅通过 `JobEnqueuer`（`EnqueueEmbedTx`、`EnqueueRematchRefsTx`、`ClearPaperCancelTx`、`EnqueueTx`）入队与清理取消标记；`wire.Container.OpsJobEnqueuer()` 现将 `embed` 写入 River `sched`（遇到 `sched.ErrCanceled` 时静默跳过而不使业务写入失败，`paper.restore` 显式调用 `ClearPaperCancelTx` 清除取消标记），将 `rematch_refs`（不带 `paper_id`）及 `identify`/`scrape`/`fetch_pdf`/`parse.builtin` 写入 `pipeline.Queue` 留待 `r2c` 迁移；未知 River 任务类型以 `errors.As(..., **river.UnknownJobKindError)` 映射为 `CodeNoExecutor`。
  - `import.file`（含 `moveSource`）、`attachment.import` 采用单事务核对与原子落盘：先检查幂等回执，再在 `attachments_path` 唯一索引保护下通过 `files.PrepareAttachmentWithInfo` 复制并 fsync 后原子重命名至最终目标路径；随后在单一写事务内写入附件元数据、入队 `parse.builtin` 与写入幂等回执，若事务失败或命中回执重放则清理本次落盘文件；事务提交后再对 `moveSource` 调用 `files.VerifyAndRemoveSource`（重验大小、mtime 纳秒与 SHA-256）；批导入子回执按规范化源路径分键以支持部分失败后继续断点续导（#5）。`attachment.{convert, relink, rename, check}` 均经 `*WithTx` 钩子将文件状态修改与回执置于单事务内。
  - 按过滤条件 / 全部 / 清空回收站执行的破坏性批写提交（`paper.delete`、`paper.restore`、`paper.purge` 的 `emptyTrash`/保留期清理、`tag.apply`、`collection.add`、`collection.remove` 等）强制校验服务端 `planToken`（显式 `IDs` 列表保持可选）；批写、标签、文件夹、`smart-filter.move` 与 `paper.merge` 均绑定目标修订指纹并在变化时返回 `CodePlanChanged`（#12）。其中 `smart-filter.move` 的 `dryRun=true` 全程在只读事务中执行（调用 `library.ValidateSmartFilterMoveQuery` 校验存在性、修订、目标父级与成环，零写入），返回移动前后祖先链查询、可见匹配条目计数（`beforeCount`/`afterCount`）与绑定目标修订及移动后查询的 `planToken`；`paper.list`、`paper.search` 与 `passage.search` 均支持传入 `smartFilterId` 由服务端沿祖先链展开查询（前端状态层 `src/features/library/state/library.ts` 同步直传 `smartFilterId`）。
  - `note.from-attachment` 支持将 Markdown 附件转换为笔记并保留原附件及 `extra.note_sources` 幂等映射。
- **全文索引维护与重建**（[fts.go](../../internal/domain/library/fts.go)）：
  - `syncPaperFTSTx` 在写入同一事务内聚合 `title`、`creators`（CJK 姓名同时输出 `family+given` 无空格形式以生成跨边界二元组）、`abstract`、`venue + venue_short`、`tags` 与 `notes`，对未删除条目调用 `ftsindex.ReplacePaper`，对软删除条目调用 `ftsindex.DeletePaper`。
  - 标签重命名（`Store.UpdateTag`）、标签删除（`Store.DeleteTag`）以及笔记增删改（`CreateNote` / `UpdateNote` / `DeleteNote`）均在同一事务内更新受影响条目的 `paper_fts`。
  - `Store.RebuildPaperFTS` / `Store.RebuildPaperFTSTx` 清空 `paper_fts` 并遍历 `deleted_at IS NULL` 条目重新调用 `ftsindex.InsertPaper` 写入，同时在同一事务内递增 `meta.paper_fts_gen`，使全库重建前签发的筛选/检索游标失效（`staleCursor`）。
- **列表与查询**（[list.go](../../internal/domain/library/list.go)）：
  - `Store.List` / `Store.ListTrash` / `Store.ListWithOptions` 调用 `query.Parse` → `query.Split` → `query.CompileFilter`，支持括号分组 `(...)`、通过 `ListOptions.ExtraQueries` 串联多段查询表达式（AND 合并，如智能过滤器祖先链）与 `"relevance"` 按 FTS BM25 相关性排序；检索词优先经 `ftsindex.TryMatchExpr` 编译为单条 FTS5 `MATCH`，遇到否定布尔分组或纯排除检索词（如 `tag:ml -survey`、`-(a OR b)`、`a OR -b`）时自动回退至 `ftsindex.CompileSQL`。
  - 列表投影返回展示所需的轻量字段及关联的 `Creators`、`Tags`、`Collections`、`Attachments` 和总数。
  - 智能过滤器通过 `CreateSmartFilter` / `CreateSmartFilterWithParentTx` / `GetSmartFilter` / `ListSmartFilters` / `PatchSmartFilterTx` / `MoveSmartFilterTx` / `DeleteSmartFilter` 管理，保存前验证查询语法，支持层级 `parent_id`、`expectedRevision` 乐观锁与成环检测（`ErrSmartFilterCycle`）。
- **标签、文件夹、笔记与批注**（[organize.go](../../internal/domain/library/organize.go)、[annotations.go](../../internal/domain/library/annotations.go)）：
  - `ListTagRecordsQuery` 与 `ListCollections` 统计 `deleted_at IS NULL` 的关联条目数；`*Tx` 与 `*WithOriginTx` / `Patch*Tx` 变体记录调用者 `origin` 溯源并供 `internal/app/ops` 在单一事务内执行。
  - `Store.MoveCollection` / `MoveCollectionWithRevTx` 沿 `parent_id` 链向上遍历至根节点，拒绝自引用或移入自身后代（返回 `ErrCollectionCycle`），`SmartFilter` 同理（返回 `ErrSmartFilterCycle`）。
  - `annotations.go` 提供与事务解耦的批注查询、创建/Merge-Patch 更新/删除（`*Tx` + `revision` 校验）、1-based 对外页码（落库仍为 0-based `page_index = page - 1`）、Markdown 导出与模板读写原语；批注写操作全部经由 `internal/app/ops/annotation.go` 统一执行，旧 `wire.AnnotationStore` 已移除。
- **参考文献匹配**（[refs.go](../../internal/domain/library/refs.go)、[wire/refs.go](../../internal/app/wire/refs.go)）：
  - `internal/domain/library/refs.go` 是全库唯一的参考文献匹配实现，提供 `SaveParsedRefsTx`、`RematchRefsTx` 以及供并发读取-短暂加锁写入两阶段重匹配使用的 `ComputeRefRematchDiffsQuery` 与 `ApplyRefDiffsTx`；`internal/app/wire/refs.go` 仅作为薄适配器调用上述原语。
  - 在按 DOI 或 arXiv ID 匹配活跃文献时，若同标识命中多篇活跃文献（>1 篇），标记为歧义并保持 `matched_paper_id = NULL`，不再 silently 绑定最旧一篇（B-10）；`reference.rematch` 及库写操作统一在写事务内入队已注册的 `rematch_refs`（`model.JobRematchRefs`）后台阶段执行，不阻塞写连接。
- **回收站**（[trash.go](../../internal/domain/library/trash.go)）：
  - `Store.SoftDeletePaper` / `SoftDeletePapers` 设置 `deleted_at` 并从 `paper_fts` 移除。
  - `Store.RestorePaper` 清除 `deleted_at` 并重新写入 `paper_fts`；若 `citation_key` 与现有活跃条目冲突，使用 `cite.Unique` 自动追加后缀避免违反 `papers_citekey` 唯一索引；同时检测候选重复并写入 `extra.suspected_duplicates`。
  - `Store.PurgeExpiredTrash`（默认 `DefaultTrashRetention = 30d`）、`PurgePaperTx`、`EmptyTrashTx` 永久删除数据库记录（同时清理 `paper_fts`、`chunk_fts` 与孤立 `creators`，并在同一事务内将不再被引用的 `managed` 路径写入 `pending_file_deletes`），并返回 `PurgeResult`（仅含 `link_mode = 'managed'` 的附件路径）。
- **去重与合并**（[dedupe.go](../../internal/domain/library/dedupe.go)）：
  - `Store.FindDuplicates` / `FindDuplicateCandidates` 按归一化 `doi`、归一化 `arxiv_id`（忽略版本号）、归一化标题（`NormalizeTitle`）+ 年份相差不超过 1 年查找候选重复。
  - `Store.NormalizeStoredCreators` / `NormalizeStoredCreatorsOnce`（[creators_normalize.go](../../internal/domain/library/creators_normalize.go)）：把已存的 `creators` 行重新过一遍 `model.NormalizeCreator`（全大写姓、倒置的机构名）。**只原地改名，绝不合并行**：`id` 与 `paper_creators` 不变——同步按 `role:ID` 识别作者，合并行会让各设备因持有的行不同而折叠到不同 id，三方合并后同一作者重复出现；只改名则各设备得到相同的 `(id, 姓名)`，合并无差异。受影响条目刷新 `paper_fts`；**不改 `papers.citation_key`**（键已存储）；不动 `papers.updated_at`（避免在同步合并中压过对端真实编辑）。幂等。`wire.Open` 在非只读容器打开后于后台 goroutine 里调用 `…Once`（[creators_maintenance.go](../../internal/app/wire/creators_maintenance.go)；不阻塞冷启动，`Close` 会取消并等待它），整个过程是一个写事务加 `meta[maint:creators_normalized:v1]` 标记，崩溃或取消则回滚、下次打开重试；`paper_creators(creator_id)` 索引使 1 万条目约 0.4 s（`TestNormalizeStoredCreatorsScalesTo10kPapers`，无索引时约 32 s）。`NormalizeCreator` 增加规则时递增标记的 `v1`。重复检测（`FindDuplicates`）只看 DOI、arXiv 与标题，与作者规范化无交互。同步影响见 [sync.md](sync.md)。
  - `Store.ResolveDuplicateDraft` / 包级函数 `ResolveDuplicateDraftTx`：已接入 `scrape` 阶段提交事务（`internal/app/pipeline/identify_scrape.go`）——在应用抓取补丁前记录草稿初始状态，补丁提交同一事务内执行查重；未编辑草稿命中同 DOI / arXiv ID 时自动将其附件改为 `role = 'supplement'`（同步迁移对应 `chunks.paper_id`、按目标条目当前标题经 `chunk.UpdatePaperTitleContentHashesTx` 重算 `content_hash`、在目标条目 `extra.supplement_notes` 记录 `"另一版本"`、在同一事务内为保留条目排入 `embed` 任务并跳过冗余 `fetch_pdf` 入队），同时收集草稿剩余非附件分块 ID 供提交后精确清理内存向量索引并删除草稿；若草稿已被用户编辑或存在多候选/标题命中，则保留双方并在 `extra.suspected_duplicates` 互标。
  - `Store.MergePapers`：在单个写事务内按 `MergeOptions` 检查 `extraction_edits` 同 `(schema_id, path)` 值冲突（未指定解决策略则返回 `*MergeConflictError`；支持 `dryRun` 预览与逐项 `keep`/`source` 裁决），将 `sourceID` 的附件（若 `keepID` 已有 `main` 则将 `sourceID` 的 `main` 降为 `supplement`，保留关联 `annotations` 与附件 `chunks`）、笔记及其 `kind = 'note'` chunks、标签（保留 `'user'` 来源与 `origin`）、文件夹归属（保留 `origin`）、`extraction_edits` 与双向 `refs` 迁入 `keepID`，随后删除 `sourceID`。
- **变化通知**（[library.go](../../internal/domain/library/library.go)）：
  - `Notifier.PapersChanged(ids []string)` 总是在 `WithTx` 成功提交之后调用，事务内和失败回滚时不触发。

## 状态转换

- **条目标题确认与引用键**：
  - `draft` / `needs_review`：允许无 `citation_key`。
  - 当 `status` 首次变为 `ok`（通过 `CreatePaper`、`UpdatePaper`、`ConfirmPaper` 或 `ApplyEnrichment`）且 `citation_key` 为空时，自动调用 `cite.GenerateKey` + `cite.Unique` 生成全库（活跃条目）唯一的引用键；之后元数据变化不再自动改写。
  - 支持 `RegenerateCitationKey` 按指定模板手动重新生成；用户手动编辑 `citation_key` 会锁定并检查活跃条目唯一性（冲突返回 `ErrDuplicateCitationKey`）。

## 重要约束

- `citations_key` 局部唯一索引 `papers_citekey` 仅覆盖 `citation_key IS NOT NULL AND deleted_at IS NULL`，因此空引用键必须以 SQL `NULL` 存入数据库。
- `attachments_one_main` 限制每篇条目至多一个 `role = 'main'` 附件，因此自动并入草稿附件和手动合并时必须将多余的 `main` 降级为 `supplement`。
- 标题+年份去重仅在双方年份均已知且差值 `<= 1`，或双方均无年份时匹配；仅一方缺失年份时不按标题+年份判重，以免误伤无年份草稿。

## 失败时的行为

- 输入校验失败返回包装 `ErrInvalidInput` 的错误；记录不存在返回 `ErrNotFound`；重名标签返回 `ErrAlreadyExists`；修订冲突返回 `ErrRevisionConflict`；文件夹成环返回 `ErrCollectionCycle`；智能过滤器成环返回 `ErrSmartFilterCycle`；合并提取编辑冲突返回 `*MergeConflictError`；引用键冲突返回 `ErrDuplicateCitationKey`；查询语法错误原样透传 `*query.SyntaxError`。
- 任一步骤在事务中失败时，`WithTx` 自动回滚，数据库与 `paper_fts` 保持原状，且不调用 `Notifier.PapersChanged`。

## 验证命令

```sh
CGO_ENABLED=0 go test -count=1 ./internal/domain/library/...
CGO_ENABLED=1 go test -race -count=1 ./internal/domain/library/...
make check
```

- **创作者规范化事件**：后台一次性规范化（`NormalizeStoredCreatorsOnce`）返回受影响的 `PaperIDs`，`wire` 容器按 ID 发布 `DomainPaper` 事件（私密论文的事件由总线保持本地），打开的库无需重开即可刷新。
- **`default` 的边界**：`ARMARI_LIBRARY_DIR` 只播种名为 `default` 的库；若 `default` 被删除后在新的未绑定数据目录重建，会再次取得该目录（或 `~/armari`），可能与改名后的旧默认库重合（既有行为）。`armari library init -L <名>` 未指定目录时落在该库自己的数据目录下的 `library/`。

## wizard 引入的建库路径

`armari library init` 与桌面首次启动向导共用 [`resident.InitLibrary`](../../internal/app/resident/library_init.go)（校验名称、规划布局、建库、写 `library_dir`、登记绑定、建附件目录；失败清理自己创建的库文件）。首个库的 `armari.db` 位于数据目录根（`PlaceInDataDir`），它即为默认库（不论名字）；桌面向导默认附件目录是 `~/armari`（Windows 为 `%USERPROFILE%\armari`；目标在 iCloud/OneDrive 等云同步位置时向导、`library init`/`library move`、`doctor` 警告，见 [`config.IsCloudSyncedDir`](../../internal/platform/config/cloudsync.go)），CLI 默认 `<库目录>/library`；`ARMARI_LIBRARY_DIR` 只播种默认库。附件目录先创建、失败回滚；库名不得含 `/`、`\\` 或为 `.`/`..`。

## 库 UUID 配对

库数据库的 `meta.library_uuid`（建库时写入，随备份走，见 [store](store.md)）必须等于 `device.db` 里该绑定的 `library_uuid`。`resident.InitLibrary` 与首次打开未绑定库（`wire.ensureDeviceLibraryBinding`）都用数据库自己的 UUID 登记绑定，所以恢复出来的副本带原库的 UUID 登记（与原库并存时 UUID 重复，令牌签发按  要求为重复 UUID 拒绝，需重新绑定）。

- **打开时核对**：`resident.Host` 在只读句柄上调用 [`wire.VerifyLibraryBinding`](../../internal/app/wire/container.go)，通过后才以读写方式打开；`wire.Open` 对已有绑定再核对一次。覆盖桌面、`armari serve`（含 `--library-dir`）、库切换与 CLI/MCP 转发，它们都经 `Host.openLibraryAt`。
- **不符**：返回 `errs.CodeConflict`（CLI 退出码 5，Details 链上是 `store.ErrLibraryMismatch`），不写库、不改绑定。默认库不符则宿主启动失败；非默认库被跳过并出现在 `/admin/status` 的 `unavailableLibraries`，`armari doctor` 据此报 `library_open` 失败。桌面默认库不符时弹阻断对话框（`libraryMismatchTitle` / `libraryMismatchMessage`，五种语言），只提供"显示数据目录"和"退出"，文案给出放回原文件、把对应备份恢复到新数据目录、或重新初始化数据目录三条出路（没有解绑命令）。`unavailableLibraries` 条目带 `code`，doctor 原样报告（不符为 `conflict`）。
- **缺 UUID**：库数据库没有 `library_uuid`（旧开发库）按 `schemaMismatch` 处理，按 1.0 前规则删数据目录重建；绑定的 UUID 为空时才由 `device.AdoptLibraryUUID` 补上数据库的 UUID，已有 UUID 永不被覆盖。
- **批注矩形校验**：`CreateAnnotationTx` 与 `PatchAnnotationTx` 经 `validateAnnotationRects` 拒绝非有限、负坐标、反向或零面积的 `[x1,y1,x2,y2]`（PDF 点，左上原点）。**不**检查矩形是否落在文字上：那需要 PDF 文本层，op 层没有；因此也没有 `--quote` 推导矩形（定位器的 `matchQuoteOnPage` 需要 `PageSource` 与附件文件路径，装配成本超出这里的范围）。

- **恢复目录被占用**：`Host.HandleResidentRestore` 遇 `store.ErrSameLibraryDir`/`ErrSameDataDir` 时返回 `invalidArgument`，信息指出占用该目录的库名并提示选择新目录（原错误仍在 Unwrap 链上）。CLI 不带 `-L` 解析稳定默认库、不跟随桌面当前库是的既定行为，无需改动。

## 库目录搬迁（`library.move`）

`MigrateManagedLibraryFilesWithHooks`（[migrate.go](../../internal/domain/files/migrate.go)）在数据库提交并核对新根之后，清理旧根：逐个删除已迁移的托管文件，`DeleteManagedFile` 同时删除搬空的论文目录和 `papers/<分片>/` 目录（保留 `papers/`），随后 `moveDerivedTree` 把 `derived/`（解析产物，`parsed_docs.artifact_dir` 相对库根）移到新根并删除搬空的旧目录。只删除自己刚链接或复制成功的文件和搬空的目录，用户自己放进库目录的文件不动；旧库根里已存在于新根的同名文件原样保留。
