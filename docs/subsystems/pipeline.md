# 流水线（pipeline）

负责后台处理阶段：作业种类与负载类型、River 阶段 worker，以及阶段使用的补丁应用、向量缓存增量与嵌入复用逻辑。组合根（`app/wire`）只提供 `Deps`，`platform/sched` 只提供与业务无关的 River 机制。

## 职责与边界

- **所属包**：`internal/app/pipeline`（[doc.go](../../internal/app/pipeline/doc.go)）。
- **作业种类与负载**：[jobs.go](../../internal/app/pipeline/jobs.go) 定义 `Kind*` 常量、各 `*JobArgs`（`identify`、`scrape`、`fetch_pdf`、`parse.*`、`embed`、`extract`、`check_files`、`trash_purge`、`rebuild_index`、`rematch_refs`、`reconcile_embed`、`subscription_*`、`graph_expand`、`preprint_recheck`、`retraction_check`、`sync`、`import_zotero`）以及统一的 [`BuildJobArgs`](../../internal/app/pipeline/jobs.go)（`ops`、`wire` 共用）。[`EnqueueRematchRefsTx`](../../internal/app/pipeline/rematch.go) 合并 `rematch_refs` 触发。
- **阶段与依赖**：阶段是 [`Deps`](../../internal/app/pipeline/deps.go) 的方法。`Deps` 持有数据库、调度器、`library.Store`、订阅、隐私、抽取、服务管理器、PDF 抓取器等句柄，以及 [`Host`](../../internal/app/pipeline/deps.go) 接口：库目录、通知器、搜索器、向量缓存、嵌入模型状态、LLM、抓取器构造与文件名模板这些仍由 `app/wire` 的 `Container` 拥有的状态。[`Stages`](../../internal/app/pipeline/stage_workers.go) 在每个作业开始时重新取得 `Deps`，因此运行期重配置（如 `Container.PDFFetcher`）立即生效；`Stages.Register` 注册各个阶段 worker，`Run*` 方法供测试直接驱动。
- **阶段文件**：[identify_scrape.go](../../internal/app/pipeline/identify_scrape.go)、[fetch_parse.go](../../internal/app/pipeline/fetch_parse.go)、[chunk_extract.go](../../internal/app/pipeline/chunk_extract.go)、[maintenance.go](../../internal/app/pipeline/maintenance.go)（含订阅刷新）、[subscription_schedule.go](../../internal/app/pipeline/subscription_schedule.go)、[preprint_recheck.go](../../internal/app/pipeline/preprint_recheck.go)、[retraction_check.go](../../internal/app/pipeline/retraction_check.go)；辅助：[`VecDelta`](../../internal/app/pipeline/vec_delta.go)、[patch_applier.go](../../internal/app/pipeline/patch_applier.go)、[refs.go](../../internal/app/pipeline/refs.go)。
- **仍在 `app/wire`**：`embed`/`reconcile_embed` worker 与嵌入模型切换状态机（受 `Container.mu` 保护）、`graph_expand`、`sync`、`import_zotero` worker；`pipelineHost`（[pipeline_host.go](../../internal/app/wire/pipeline_host.go)）把这些状态暴露给阶段。

## 约束

- 阶段在 `CompleteTx` / `RunFencedPaperTx` 的栅栏事务内落库并排入下游作业（见 [sched.md](sched.md)）。
- `pipeline` 不 import `app/wire`、`app/ops`；`platform/sched` 不 import `pipeline`。

## 内置模型缺失时不排入 embed 作业

内置 embedding 模型未安装时（[`builtinEmbedModelMissing`](../../internal/app/wire/embed_builtin_helpers.go)，读取 `configureEmbedderLocked` 缓存的“缺失模型名”，并与当前配置快照（内存）比对：切换提供方/模型立即生效，过期缓存不会压制入队；不碰模型目录），批注/引用键编辑（`wireOpsJobEnqueuer.EnqueueEmbedTx`）和流水线阶段（`pipelineHost.EnqueueEmbedTx`）不再排入必然以 `skipped (model not installed)` 结束的 embed 作业，避免作业列表被刷屏。模型安装后由 `enqueueMissingEmbedJobs`（model manager 与 `configureEmbedderLocked`）按“缺少向量”回填全部论文，不依赖已跳过的作业；陈旧向量（论文标题/摘要/一级标题输入哈希变化）同样由回填重嵌。已知空隙：与安装并发的编辑事务若在文件落盘前判断为“缺失”、却在回填读快照之后提交，会漏到下次重配置或重启才补上；标志过期则退回“入队后跳过”。（测试 `TestEmbedNotQueuedWhileBuiltinModelMissingAndBackfilledAfterInstall`）。

## 空转的周期作业不入队

`wire.initScheduler` 里 `reconcile_embed` 与 `subscription_schedule` 两个 River 周期作业的构造函数在“无事可做”时返回 `nil`（River 跳过插入）：没有到期订阅（`subscriptionScheduleHasWork`），或没有嵌入器 / 没有缺嵌入或过期分块的论文（`reconcileEmbedHasWork`）。调度器本身仍与作业种类无关（archtest 规则 7）。空闲库不再在作业面板里每分钟刷一行。未做“默认隐藏已完成的维护作业”的过滤：入队侧已消除噪音，且需要改 `job.list` 契约。

`reconcile_embed` 的空闲检查 [`anyEmbedWorkSQL`](../../internal/app/wire/embed_models.go) 不再逐篇查询：用一条查询列出候选条目及其当前 `config_gen` 的 disposition 指纹（空闲时无行，只花一次查询；有候选缺 disposition 即返回有事可做）；只有当所有候选都带有 disposition 时，才再做一次分块扫描核对输入指纹。语义与 `papersMissingEmbeddingsSQL`（入队路径，共用 `embedCandidatePapersSQL`）一致，由 `TestAnyEmbedWorkMatchesPerPaperScan` 对照；隐私阻断的远端嵌入器使检查直接跳过（`TestReconcileEmbedIdleCheckSkippedWhenPrivacyBlocksRemoteEmbedder`）。

## 验证

`go test ./internal/app/pipeline/ ./internal/app/wire/`；`deps_test.go` 用真实 SQLite 与假 `Host` 在没有 `Container` 的情况下驱动 `Deps`。

## paddleocr：解析车道与参考文献保护

- **本机与远程解析分车道**：`parse.grobid` 与 `parse.layout` 在 [`enqueueExternalParsersTx`](../../internal/app/pipeline/identify_scrape.go) 入队时，按服务状态选车道：云模式或非回环地址的服务走 `parse_remote`（默认 4 个并发，等网络），其余走 `parse`（默认 2 个，吃本机 CPU）。版面解析作业实际运行时才选解析器（MinerU、PaddleOCR、Docling 取第一个已启用且可用的），入队时用同样的顺序取第一个已启用的服务来决定车道，所以两处顺序要一致（`layoutServices`）。入队之后改了服务配置，已排队的作业留在原车道，不迁移。
- **只有原文的参考文献不覆盖已解析的**：[`saveParsedRefsTx`](../../internal/app/pipeline/refs.go) 对 `ParseOutput.RefsRawOnly`（PaddleOCR）的引用，在论文已有带标题或作者的引用时跳过，因为 `library.SaveParsedRefsTx` 会整体替换该论文的 `refs`。GROBID 的结构化引用仍然替换一切。
- **车道的唯一入口**：[`Deps.JobLaneOpts`](../../internal/app/pipeline/identify_scrape.go) 是挑车道的唯一地方；自动入队与手动、CLI、MCP 的 `SchedJobBackend.EnqueueJobTx`（经 `Lane` 回调）都用它。版面作业的车道跟随“第一个已启用且可用的”解析器（与阶段自己的选择一致），都不可用时取第一个已启用的。车道在入队时固定。
- **远程并发真正生效**：解析提供方的槽位池 `parse:<kind>` 默认只有 1 个槽。云或非回环的提供方在每次取槽时把上限设为 `parse_remote` 车道的宽度（[`parseSlotLimit`](../../internal/app/pipeline/fetch_parse.go)），本机提供方保持 1。取槽最多等 20 秒；等不到就 `DeferError`（不消耗尝试次数）把车道的 worker 还回去，所以排队不会耗掉作业 35 分钟的超时。
- **单份 PDF 的版面重解析**：`attachment.parse` 对一份 PDF 手动排入 `parse.layout`（[attachment_parse.go](../../internal/app/ops/attachment_parse.go)）。解析器选择由 [`Deps.LayoutService`](../../internal/app/pipeline/fetch_parse.go) 给出（阶段运行时用的就是它：MinerU、PaddleOCR、Docling 取第一个已启用且可用的），入队前在 wire 里再过一次与作业相同的 `CheckSendAllowed`，所以云服务未批准、私密论文发往非回环服务都会在入队前被拒，不会产生被跳过的作业。`dryRun` 只返回选中的服务与是否外发。只接受扫描件：`has_text_layer` 为真的 PDF 与非 PDF 附件一律 `invalidArgument`（含 `dryRun`）。选中的服务写进作业载荷的 `parser`，作业用 [`Deps.LayoutServiceFor`](../../internal/app/pipeline/fetch_parse.go) 按它取服务并在运行时再过隐私检查；被钉住的服务不可用时作业被跳过，不会改用另一个服务（否则“外发”提示与实际去向会不一致）。没有钉住（`parser` 为空或旧值 `layout`）的作业仍按  顺序选第一个可用的。手动入队清除该论文的取消标记，去重键带时间，不会被先前已完成或被跳过的同一份 PDF 的作业吞掉；仍排队中的相同作业由调度器按参数去重。

## 云解析续传与等待发布

- **远端任务 ID 落库**：MinerU 云与 AI Studio 在 PDF 上传成功后，用 [`cloudResumeStore`](../../internal/app/pipeline/cloud_resume.go)（经 `Deps.resumeStore()` 写进两个云配置的 `Resume`）把远端 batch/job id 写进 `cloud_parse_jobs`。键是引擎（MinerU 含模型；PaddleOCR 用 `ConfigHash`）+ token 指纹（sha256 前 4 字节，换账号不会续用旧账号的任务）+ 文件 SHA-256；7 天未用即忽略并在下次保存时清理；备份把它当派生表清空。重试时解析器读到 id 就直接继续轮询，不再上传、不再计费；只有对“续传的 id”，远端报找不到（HTTP 404、MinerU `-60012`）才丢弃并重新上传一次，新建任务的 404 仍按瞬时错误继续轮询。结果取回、终态失败或超时后清除 id。
- **隐私暂停**：轮询中被隐私层拒绝（切到离线、撤销批准）时，解析器立刻停止（不再耗到作业超时），返回 `parse.ErrCloudResumePending` 并保留 id；`runParseWithParser` 把它转成 2 分钟的 `DeferError`（不消耗尝试次数）。若此时作业上下文已超时或取消，则按超时（最终）或取消处理，不算暂停。**不会在离线期间自动续传**：到期再跑时作业开头的 `CheckSendAllowed` 仍不允许就把作业跳过（`SkipError`），id 留在库里；允许发送后由用户手动重新排队，作业即续传同一个任务，不再上传。
- **等待发布**：`runParseWithParser` 打开文件前，若托管附件的最终路径不存在而 `<path>.armari-pending` 存在，就自己调用 `files.CheckAndUpdateAttachment`（校验哈希并完成发布重命名），不论 pending 文件多旧、也不等定时检查；校验失败（哈希不符）时文件仍缺失，解析照旧失败。identify 本来就容忍文件缺失，未改。
