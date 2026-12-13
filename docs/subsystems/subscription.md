# 订阅与阅读源（subscription）

负责保存检索查询订阅（`query`）与 RSS 2.0 / Atom 1.0 订阅源（`rss`）的配置持久化、增量拉取、条件 GET 去重、条目去重入库及已读状态维护。

## 职责与边界

- **`internal/domain/subscription`**：
  - 管理 `subscriptions` 与 `feed_entries` 两张 SQLite 表，封装解析、增量拉取和单事务入库逻辑（[store.go](../../internal/domain/subscription/store.go)、[feed.go](../../internal/domain/subscription/feed.go)）。
  - 对外网访问通过注入接口 [`OutboundGate`](../../internal/domain/subscription/types.go)（审批、隐私与配额门禁）及可注入 `*http.Client`、[`QueryRunner`](../../internal/domain/subscription/types.go) 执行；**不直接 import** `mygo`、`library` 或 `privacy` 实现。
  - 将 feed 条目导入文库通过 [`PaperAdder`](../../internal/domain/subscription/types.go) 事务接口在单一事务内完成并回写 `feed_entries.paper_id`。
- **`internal/app/ops/subscription.go`**：暴露 `subscription.list/get/create/update/delete/refresh` 与 `feed.list/update/add`。

- **`internal/app/wire/discover_subs.go`**：集成真实 [`privacySubscriptionGate`](../../internal/app/wire/discover_subs.go)（按 `device.PurposeFeed` / `device.PurposeDiscover` 检查 `device.Store.IsOutboundApproved` 与隐私模式并校验重定向目标；未配置审批库或库 ID 时一律 fail-closed）、[`containerSubscriptionQueryRunner`](../../internal/app/wire/discover_subs.go)（复用共享 [`Container.discoverService`](../../internal/app/wire/discover_subs.go) 限速与 429 冷却并写入 `PublishedAt`，将 429 映射为共享 `"scrape"` 池暂停）、[`Container.NewFeedPaperAdder`](../../internal/app/wire/discover_subs.go)（经 `library.Store.CreatePaperTx` 创建文献并写入引用键、OA 证据与发表日期）、定时调度扫描 [`runSubscriptionScheduleSweep`](../../internal/app/wire/discover_subs.go)（按每条订阅 `interval_minutes` 与包含 `last_attempted_at` / 退避水位的 [`subscription.IsDue`](../../internal/domain/subscription/types.go) 到期入队），以及每周预印本重查 [`runPreprintRecheckStage`](../../internal/app/wire/discover_subs.go)（：扫描到期预印本后逐篇入队，通过独立表 `preprint_rechecks` 记录 7 天水位而不扰动无变更论文的 `papers.updated_at`/`revision`，仅在存在非预印本正式出版记录时升级元数据并严格保留既有 `citation_key` 与所有 `field_sources == "user"` 字段）。

## 数据的唯一来源

| 数据 | 所在表 / 来源 | 说明 |
|---|---|---|
| 订阅配置 | `subscriptions`（[migrations/0001_init.sql](../../migrations/0001_init.sql)） | `kind` 为 `query` 或 `rss`；保存 `query`、`sources`、`feed_url`、`etag`、`last_modified`、`last_cursor`、`last_fetched_at`、`last_attempted_at`、`error_kind`、`consecutive_failures`、`revision` 与水位触发器 `subscriptions_revision_bump` |
| feed 条目 | `feed_entries`（[migrations/0001_init.sql](../../migrations/0001_init.sql)） | `UNIQUE (subscription_id, external_id)` 去重；`read_at` 与 `paper_id` 独立保存，不随订阅刷新被覆盖 |
| 预印本重查水位 | `preprint_rechecks`（[migrations/0001_init.sql](../../migrations/0001_init.sql)） | `paper_id PRIMARY KEY` 与 `checked_at`，用于每周去重节流而不影响无变更论文的 `updated_at`/`revision` |

## 主要运行路径

1. **创建与修订**：`CreateTx` / `UpdateTx` / `DeleteTx` 接受外部 `*sql.Tx`（供 `op.RunIdempotentTx` 原子写入业务数据与 `idempotency_receipts`）；`UpdateTx` 支持 `ExpectedRevision` 乐观锁检查并返回递增后的 `revision`。
2. **订阅刷新（[`PrepareRefresh`](../../internal/domain/subscription/store.go) / [`ApplyRefreshTx`](../../internal/domain/subscription/store.go)）**：
   - 刷新前强制要求配置 `OutboundGate`（缺失时 fail-closed 返回 `ErrOutboundDenied`）；`rss` 每次请求及每次 HTTP 重定向跃点均经 `OutboundGate.Authorize` 校验，发送带 `If-None-Match`（`ETag`）与 `If-Modified-Since`（`Last-Modified`）的条件 HTTP GET；返回 `304 Not Modified` 时只更新 `last_fetched_at`/`last_error` 与 `revision`，否则用 `ParseFeed`（纯 Go `encoding/xml`）解析 RSS 2.0 / Atom 1.0 并提取 DOI / arXiv ID。
   - `query`：调用注入的 `QueryRunner.RunQuery` 并更新游标水位 `last_cursor`（真实库内适配器由上游发现服务与后台调度器集成注入）。
   - `UpdateTx` 变更 `Query` 或 `Sources` 时清空 `last_cursor`，变更 `FeedURL` 时清空 `etag` 与 `last_modified`；刷新提交前核对 `revision`，若源配置在拉取期间已被修改则放弃过期提交并返回 `ErrRevisionConflict`。
   - 对每条候选条目按 `(subscription_id, external_id)` 执行 `INSERT ... ON CONFLICT DO UPDATE`，保留既有 `read_at` 和 `paper_id`。
3. **条目操作**：`MarkEntriesReadTx` 批量标记已读/未读；[`AddEntryToLibraryVisibleTx`](../../internal/domain/subscription/store.go) 调用 `PaperAdder.AddFromFeedEntryTx` 并在同一事务写回 `feed_entries.paper_id`，对无权访问私密或回收站条目的调用者绝不暴露或关联隐藏论文 ID。

## 重要约束与失败行为

- 未注入 `OutboundGate` 或 `OutboundGate.Authorize`（含重定向跃点）返回 [`ErrOutboundDenied`](../../internal/domain/subscription/types.go) 时零网络请求并映射为 `errs.CodePolicyDenied`。
- `UpdateTx` 或并发刷新遇版本号不一致返回 `ErrRevisionConflict`；不存在返回 `ErrNotFound` / `ErrEntryNotFound`。
- `feed_entries` 若关联到私密或已软删除论文，`feed.list` 与 `feed.add`（含预览、DOI/arXiv 匹配与幂等回放）对无权调用者独立遮罩私密与回收站论文 `paperId`。
- `subscription.create/update/delete` 与 `feed.update` 成功（非幂等回放）后经事件总线发布一个不带 ID 的 `job` 域事件，打开的订阅页据此重载（CLI 经常驻进程写入时桌面端实时刷新）；`feed.add` 沿用 `paper` 域事件。

- 前端 `loadFeedEntries` 用请求序号丢弃过期响应（见 [frontend.md](frontend.md)），切换订阅或“仅未读”后以最后一次选择的结果为准。

## 验证命令

```sh
CGO_ENABLED=0 go test -v -count=1 ./internal/domain/subscription/...
CGO_ENABLED=0 go test -v -count=1 -run TestSubscriptionAndFeedOps ./internal/app/ops/...
```
