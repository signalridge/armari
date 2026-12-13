# 嵌入器/重排器生命周期（embedlife）

`internal/app/embedlife` 管理在线服务的 embedder 与 reranker 资源从“被替换”到“真正关闭”的全过程。`app/wire` 的 `Container` 只构造它并提供一个 `Lookup`。

## 职责与边界

- **`Closer`**（[closer.go](../../internal/app/embedlife/closer.go)）：租约计数。`Acquire`/`Release` 包住一次批量嵌入或查询；退役（`retire`）后若仍有租约，推迟到最后一个租约释放才 `Close`。
- **`Registry`**：登记“已退役但仍有租约”的 closer；`Wait(ctx)` 在关闭库时最多等 `DefaultDrainTimeout`（2 s），超时返回 `ErrDrainTimeout`（`wire.ErrEmbedderDrainTimeout` 是同一个值）。零值可用，`nil` 指针为空操作。
- **`ManagedEmbedder` / `ManagedReranker`**（[managed.go](../../internal/app/embedlife/managed.go)）：包装真实实现；查询类调用在遇到 `ErrRetired` / `embed.ErrEmbedderClosed` 时，通过 `Lookup` 找到当前服务实例重试（最多 3 次）。`Lookup` 为 `nil` 则不重试。
- **`PrivacyEmbedder`**（[privacy.go](../../internal/app/embedlife/privacy.go)）：远程 embedder 的隐私闸门，补全请求元数据，查询时提升到交互优先级。
- **`CloseRetired` / `CloseUnique`**：对旧资源去重后退役或关闭，保留指定的两个。

## 仍在 `app/wire`

模型切换/晋升状态机、`embed` 与 `reconcile_embed` worker、嵌入候选 SQL、内置模型下载与服务嵌入器解析（`embed_lifecycle.go`、`embed_models.go`、`embed_sched.go`、`embed_builtin_helpers.go`）。这些代码在 `Container.mu`、`reconfigMu` 与数十个 `Container` 字段上读写，状态现已收进 `wire.embedState`（[`embed_state.go`](../../internal/app/wire/embed_state.go)，匿名嵌入 `Container`，字段名不变）：`mu` 守护全部字段，加锁顺序固定为 `reconfigMu` → `mu`，各方法在注释里写明所需的锁。状态突变（`resetEmbedder`、`publishEmbedder`、`promoteServing`）已是 `embedState` 方法，`configure*Locked` 等只剩读配置、DB、构建与入队的编排。

## 验证

`go test -race ./internal/app/embedlife`（用假 embedder，不需要 `Container`）；端到端重载/退役行为仍由 `internal/app/wire` 的 `embed_reload*_test.go`、`model_manager_test.go` 覆盖。
