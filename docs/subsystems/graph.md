# 本地引用图谱（graph）

负责基于本地解析的参考文献（`refs`）、库内匹配结果（`refs.matched_paper_id`）及外部扩展缓存表（`graph_nodes`、`graph_edges`、`graph_expansions`）构建引用图谱、提供离线只读查询，并在显式外发批准与严格预算约束下执行受限的 1 跳外部引文扩展。

## 职责与边界

- **`internal/domain/graph`**：
  - [types.go](../../internal/domain/graph/types.go)：图节点（`Node`）、有向引文边（`Edge`）、一跳邻居（`Neighbor`）、最短路径（`Path`）、引文语境（`CitationContext`）、预算（`ExpandBudget`）、`QuotaExceededError` 与提供方/门禁窄接口（`OutboundAuthorizer`、`ProviderLimiter`、`Provider`）。
  - [store.go](../../internal/domain/graph/store.go)：[`Service`](../../internal/domain/graph/store.go) 与带索引 SQL 查询及公共节点归并/私密过滤原语；[subgraph.go](../../internal/domain/graph/subgraph.go) 实现 [`GetSubgraph`](../../internal/domain/graph/subgraph.go)（支持按 `SeedPaperIDs` 或 `CollectionID` + `Recursive` 解析种子）；[neighbors.go](../../internal/domain/graph/neighbors.go) 实现 [`Neighbors`](../../internal/domain/graph/neighbors.go)（含局部共被引/书目耦合计数）；[paths.go](../../internal/domain/graph/paths.go) 实现 [`Paths`](../../internal/domain/graph/paths.go)（仅对命中的最短路径水合节点与边元数据）；[expansion.go](../../internal/domain/graph/expansion.go) 实现 [`Context`](../../internal/domain/graph/expansion.go)（仅返回结构化 `refs.raw` 与缓存边上下文/意图）与事务提交函数 [`ApplyExpansionTx`](../../internal/domain/graph/expansion.go)。
  - [providers.go](../../internal/domain/graph/providers.go)：[`OpenAlexProvider`](../../internal/domain/graph/providers.go) 与 [`SemanticScholarProvider`](../../internal/domain/graph/providers.go)，仅发送归一化论文标识符（DOI / arXiv ID / OpenAlex ID / S2 ID），绝不发送标题或正文；支持动态读取密钥与 polite-pool `mailto` 并做错误脱敏；所有 HTTP 请求经 `privacy.WrapClient` 封装，按“外发批准 → 池槽位获取 → 配额/礼貌间隔预留 → 预算扣减 → 发送请求”顺序执行，且只缓存上游返回的元数据，绝不把本地 `papers` 标题/出处写入 `graph_nodes`。
  - [expand.go](../../internal/domain/graph/expand.go)：[`CheckExpansionPreflight`](../../internal/domain/graph/expand.go) 与 [`PrepareExpansion`](../../internal/domain/graph/expand.go)，实现 1 跳种子扩展、缓存优先（默认 7 天 TTL，仅在未被 `MaxNodes`/`MaxEdges` 截断且无错误时写入完整缓存水位）、部分提供方批准时的缓存命中判定与预算截断（`MaxRequests`/`MaxNodes`/`MaxEdges`）。
- **`internal/app/ops/graph.go`**：在共享操作注册表登记 `graph.get`、`graph.neighbors`、`graph.paths`、`graph.context`（均只读本地缓存、零网络请求、`deps.Graph == nil` 时 fail-closed 返回 `unavailable`）及 `graph.expand`（`EffectNetwork`，支持 `dryRun`、按未命中种子拆分单篇 `graph_expand` 任务、先走 `RunIdempotentProjected` 幂等回执再处理缓存命中与入队）。
- **`internal/app/wire/graph.go`、`ops_deps.go`、`runtime.go`、`container.go`**：将 `Container.Graph` 与密钥库（`c.Secrets`：`openalex_api_key`、`semanticscholar_api_key`）、配置（`c.Config`：`privacy.crossref_mailto`）、`device.Store`（`device.PurposeGraph` 外发批准按规范库 ID `lb.ID` 校验，及库级联网模式）、`device.QuotaTracker`（随 `Container` 自动初始化，在 `Container.StartRuntime` 启动定期落盘并在 `Stop`/`Close` 刷盘，礼貌间隔 OpenAlex 150ms / S2 1100ms，429 剩余冷却透传，无明确重置时间的日配额耗尽映射 `sched.NeedsUserError`，有重置时间的见下文延期）、`sched.ProviderPool`、River 工人 `graphExpandWorker` 及共享组合根 `Container.BuildOpsDeps` / `RegisterOps` 接线。

## 数据的唯一来源

| 数据 | 所在表 / 来源 | 说明 |
|---|---|---|
| 库内论文与解析参考文献 | `papers`、`paper_creators`、`refs`（[migrations/0001_init.sql](../../migrations/0001_init.sql)） | 离线图谱基线；`refs_paper_ordinal` 与部分索引 `refs_matched_paper` 支撑 10k 论文库的毫秒级邻居与路径查询 |
| 外部扩展节点缓存 | `graph_nodes`（[migrations/0001_init.sql](../../migrations/0001_init.sql)） | 规范键 `doi:...` > `arxiv:...` > `openalex:...` > `s2:...`；只写归一化标识符与上游响应；属派生缓存，备份时清空（[backup.go](../../internal/platform/store/backup.go)） |
| 外部扩展有向引文边缓存 | `graph_edges`（[migrations/0001_init.sql](../../migrations/0001_init.sql)） | `UNIQUE (citing_node_id, cited_node_id, source)`；保留 Semantic Scholar 的 `contexts`、`intents`、`is_influential` |
| 扩展缓存水位 | `graph_expansions`（[migrations/0001_init.sql](../../migrations/0001_init.sql)） | 按 `(seed_key, provider, direction)` 记录完整拉取时间以跳过重复外发；预算截断时不写入水位避免缓存污染 |
| 外发批准与额度 | `outbound_approvals`（`purpose='graph'`）、`quota_counters`（`device.db`） | 由 `internal/platform/device` 持久化，不随库备份迁移 |

## 主要运行路径

1. **离线读路径（`graph.get` / `graph.neighbors` / `graph.paths` / `graph.context`）**：
   - 永远不发网络请求；按种子/边界节点执行带索引 SQL 查询，不整库扫描。
   - 无私密权限（`!AllowPrivate`）时在 SQL 层过滤 `papers.private = 0`、遮罩指向私密/回收站论文的 `refs.matched_paper_id`，并按归一化 DOI / arXiv ID（含 `10.48550/arxiv.*`）彻底过滤与库内私密论文匹配的 `graph_nodes`，避免先扩展后设为私密导致的缓存泄露。
   - 缓存外部节点若通过归一化 DOI 或 arXiv ID **唯一**匹配到一篇可见库内论文，则动态归并为 `paper:<id>`（`inLibrary=true`）；多篇重复标识碰撞保持未关联（对齐 B-10）。
   - `graph.neighbors` 使用基于排序元组 `(sortKey..., node.ID)` 的真 keyset 游标与查询/可见性指纹（跨可见性返回 `staleCursor`）。
   - `graph.paths` 使用基于索引的双向边界 BFS，仅对命中的 `<= maxPaths * maxHops` 条最短路径水合节点与边，且在 `budget.maxBytes` 裁剪路径时同步裁剪 `out.Nodes`。
   - `graph.context` 仅从结构化 `refs.raw` 与缓存 `graph_edges.contexts`/`intents` 返回引文语境，不读取全文分块。
2. **联网扩展路径（`graph.expand` → `sched.KindGraphExpand`）**：
   - 仅执行 **1 跳** 种子扩展（多跳查询全部在本地缓存读路径完成）。
   - 先校验参数、执行 `CheckExpansionPreflight`（过滤已批准提供方后再判定 `AllCached`、拒绝私密论文与无 DOI/arXiv 种子），随后进入 `op.RunIdempotentProjected` 事务（保证 `` 在缓存命中后仍按 `requestId` 正确重放或报 `requestIdConflict`）：未命中缓存时为每篇未命中种子各入队 1 个带真实 `PaperID` 的 River `graph_expand` 任务（保证 `job.list`/`job.get` 的私密隔离生效），把请求/节点/边预算均摊给各任务。
   - 工人进程在无写锁状态下执行 1 跳 `PrepareExpansion`（每次 HTTP 请求前重查 `papers.private`、批准状态、池槽位、配额与礼貌间隔），完成后在带 `claim_gen` 围栏的 `completeTx` 内写入缓存表。

3. **画布前端（`src/features/graph/view/`，单例 `graphMap` 控制器）**：
   - 地图与时间线均为 Canvas：d3-force 确定性布局（固定种子与迭代次数），超过 150 个节点的布局交给 Web Worker（`layoutWorker.ts`）；被替换的布局会 `abort` 并终止 Worker，Worker 无响应 15 秒后回退主线程，布局异常同样回退主线程，不产生未处理拒绝。画布元素带 `data-layout-engine="<engine>:<节点数>"`（`main` / `worker` / `worker-fallback` / `cache` / `main-recovered`），供端到端测试读取，缓存命中时为 `cache`。
   - 画布键盘：方向键在相连论文间移动，Page Up / Page Down 按重要度遍历全部论文（含无连接论文），Enter / 空格选中，`o` / `O` 打开，`e` / `E` 以该论文为起点联网扩展，Esc 清除，`+` / `-` / `0` 缩放与适配；这些按键在画布上 `stopPropagation`，不与全局快捷键叠加。键盘焦点移动通过 `role=status` 的 `aria-live` 区域播报（标题、年份、被引、本图连接数，数字按区域格式化）。
   - 检查器页眉显示缓存范围的度数（来自 `graph.neighbors` 的 `seed`，与 Neighbors 页签一致），当可见图被截断时另起一行“本图中 N / M”。

## 重要约束与失败行为

- **OpenAlex / S2 标识也参与私密匹配**：种子始终是库内论文 ID（私密论文在预检与每次请求前被拒绝）；`LoadSeedPaper` 从 `papers.extra` 的 `openalex_id` / `s2_id` 补全上游 ID，使只有这类标识的公开论文也能作为种子（键为 `openalex:`/`s2:`）。离线读路径的私密集合（`privateIdentSet.matchesNode`）同时包含私密论文的 DOI、arXiv、`extra.openalex_id`、`extra.s2_id`，只以 `openalex:`/`s2:` 为键的缓存节点同样被隐藏（[seed_privacy_test.go](../../internal/domain/graph/seed_privacy_test.go)）。
- **私密条目永不外发、永不经缓存泄露**：入队前与每次 HTTP 请求前均核对 `papers.private`；提供方绝不将本地论文元数据写入 `graph_nodes`；离线读对 `!AllowPrivate` 调用者隐藏任何匹配私密论文标识的缓存节点；单篇任务携带 `PaperID`，任务视图同样受私密可见性约束。
- **撤权即时生效**：撤销 `device.PurposeGraph` 批准或切换 `offline`/`no_upstream` 后，进行中的扩展在下一请求前立即中止，已拉取的有效缓存保留提交，任务标为 `skipped` 而不重试风暴。
- **429 整组暂停与配额耗尽分类（b）**：请求严格遵守 `Authorize -> Pool.Acquire -> Quota.Reserve(含礼貌间隔) -> budget.Consume -> HTTP Do`；429 暂停整个提供方队列并按 `QuotaTracker` 实际剩余冷却时间延迟重试（`sched.DeferError`）；日配额耗尽映射为 `sched.NeedsUserError`。
- **OpenAlex `daily_budget` 429 按凭据范围处理**：OpenAlex 只对列表请求计费（单篇 `/works/{id}` 免费），无 key 的免费额度按网络出口 IP 共享，耗尽时返回 429、`Retry-After`（至 UTC 次日零点）与 `reason":"daily_budget"`。[providers.go](../../internal/domain/graph/providers.go) 将其映射为带 `RetryAfter` 与绝对 `ResetAt` 的 `QuotaExceededError`（重置时间优先取 `Retry-After`，其次响应体 `retryAfter`，再次 `X-RateLimit-Reset`，都没有则取文档约定的次日 UTC 零点；文案固定为 `OpenAlex daily request budget used up; … (resets at <RFC 3339>)`）。`graph_expand` 对它返回 `sched.DeferError`（上限 1 小时，之后重新检查：添加 API key 后无需等到零点，且在进程内仍记为耗尽时重查不发请求），作业保持排队而不是以“需要用户”结束；队列里显示延期原因，作业列表按 [`formatJobMessageLabel`](../../src/i18n/i18n.ts) 以五种语言显示“将在 {时间} 重置后自动重试”。没有重置时间的配额错误仍为 `NeedsUser`。每秒限流（`reason` 为 `requests_per_second` 等）不消耗日额度，无 `Retry-After` 时只退避 1 秒，且从不读取 `X-RateLimit-Reset`（它指向次日零点）。**不**调用 `Pause`/`RecordRetryAfter`，因此不会写入整组持久冷却；耗尽时间只在进程内按“有/无 key”分别记录，仅对该范围内的列表请求快速失败（免费单篇查询与有 key 请求照常，重启后重新探测一次）。其他 429 仍按 `Retry-After` 暂停整个提供方，但暂停和 `RecordRetryAfter` 记录的时长以 1 小时为上限（`retryafter.Clamp`；解析用 `ParseUnclamped` 以便先判断是否为日额度重置）。
- **子图截断按年份均衡**：[subgraph.go](../../internal/domain/graph/subgraph.go) 每一跳先汇总全部前沿邻居，再由 [subgraph_select.go](../../internal/domain/graph/subgraph_select.go) 的 `stratifiedPick` 选择：种子直接引用（至多一半名额，按被引排序）、被引最高者（余量的 1/4），其余按发表年份分桶轮询（旧年份在前、未知年份最后、桶内按被引与 ID），全程确定性；种子始终保留。
- **预算硬上限与严格解码**：`MaxRequests`（默认 4，上限 50）、`MaxNodes`（默认 100，上限 500）、`MaxEdges`（默认 200，上限 1000）；`MaxNodes`/`MaxEdges` 触发截断时不写 `graph_expansions` 水位；缓存 JSON 解码失败显式报错而非静默吞掉。

## 验证命令

```sh
CGO_ENABLED=0 go test -v -count=1 ./internal/domain/graph/...
CGO_ENABLED=0 go test -v -count=1 -run "TestGraph|TestContract" ./internal/app/ops/...
CGO_ENABLED=0 go test -v -count=1 -run "TestWireGraph|TestGraphLimiter" ./internal/app/wire/...
CGO_ENABLED=0 go test -v -count=1 -run "TestAllRegisteredOpsFourTransportParity/graph" ./internal/transport/parity/...
CGO_ENABLED=1 go test -race -count=1 ./internal/domain/graph/... ./internal/app/ops/...
CGO_ENABLED=1 go test -race -count=1 -run "TestWireGraph|TestGraphLimiter" ./internal/app/wire/...
```
