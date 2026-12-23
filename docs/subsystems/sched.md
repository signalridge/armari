# River 后台任务调度器（sched）

负责基于 River（`github.com/riverqueue/river` v0.51.2）和 SQLite 驱动（`riversqlite`）的统一后台作业调度层、尝试号隔离、每文档串行、按论文取消、外部提供方限流池与合并进度事件。

自 R2c 起，全部 15 类流水线与后台维护阶段均已迁移至 `sched`，过渡包 `internal/domain/pipeline` 与遗留 `jobs`/`sched_dispositions` 表已删除。

## 职责与边界

- **所属包**：`internal/platform/sched`（[doc.go](../../internal/platform/sched/doc.go)）。sched 与业务作业种类无关：作业种类、负载类型与 `BuildJobArgs` 在 [`internal/app/pipeline`](pipeline.md)，archtest `TestSchedIsKindAgnostic` 强制 sched 只依赖 `platform/event`、`platform/store` 与仅用标准库的叶子包 `platform/retryafter`，且不实现 `river.JobArgs`。
- **核心类型与队列**：
  - 标准作业负载定义（[jobs.go](../../internal/app/pipeline/jobs.go)）与统一入队构造 [`BuildJobArgs`](../../internal/app/pipeline/jobs.go)：`identify`、`scrape`（按论文执行并支持 `Sources` 过滤）、`fetch_pdf`、`parse.builtin`、`parse.grobid`、`parse.layout`、`embed`、`extract`、`check_files`、`trash_purge`、`rebuild_index`、`rematch_refs`、`reconcile_embed`、`subscription_refresh`、`graph_expand`、`subscription_schedule`、`preprint_recheck`、`retraction_check`、`sync`、`import_zotero`。
  - [`DefaultQueues`](../../internal/platform/sched/types.go)：8 条车道对应各自并发上限（网络、解析、嵌入、LLM 各自独立）——`network`(3，`scrape`/`fetch_pdf`/`subscription_refresh`)、`graph`(2，`graph_expand`)、`import`(1，`import_zotero`：长时间用户导入独占一条车道，不再与 `sync` 一起占满维护车道的 2 个槽位而饿死定时维护；sched 只认车道名，种类到车道的映射仍在 pipeline `InsertOpts`)、`parse`(2，`identify`/`parse.*`，CPU 受限的本机解析)、`parse_remote`(4，同样的 `parse.grobid`/`parse.layout`，但解析在别的机器上：云解析器、局域网里的解析服务；它们只占网络等待，不占本机 CPU。种类到车道的映射在入队时按服务状态决定，见 [pipeline.md](pipeline.md) 与 [parse-external.md](parse-external.md))、`embed`(1)、`llm`(1)、`default` = 维护车道 `QueueMaintenance`(2，`rematch_refs`/`reconcile_embed`/`subscription_schedule`/`check_files`/`trash_purge`/`rebuild_index`/`preprint_recheck`/`retraction_check`/`sync`)。作业种类字符串与参数 JSON 不变；每个 worker 按种类注册，因此任何已配置的队列都能执行任何种类，旧版本留在 `network`/`parse` 队列里的 `graph_expand` 等行不迁移也照常执行（队列只增不删）。车道内由 River 按优先级排序（用户触发入队用 `PriorityHigh`/`PriorityInteractive`，排在后台批量之前，但不抢占已在运行的作业）。`parse` 与 `parse_remote` 的上限默认 2 与 4，可由 `runtime.parse_concurrency` 与 `runtime.parse_remote_concurrency`（1–16，设置页“解析速度”）调整；车道大小在 `sched.Open` 时确定，所以修改后需重启才生效（这两个键的 `reload` 是 `restart`）。其他车道上限仍为常量。电池节电（`shell/lifecycle.go`）仍只暂停 `parse` 与 `embed` 两条车道（`parse_remote` 不暂停：它主要是网络等待与上传，不耗本机 CPU）（只暂停解析与 embedding）；`import_zotero`（`import` 车道）、`rebuild_index`、`check_files`、`trash_purge`（维护车道）电池供电时不再被暂停，这是有意的行为变化。
  - [`Scheduler`](../../internal/platform/sched/sched.go)：封装 `*river.Client[*sql.Tx]` 与 [`fencedDriver`](../../internal/platform/sched/driver.go)（含事件驱动 [`eventListener`](../../internal/platform/sched/listener.go) 取代 `riversqlite` 50 ms 轮询，以及包装 `Begin`/`UnwrapExecutor` 的 `fencedExecutorTx` 确保休眠/重试/定时/周期/队列控制与按 `*sql.Tx` 暂存的 `store.DB.OnTxDone` 均在事务提交后立即唤醒），管理 `rivermigrate` 初始化、`RescueOnStartup` 崩溃回收、armari 单调认领代际 `claim_gen`（[`FenceTx`](../../internal/platform/sched/sched.go) / [`CompleteTx`](../../internal/platform/sched/sched.go)）、同事务入队（[`InsertTx`](../../internal/platform/sched/sched.go)，[`QueuedJobTx`](../../internal/platform/sched/enqueue.go) 供上层合并同类排队作业）、单作业取消（[`CancelJob`](../../internal/platform/sched/sched.go)）、按论文最终取消（[`CancelByPaper`](../../internal/platform/sched/sched.go)）、重试去重冲突检测（`ErrDuplicateActiveJob`，[`RetryJob`](../../internal/platform/sched/sched.go) / [`RetryByStatus`](../../internal/platform/sched/sched.go) / [`RequeueSkippedByKind`](../../internal/platform/sched/sched.go)）、持久化用户暂停状态 `settings['pipeline.paused']`（[`IsUserPaused`](../../internal/platform/sched/sched.go) / [`PauseAllQueues`](../../internal/platform/sched/sched.go) / [`ResumeAllQueues`](../../internal/platform/sched/sched.go)），以及统一 UI 状态映射 [`StateToUI`](../../internal/platform/sched/types.go) / [`UIStatusSQLClause`](../../internal/platform/sched/types.go) 与可见性过滤统计 [`StatsFiltered`](../../internal/platform/sched/sched.go)。
  - [`DocLocker`](../../internal/platform/sched/doclock.go)：进程内引用计数每文档互斥锁，保证同一 `doc_key` 同一时刻只执行一个任务，等待过程响应 `ctx.Done()`。
  - [`ProviderPool`](../../internal/platform/sched/limiter.go)：外部服务共享出站限流池（覆盖 `ollama`/`openai-compatible` 嵌入与 `/api/tags` 版本探测、`Container.EmbedQuery`、`scrape`、`fetch_pdf`、`subscription_refresh`、`parse.grobid`/`parse.layout`、`extract` 等），支持交互优先级（仅经 `SetInteractiveReserve` 选择加入的 AI 提供方：交互请求在上限之外多享一个预留槽位，不被占满上限的后台请求挡住；其余提供方保持严格上限）与 HTTP 429 后先暂停整池再释放槽位。
  - [`ProgressCoalescer`](../../internal/platform/sched/progress.go)：基于 `event.Bus` 的进度事件合并器，按批合并已提交事件并在每批 drain 时获取一次权威 `Stats` 快照（同时发布批量重试 `"retried"` 事件）。
- **接线层与操作层**：
  - 接线层（[embed_sched.go](../../internal/app/wire/embed_sched.go)、[stages.go](../../internal/app/pipeline/stages.go) / `stage_*.go` / [patch_applier.go](../../internal/app/pipeline/patch_applier.go)、[refs.go](../../internal/app/wire/refs.go)、[container.go](../../internal/app/wire/container.go) / [library_dir.go](../../internal/app/wire/library_dir.go) / [embed_models.go](../../internal/app/wire/embed_models.go)、[runtime.go](../../internal/app/wire/runtime.go)、[ops_enqueuer.go](../../internal/app/wire/ops_enqueuer.go)）：注册全部 20 个 River worker；[`Container.StartSched`](../../internal/app/wire/embed_sched.go) 启动调度器后在 `!IsUserPaused` 时调用 `ResumeAllQueues` 清除上次残留的非用户队列暂停；[`Container.StartRuntime`](../../internal/app/wire/runtime.go) 在桌面端与 `armari serve` 两个组合根统一启停 River、服务探测、数据库变化监听与 `event.DomainConfig` 热重载；各阶段使用泛型 [`completeTx`](../../internal/app/pipeline/stages.go) 在通过 `FenceTx` 的提交事务内原子落库并排入下游阶段（前置耗时解析/抓取/LLM 均在无写锁阶段准备完毕后在提交事务内写入）；[`notifyLibraryPapersChanged`](../../internal/app/wire/container.go) 异步入队 `rematch_refs`；[`Container.OpsJobEnqueuer`](../../internal/app/wire/ops_enqueuer.go) 实现 `ops.JobEnqueuer`（`EnqueueEmbedTx`、`EnqueueRematchRefsTx` 与统一经 `ops.SchedJobBackend` 的 `EnqueueTx`）。
  - 操作层（[job.go](../../internal/app/ops/job.go)）：[`SchedJobBackend`](../../internal/app/ops/job.go) 直接委托 `sched.ListJobs` / `sched.StatsFiltered` / `sched.GetJob` / `pipeline.BuildJobArgs`（负载解码错误映射为 `ErrInvalidArgument`），为 `job.*`、`index.rebuild`、`extract.run`、`scrape.run`（单篇支持短等返回 `jobId`+`jobIds`，多篇即时返回顺序一致的 `jobIds`+`paperIds`）与 `subscription.refresh` 提供后端。
  - 桌面与运行时（[lifecycle.go](../../internal/app/shell/lifecycle.go)、[`internal/app/resident/host.go`](../../internal/app/resident/host.go)）：统一通过 `Container.StartRuntime`（由 `resident.Host` 对每个打开的库调用，桌面与无头相同）启动 `sched`；启动由 `Container.StartSched` 清理遗留暂停，随后桌面端 `shell` 经 `HostOptions.RuntimeOptionsFor` 对每个库应用电池节电策略（仅暂停 `QueueParse` 与 `QueueEmbed`，不计入 `Stats.Paused`）。
- **边界**：
  - `internal/platform/sched` 不 import `mygo` 或任何领域包（`internal/domain/*`）。
  - `internal/domain/importer` 仅通过可选接口 `AtomicAttachmentEnqueuer` 解耦原子附件+入队，不直接依赖 `sched`。

## 数据的唯一来源

- **River 核心表**：`river_migration`、`river_job`、`river_leader`、`river_queue`、`river_notification`，由 `rivermigrate` 在非只读 [`Open`](../../internal/platform/sched/sched.go) 时自动创建与升级。注：`riversqlite` 以二进制 SQLite JSONB 存储 `river_job.args` 与 `river_job.errors`，原始 SQL 读取须包裹 `json(...)`。
- **armari 薄协调表**（[0001_init.sql](../../migrations/0001_init.sql)）：
  - `sched_jobs`：记录 `river_job_id` 对应的 `kind`、`paper_id`、`doc_key`、`dedupe_key`、`active_attempt`、单调 `claim_gen`、`error_class`、`skip_reason`、`canceled_at`。
  - `sched_paper_cancels`：记录被按论文整体取消的 `paper_id` 与 `canceled_at` 水位。
  - `sched_embed_dispositions`：记录嵌入终态不可恢复/需用户介入处置指纹。
  - `settings['pipeline.paused']`：记录用户主动暂停状态（`Stats.Paused` 唯一来源）。
- **派生数据来源标记**：`paper_docs` 维护 `body_hash` / `parser_version`，`paper_embeddings` 维护 `input_hash`。

## 主要运行路径

1. **导入到解析/补全/索引链路**：[`wireOpsJobEnqueuer.EnqueueTx`](../../internal/app/wire/ops_enqueuer.go) 同事务落盘附件并排入 `identify` 与 `parse.builtin`（`QueueParse`）；`identify` 提取标识符并在提交 `completeTx` 时原子写回 PDF 元数据/题录草稿并排入 `scrape` 与外部解析作业；`scrape` 按论文经由 `"scrape"` 池请求数据源，并在 `completeTx` 内原子写回元数据补丁并排入 `fetch_pdf`（标识符导入同样由 `scrape` 完成时按需排入 `fetch_pdf`，无需父子阻塞依赖）；`fetch_pdf` 下载后同事务入队解析；`parse.*` 在前置写完不可变产物后在 `completeTx` 事务内写入 `paper_docs`、`paper_body_fts`、`refs` 并排入 `embed`（`QueueEmbed`）。
2. **订阅刷新与按论文抓取**：`subscription.refresh` 与 `scrape.run` 分别入队 [`SubscriptionRefreshJobArgs`](../../internal/app/pipeline/jobs.go) 与按论文拆分的 [`ScrapeJobArgs`](../../internal/app/pipeline/jobs.go)；批量刷新按单条订阅分别获取/释放 `"scrape"` 池槽位并在持盾事务中持久化；两者均识别类型化 [`HTTPStatusError`](../../internal/domain/subscription/store.go) 429 并尊重 `Retry-After`。
3. **认领代际隔离与崩溃恢复**：[`RescueOnStartup`](../../internal/platform/sched/sched.go) 启动时回收崩溃遗留 `running` 行；[`fencedWorker`](../../internal/platform/sched/sched.go) 在 `beginClaim` 递增 `claim_gen` 并登记取消上下文；[`CompleteTx`](../../internal/platform/sched/sched.go) 在业务写入与下游入队前执行 [`FenceTx`](../../internal/platform/sched/sched.go)，保证过期或已取消尝试无法提交结果。
4. **后台引文重匹配**：[`Scheduler.EnqueueRematchRefsTx`](../../internal/platform/sched/sched.go) 在单写事务内将多次库变更合并为最多 1 条排队态 `rematch_refs`（允许在已有尝试 `running` 时再排队一条后续作业以避免漏算）。

## 状态转换

```text
  EnqueueTx ──► available ──► running (beginClaim: claim_gen += 1)
                    ▲            │
                    │            ├── CompleteTx (FenceTx claim_gen 通过) ──► completed
                    │            ├── SkipError ──► completed (sched_jobs.error_class='skipped')
                    │            ├── DeferError / 429 ──► scheduled (JobSnooze, attempt 不增, 下次 claim_gen += 1)
                    │            ├── TransientError / ctx cancel ──► retryable ──► available (指数退避)
                    │            ├── NeedsUser / Permanent / CancelJob / CancelByPaper ──► cancelled
                    │            └── Fenced Return ──► 丢弃写入，新认领不受影响
                    │
   RescueOnStartup ─┘
```

## 重要约束

- **单写连接**：`riversqlite` 与 `store.DB` 共用 `MaxOpenConns(1)`、`WAL` 与 `_txlock=immediate`；只读实例（`armari mcp`）禁止启动 worker 或运行 `rivermigrate`。
- **事件驱动唤醒与低待机开销**：[`fencedDriver`](../../internal/platform/sched/driver.go) 覆盖 `GetListener` 为事件驱动的 [`eventListener`](../../internal/platform/sched/listener.go)（取代 `riversqlite` 固定 50 ms 轮询），`DefaultFetchPollInterval` 与 `DefaultNotificationFallbackInterval` 均为 `30s` 作为外部写入兜底；进程内入队（`EnqueueTx`）、重试/重排（`RetryJob` / `RetryByStatus` / `RequeueSkippedByKind`）、队列控制通知（`NotifyMany`）、`JobSetStateIfRunningMany` 短延迟退避恢复为 `available`（[`scheduleDelayedQueueWake`](../../internal/platform/sched/sched.go)）及 `store.DB.OnTxDone` / `Scheduler.WithTx` 提交后均立即调用 [`Scheduler.NotifyWake`](../../internal/platform/sched/sched.go) 唤醒对应队列，绕过 River `insertNotifyLimiter` 突发冷却丢弃，空载待机下几乎不轮询 SQLite。
- **取消粒度**：[`CancelJob`](../../internal/platform/sched/sched.go) 仅取消指定作业本身（终态行不补写 `canceled_at`）；[`CancelByPaper`](../../internal/platform/sched/sched.go) 取消整篇论文的未终态作业并写入 `sched_paper_cancels`。对于进程内正运行的作业，两者的同步 `cancelActiveContexts` 取消路径会在同一写事务内清除对应的 `river_notification`（`river_control` `cancel`）出箱记录，避免异步轮询迟到而误杀随后重试的新尝试。
- **重试冲突保护与过期认领隔离**：[`RetryJob`](../../internal/platform/sched/sched.go)、[`RetryByStatus`](../../internal/platform/sched/sched.go) 与 [`RequeueSkippedByKind`](../../internal/platform/sched/sched.go) 拒绝重新激活与已有活跃作业共享 `dedupe_key` 的历史取消/失败作业（返回 `ErrDuplicateActiveJob`），并在同一事务内递增 `claim_gen` 且清理残留 `river_control` 取消通知；`finalizeClaimOutcome` 仅在作业仍处于 `running` 或 `cancelled` 时允许落盘结果，一旦作业已被重试回 `available` 则立即 fence 过期 worker。

## 失败时的行为

- **延期原因**：`DeferError` 的原因文本写入 `sched_jobs.skip_reason`（至多 500 字符）并在队列里显示（排队中的作业说明在等什么、何时重置），下次认领成功完成后清空。
- **Retry-After 上限**：所有由远程 `Retry-After` 触发的暂停、冷却与延期都以 1 小时为上限。解析统一在 [`platform/retryafter`](../../internal/platform/retryafter/retryafter.go)（`Parse` 已截断，`ParseUnclamped` 仅供需要先分类再暂停的调用方，如 OpenAlex 的日额度重置，且最多 366 天防溢出）；落点处再次截断以防别处漏网：`ProviderPool.Pause`、`DeferError`、`QuotaTracker.RecordRetryAfter`（持久化 `cooldown_until`）、站点限速器和 graph 的非额度 429。
- **批量重试的进度主体**：`RetryByStatus`、`RequeueSkippedByKind`、按论文取消与单作业重试/取消在进度事件里携带受影响的作业 ID（`rawProgressEvent.jobIDs`），`ProgressBatchEvent.JobIDs` 直接取自原始事件而不是总线合并（总线每个信封至多保留 64 个 ID，超出会丢掉），因此涉及超过 64 个作业的批量也能按隐私分类：全是私密作业则不向远程发任何内容。只有待发缓冲溢出（`DroppedCount > 0`）才加入不可解析的 `queue` 标记，退化为无 ID 的公开提示。
- **HTTP 429 / 池暂停**：先调用 `ProviderPool.Pause`（携带 `Retry-After`）再释放并发槽，并通过 `river.JobSnooze` 退避而不消耗重试次数。
- **外部解析错误处理**：外部 HTTP 解析器（GROBID / Docling / MinerU）在 `ctx.Err() != nil` 时直接返回上下文错误以恢复为 `available`（并清除 `error_class`）；HTTP 429 与 HTTP 503 走 `DeferError` 延迟退避（尊重 `Retry-After`，503 默认约 10s，429 额外暂停限流池）；仅对拨号失败/连接拒绝或策略拒绝返回 `SkipError`；其余服务端错误（如 500）返回 `TransientError` 重试。
- **中断恢复清理**：软停止中断（`EventKindJobInterrupted`）与崩溃重启恢复（`RescueOnStartup`）将作业退回 `available` 时同步清空 `error_class` 与 `skip_reason`。
- **暂时性错误**：记录 `error_class = 'transient'`，按指数退避自动重试（默认最多 6 次）。
- **永久错误与需用户介入**：分别标记 `'permanent'` 或 `'needs_user'` 并终止自动重试。
- **隐私或配置缺失跳过**：标记 `'skipped'`，在对应设置切换后调用 [`RequeueSkippedByKind`](../../internal/platform/sched/sched.go) 自动补跑。
- **周期调度扩展**：除 `reconcile_embed`（每 5 分钟）外，另注册了 `subscription_schedule`（每 1 分钟本地检查到期订阅并按需入队 `subscription_refresh`）与 `preprint_recheck`（每 7 天扫描到期预印本并按 `net:<paperId>` 逐篇入队重查，通过 `preprint_rechecks` 表防止重启重复高频重查）；`retraction_check`（每 3 小时扫描一批最多 200 篇到期、非私密且有 DOI 的条目，按 `net:<paperId>` 逐篇入队，每篇最短 7 天（与预印本重查同频）复查一次，水位在 `retraction_checks` 表；启动后 90 秒首次运行（`RunOnStart`，`preprint_recheck` 同样），因为 River 的周期调度只在内存里；隐私模式不允许时跳过，网络设置放开后由 `RequeueSkippedByKind` 补跑）。

## 验证命令

```sh
CGO_ENABLED=0 go test -count=1 ./internal/platform/sched ./internal/app/ops ./internal/app/wire ./internal/app/shell ./internal/transport/desktop ./internal/transport/mcp
CGO_ENABLED=1 go test -race -count=1 ./internal/platform/sched ./internal/app/ops ./internal/app/wire ./internal/app/shell ./internal/transport/desktop ./internal/transport/mcp ./internal/domain/importer
make check
```
