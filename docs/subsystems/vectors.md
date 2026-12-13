# 向量索引、Embedding 与 Rerank

对应代码：[internal/domain/vindex/](../../internal/domain/vindex/doc.go)、[internal/domain/embed/](../../internal/domain/embed/doc.go)、[internal/domain/embed/potion/](../../internal/domain/embed/potion/doc.go)、[internal/domain/rerank/](../../internal/domain/rerank/doc.go)、[internal/platform/modelstore/](../../internal/platform/modelstore/errors.go)。

## 职责和边界

- **`internal/domain/embed`**：管理模型配置解析与规范化标识生成、文本前缀格式化与输入哈希计算，以及通过内置进程内运行时（[`NewBuiltinEmbedder`](../../internal/domain/embed/builtin.go) × `fast`/`quality`/`max` 三档配置与 [`NewHugotReranker`](../../internal/domain/embed/reranker.go)）或本地/远程 HTTP 接口计算 float32 向量、截短、L2 归一化和 int8 量化。远程/Ollama Embedding 统一经 [`NewRemote`](../../internal/domain/embed/remote.go) 适配 `github.com/signalridge/aisdk-go` 的 `aisdk.EmbedMany`（支持 `ollama`、`openai`、`gemini`、`jina`、`voyage`、`openai-compatible` 及其预设）。不直接读写 SQLite。
- **`internal/domain/embed/potion`**：纯 Go 零网络静态 POTION/Model2Vec 推理运行时（`NewFromFiles` 只读 `mmap`，禁止下载与修改 `.safetensors` 文件头）。
- **`internal/domain/rerank`**：提供远程检索候选段落重排接口 [`Reranker`](../../internal/domain/rerank/rerank.go) 与 [`NewClient`](../../internal/domain/rerank/rerank.go)，基于 `aisdk-go` 的 `aisdk.RerankStrings` 支持 `cohere`、`jina`、`voyage`、`siliconflow`、`siliconflow-global` 与 `rerank-compatible`。在 `search.Searcher` 中与内置 [`HugotReranker`](../../internal/domain/embed/reranker.go) 统一实现 `search.Reranker`（远程实现同时提供 `search.LocalityReporter`），仅对 RRF 融合后的前 K 个候选段落重排（默认 10，硬上限 30；不将重排器原始打分与 RRF 分数混用），命中私密论文候选时跳过远程重排，运行期错误优雅降级回 RRF 排序。
- **`internal/platform/modelstore`**：固定 Hugging Face 提交与逐文件 SHA-256 校验清单、POSIX/非 POSIX 文件锁、断点续传 HTTPS 下载（强制  出站同意门）、双角色原子安装日志与崩溃恢复、离线目录导入及 `.armari-verified-digests.json` ctime/inode 快速核验缓存。
- **`internal/domain/vindex`**：提供内存向量索引 [`VectorIndex`](../../internal/domain/vindex/vindex.go) 与实现 [`Flat`](../../internal/domain/vindex/flat.go)、过滤位图 [`Bitmap`](../../internal/domain/vindex/bitmap.go)、SQLite 只读全量加载数据源 [`Source`](../../internal/domain/vindex/source.go)，以及 `embeddings` 的统一事务写入口 [`internal/domain/vindex/store.go`](../../internal/domain/vindex/store.go)。不直接调用外部 HTTP 服务。

## 数据的唯一来源

- **持久真值**：SQLite 的 `embedding_models` 和 `embeddings`（见 [`migrations/0001_init.sql`](../../migrations/0001_init.sql)）。在单驻留进程架构下，不再维护 `embedding_changes` 表或 SQL 变更日志轮询。
- **内存副本**：[`Flat`](../../internal/domain/vindex/flat.go) 按当前 `modelID` 持有一块连续的 `int8` 向量数组与 `chunk_id -> slot` 映射，启动首次检索时从 `embeddings` 全量加载，之后由同一进程内的写路径直接增删。
- **模型身份**：[`FormatModelID`](../../internal/domain/embed/registry.go) 由 `Provider`、`Name`、`Dim`、`Quantization`、指令/前缀摘要（`QueryInstruction`、`QueryPrefix`、`DocumentPrefix`）及 `Version`（Ollama manifest digest 或用户声明版本）共同决定。

## 主要运行路径

1. **向量生成与后处理**：
   - [`ResolveBuiltinSpec`](../../internal/domain/embed/builtin.go) 与 [`ResolveModel`](../../internal/domain/embed/registry.go) 解析内置配置与远程模型：`fast`（默认，`minishlab/potion-multilingual-128M`，256d，[`potion.NewFromFiles`](../../internal/domain/embed/potion/potion.go) 纯 Go 推理）、`quality`（`intfloat/multilingual-e5-small`，384d `fp32`，`hugot` Go 后端均值池化，`"query: "` / `"passage: "` 前缀）与 `max`（`BAAI/bge-m3`，1024d `fp32`，`hugot` Go 后端 `[CLS]` 池化；通过 [`prepareFlatHugotModelDir`](../../internal/domain/embed/builtin.go) 在 `CacheDir` 同挂载临时目录以硬链接扁平化 `onnx/` 外置权重以满足 `onnx-gomlx` 的 `os.Root` 限制；或经由远程 `ollama` `bge-m3` 路径）。文本截断通过 [`binarySearchPrefixByRune`](../../internal/domain/embed/builtin.go) 按 UTF-8 rune 边界二分裁剪。其中 `quality` / `max` 后台索引以 `sched.PriorityLow` 运行并支持任务与下载取消，切换配置会触发目标模型后台重算。
   - [`BuiltinEmbedder`](../../internal/domain/embed/builtin.go) 与 [`HugotReranker`](../../internal/domain/embed/reranker.go) 在进程内惰性加载：模型文件先经 [`modelstore.EnsurePrepared`](../../internal/platform/modelstore/profiles.go) 校验与/或经 `privacy.WrapClient`（`privacy.KindModelDownload`）授权后拉取并推送 `model_download` 进度事件；推理阶段全程本地零出网，离线与私有论文均可执行。
   - [`NewRemote`](../../internal/domain/embed/remote.go) 通过 [`aihttp.NewClient`](../../internal/domain/aihttp/aihttp.go) 构造并注入 `aisdk-go` 的 `*http.Client`；共享的 `policyTransport` 统一执行回环检查、`privacy.Checker` 出站闸门、按提供方限流（`RateLimiter` 并发 + 429 `Retry-After` 暂停）与脱敏日志；仅允许注入 `http.RoundTripper`（`Transport`）。
   - Ollama 在 `Version` 为空时通过 [`RemoteEmbedder.ResolveVersion`](../../internal/domain/embed/remote.go) 查询 `/api/tags`（必要时回退 `/api/show`）获取 `digest` 并更新 `ModelID()`。
   - [`ProcessVector`](../../internal/domain/embed/postprocess.go) 与 [`QuantizeInt8`](../../internal/domain/embed/postprocess.go) 执行截短、L2 归一化及按 [`QuantizeScale`](../../internal/domain/embed/postprocess.go)（127.0）的对称 int8 量化；[`FormatChunkInput`](../../internal/domain/embed/embed.go) 与 [`ModelSpec.DocumentInputHash`](../../internal/domain/embed/registry.go) 生成缓存哈希。
2. **落库与内存索引直写**：
   - 所有对 `embeddings` 的写入与删除必须通过 [`UpsertEmbedding`](../../internal/domain/vindex/store.go) 与 `DeleteEmbedding*` 系列函数在写事务中完成。
   - 事务提交后，同一驻留进程中的写路径（`embed`、`chunk`、`scrape`、`preprint_recheck`、自动去重合并与 `trash_purge`）统一经 [`pipeline.VecDelta`](../../internal/app/pipeline/vec_delta.go) 精确记录该事务实际删除或写入的 `chunk_id`（不按 `paper_id` 粗粒度驱逐，避免多附件论文误删兄弟附件向量或空抓取误删摘要向量），提交后调用 [`Flat.DeleteBatch`](../../internal/domain/vindex/flat.go) / [`Flat.UpsertForModel`](../../internal/domain/vindex/flat.go)；`rebuild_index` 调用 [`Flat.Reset`](../../internal/domain/vindex/flat.go)；`ops` 写路径同样仅在事务提交后删除精确变更的 `chunk_id`。
3. **加载与检索**：
   - 首次检索或 `modelID` 切换时，[`Flat.EnsureLoaded`](../../internal/domain/vindex/flat.go) 经 [`NewSQLSource`](../../internal/domain/vindex/source.go) 的 `ScanAll` 在单次只读事务快照中按目标 `modelID` 全量加载；已加载且 `modelID` 未变时，[`Flat.EnsureLoaded`](../../internal/domain/vindex/flat.go) 直接返回（零 SQL 查询）。
   - [`Flat.Search`](../../internal/domain/vindex/flat.go) 在 `allow != nil` 且为空时立即返回空；稀疏过滤走 `slotByID` 探针，大规模数据集走多线程并行点积与局部最小堆合并。
4. **设置页内置模型管理与平滑重建（[model.go](../../internal/app/ops/model.go)、[model_manager.go](../../internal/app/wire/model_manager.go)）**：
   - `model.list` 返回内置档位（`fast`/`quality`/`max`）与重排序模型（`BAAI/bge-reranker-base`）的安装、校验、实时下载进度及库内活跃/目标索引状态；`model.download` 强制校验 `consent: true` 与 `privacy.KindModelDownload` 出站放行后异步下载并发送 `model_download` 进度事件；`model.cancel` 中止下载；`model.validate`（可选全量 SHA-256）核验本机文件；`model.reindex` 以非阻塞方式触发平滑切换重算。

## 状态转换

- **未加载 → 已加载**：`Flat.Load` / 首次 `Flat.EnsureLoaded` 设置 `loaded = true`、`modelID` 与实际维度 `dim`。
- **模型切换 / 重建**：`modelID` 变化（含模型版本或维度变化）时，`EnsureLoaded` 通过 `ScanAll` 原子重载为新模型（含新维度）；`rebuild_index` 提交后调用 `Flat.Reset()` 触发下次检索重新加载。
- **进程内直写**：`Flat.UpsertForModel` 仅在已加载且 `modelID` 匹配当前服务模型时更新内存，避免后台为目标新模型预计算向量时污染正在服务的旧模型索引；维度不匹配或空向量返回错误且保持原索引不变。

## 重要约束

- **隐私策略**：[`ValidateEndpoint`](../../internal/domain/embed/embed.go) 与 [`rerank.ValidateEndpoint`](../../internal/domain/rerank/rerank.go) 均委托 [`aihttp.ValidateEndpointWithErrors`](../../internal/domain/aihttp/aihttp.go) 与 [`netutil.IsLoopbackHost`](../../internal/platform/netutil/netutil.go)，默认仅放行回环地址（`localhost`、`*.localhost`、`netip.Addr.IsLoopback`）。[`NewRemote`](../../internal/domain/embed/remote.go) 与 [`rerank.NewClient`](../../internal/domain/rerank/rerank.go) 向 `aisdk-go` 提供方显式开启 `WithAllowCrossOriginRedirects(true)`（`aisdk-go` 仍会在跨源重定向时剥离敏感认证头），由 `aihttp.NewClient` 的 `policyTransport` 与 `CheckRedirect` 在每一跳 HTTP 请求前统一执行回环检查与 `privacy.Checker` 校验（放行经批准的 HTTPS 重定向，阻断未批准或非回环跳转并返回 armari 类型化错误），即使外部注入了自定义 `Transport` 也不得绕过。上层接线在远程索引、检索查询与重排路径统一注入 `privacy.KindEmbed` / `privacy.KindRerank` 上下文元数据，且检索命中任一私密论文时跳过远程重排；内置提供商推理纯进程内离线运行，首次模型下载经 `privacy.KindModelDownload`（携带触发论文的 `Private` 属性）与 `modelstore` HTTPS 白名单 / 私有 IP 封锁联合拦截（离线模式、`privacy.embedding = false` 或私有论文触发均 fail-closed 拒绝）。
- **内存与持久一致性**：`embeddings` 依赖外键 `ON DELETE CASCADE` 与 `DeleteEmbedding*` 清理持久行；同时上层写路径在事务提交后必须调用 `Flat.DeleteBatch` / `Flat.Reset` 清理被删除或替换的分块 ID，确保已删除分块不会留在内存中被检索命中。
- **并发与锁**：`Flat` 使用 `loadMu` 串行化 `Load`/`EnsureLoaded`/`Reset`，`mu` 保护内存切片/映射且持锁期间不做任何 I/O；`RemoteEmbedder` 使用 `versionMu` 串行化 Ollama 版本解析，`mu` 仅在读写内存 `spec` 时短暂持有。
- **模型切换与版本一致性**：`configureEmbedder` 与 `runEmbedStage` 先通过 `ResolveVersion` 解析 Ollama digest 再确定 `model_id` 并写入库/索引；切换新模型或内置档位（`embed-builtin` `fast`/`quality`/`max`）时保持旧模型 `active = 1` 继续服务检索，为已分块但缺少新模型向量的论文排队重算，全部完成后原子切换 `active = 1` 并经 `EnsureLoaded` 切换 `Flat` 索引。`activateEmbeddingModelTx` 在活跃模型 ID 变更时（含直接切换、回切或延迟晋升）、以及 `runSchedEmbedStage` 为当前活跃模型写入新向量时均在同一事务内递增 `meta.embeddings_gen`，使既有检索游标失效。配置或隐私策略热重载替换 embedder / 内置重排器时，[`ReconfigureServices`](../../internal/app/wire/container.go) 在 `reconfigMu` 下完成 `rebuildSearcher` 后再通过 [`closeRetiredEmbedders`](../../internal/app/wire/embed_builtin_helpers.go) 退役旧实例；`managedCloser` 通过引用计数等待正在进行的批次/检索完成再 `Close()`，实时检索（`managedEmbedder.EmbedQuery` / `managedReranker.Rerank`）在命中退役实例时透明重试同模型的新活跃实例，后台批次返回可重试错误并在新实例上重跑；[`Container.Close`](../../internal/app/wire/container.go) 在 `reconfigMu` 下设置 `closed` 标记拒绝后续重配安装，并对未排空的退役实例在 `2s` 超时后停止等待并返回 [`ErrEmbedderDrainTimeout`](../../internal/app/wire/embed_builtin_helpers.go)（不在 `refs > 0` 时强行调用 `Close()`，待最后一次 `release()` 时自行关闭）。

## 失败时的行为

- 非回环地址或重定向跳转到非回环地址：返回包裹 [`ErrNonLoopbackEndpoint`](../../internal/domain/embed/embed.go) 的错误，不发送请求。
- 模型配置缺省维度或不可截短模型强行指定不同维度：返回 [`ErrInvalidModelConfig`](../../internal/domain/embed/registry.go)。
- HTTP/传输错误及 [`ErrEmbedderClosed`](../../internal/domain/embed/builtin.go) 经 [`ClassifyError`](../../internal/domain/embed/embed.go) 分类：超时、429、5xx、网络错误与已关闭/退役嵌入器归为 `transient`（队列退避/延迟重试，不触发永久取消），401/402/403/404 及无效配置/端点归为 `needs_user`，其余 4xx 归为 `permanent`。
- 服务端返回 NaN/Inf 或长度不足的向量：返回 [`ErrInvalidFloat`](../../internal/domain/embed/postprocess.go) 或 [`ErrVectorDim`](../../internal/domain/embed/postprocess.go)。
- `Flat.UpsertForModel` / `Flat.Load` 遇到无效向量或维度不匹配：返回错误并保持原有内存索引数据不变。

## 验证命令

```sh
CGO_ENABLED=0 go test -count=1 ./internal/domain/embed ./internal/domain/rerank ./internal/domain/vindex ./internal/domain/search
CGO_ENABLED=1 go test -race -count=1 ./internal/domain/embed ./internal/domain/rerank ./internal/domain/vindex
CGO_ENABLED=0 go test -run '^$' -bench . ./internal/domain/vindex
```
