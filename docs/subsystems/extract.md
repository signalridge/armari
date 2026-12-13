# 结构化抽取（extract & llm）

负责 LLM 抽象、多提供方接入、内置论文卡片模式、分块抽取与合并、稳定键计算、证据定位与自动核对，以及用户修改的持久化叠加。

## 职责与边界

- **`internal/domain/llm`**：只负责与模型提供方通信（[llm.go](../../internal/domain/llm/llm.go) 中的 `LLM` 接口、`Generate`、`Usage`、`Request`），以及超时、重试、错误分类、端点回环检查、隐私/限流/脱敏日志 `RoundTripper` 与结构化输出规范化。
  - 统一通过 `github.com/signalridge/aisdk-go` 的 `aisdk.GenerateObject` 实现（[adapter.go](../../internal/domain/llm/adapter.go) 的 `Client` / `NewClient`），支持 `ollama`、`openai`（Chat Completions 与 Responses API）、`anthropic`、`gemini`、`openai-compatible` 及其内置预设（`deepseek`、`dashscope`、`dashscope-intl`、`moonshot`、`moonshot-global`、`zhipu`、`siliconflow`、`siliconflow-global`、`openrouter`、`opencodego`、`vllm`、`lmstudio`、`llamacpp` 或自定义）。
  - `aisdk-go` 依赖被架构测试隔离在 `internal/domain/{llm,embed,rerank}` 内，其他包仅依赖 `llm.LLM` 等领域边界接口。
  - **不存储密钥、不读环境变量**：API 密钥通过 `SecretProvider` 接口按次从 armari 密钥槽拉取（注入 `aisdk-go` `WithTokenSource`），不写入提供方结构体或配置表，也不调用 `os.Getenv`。
  - **网络可拦截**：通过 [`NewOutboundHTTPClient`](../../internal/domain/llm/transport.go) 构造并注入 `aisdk-go` 的 `*http.Client`，在构造提供方时开启 `WithAllowCrossOriginRedirects(true)`（`aisdk-go` 仍会在跨源跳转时剥离敏感认证头），并由 armari 自己的 `RoundTripper` 与 `CheckRedirect` 在每一跳强制执行回环策略、`privacy.Checker` 出站闸门（含私密论文阻断与已批准 HTTPS 跨源跳转放行）、按提供方限流（`RateLimiter` 并发 + `429 Retry-After` 暂停）与脱敏日志（`logging.RedactString`）。
  - **协议细节**：所有出站请求携带 `User-Agent: armari/<version>`；OpenCode Go 预设（[catalog.go](../../internal/domain/llm/catalog.go) 与 [adapter.go](../../internal/domain/llm/adapter.go)）通过 `openaicompat.LookupOpenCodeGoModel` 按模型原生协议路由（`messages` → `provider/anthropic`、`responses` → `provider/openai` Responses API、`generate-content` → `provider/gemini`、`chat-completions` → `openaicompat.OpenCodeGoInference` + `OpenCodeGoChatCapabilities`；未列目录模型回退旧网关 `https: / opencode.ai/zen/go/v1`，非 `chat` 类型如 embedding/decision 模型拒绝作为 LLM 对话模型），并统一携带 `x-opencode-session` 请求头（`ClientConfig.SessionID` / `Request.SessionID` 或回退至 `aisdk-go` 每调用 `CallID`）；对既不支持原生 `StructuredOutput` 也不支持 `ForcedToolChoice` 的模型（如 `minimax-m3`、`minimax-m3.1-flash`）自动采用 `OutputModePromptJSON`；`ConfigCatalog` / `ValidatePresetModel` 使用 `openaicompat.OpenCodeGoModelIDs()` 过滤后的 `chat` 模型集合；[normalize.go](../../internal/domain/llm/normalize.go) 在返回前去除 OpenAI / OpenCode Go strict schema 在可选字段上生成的 `null` 值以匹配 `extract.ValidateJSONSchema`。
- **`internal/domain/extract`**：负责模式管理、抽取流程调度、稳定键与路径解析、JSON Schema 校验、证据核对、用户修改叠加和导出。
  - 不直接引入 `mygo`；通过 `internal/platform/store.DB` 读写 SQLite，不修改其他领域包。

## 数据的唯一来源

| 数据 | 所在表 / 来源 | 说明 |
|---|---|---|
| 抽取模式 | `extraction_schemas` | 内置 `paper_card`（v1）由 `EnsureBuiltinSchemas` 写入；含 JSON Schema、`instructions` 与 `x-key-fields` |
| 论文输入文本 | `chunks` + `attachments` + `parsed_docs` | 按 `ordinal, id` 顺序读取 `kind <> 'note'` 且 `(doc_id IS NULL OR parsed_docs.is_current = 1)` 的分块 |
| 机器抽取结果（派生） | `extractions` | 按 `(paper_id, schema_id, schema_version, model, input_hash)` 缓存；可删除重建 |
| 用户修改（用户数据） | `extraction_edits` | 主键 `(paper_id, schema_id, path)`；支持 `set` / `remove` / `add` 与 `locator` 确认；重建派生数据时保留 |

## 主要运行路径

1. **抽取流程（`Service.ExtractPaper`）**（[service.go](../../internal/domain/extract/service.go)）：
   - 校验论文存在性及 `papers.private`（若为私密条目且模型 `IsLoopback() == false`，拒绝发送并返回 `ErrPrivatePaperRemote`）。
   - 加载有序分块并计算 `ComputeChunksInputHash`；命中 `extractions` 缓存（且未设置 `Force`）时直接叠加返回。
   - 若总 token 超过 `MaxInputTokens`（默认 `24000`），按分块边界分段（`splitChunksByTokenBudget`）。
   - 每段构造 `{data, evidence}` 包装模式（`BuildExtractionEnvelopeSchema`）调用 `LLM.Generate`，对返回结果执行 `ValidateJSONSchema`；当 `aisdk.GenerateObject` 返回 `*spec.SchemaValidationError`（封装于 `*spec.NoObjectGeneratedError`）时，适配器映射为永久类错误 `llm.ErrSchema` 并保留原始输出 `RawText`，交由 `runSegmentWithRetry` 按 armari 自身的重试语义将校验错误与原始输出拼入对话历史重试，最多 `2` 次（`DefaultMaxSchemaRetries`）。
   - 为对象数组计算稳定键 `k`（`AssignStableKeys` / `ComputeStableKey`），将 `results[0]` 类索引路径改写为 `results[k=<k>]`（`RemapEvidencePath`），多段输出按 `k` 合并去重（`mergeSegmentOutputs`）。
   - 调用 `ApplyOutputGuards`（[guard.go](../../internal/domain/extract/guard.go)）：`code_url` 必须是合法 http(s) URL，且其主机+路径（忽略大小写、`www.`、末尾 `/` 与 `.git`，容忍 PDF 断行）出现在论文分块文本中，否则丢弃该值及其证据条目。`results` 无引句的行不丢弃，按  保留并标为 `no_quote`。
   - 调用 `VerifyEvidence` 对全部 `chunks` 做引句定位与数值核对，随后在事务中写入 `extractions`（不触碰 `extraction_edits`）。
2. **读取与修改叠加（`Service.GetExtraction` / `ApplyOverlay`）**（[overlay.go](../../internal/domain/extract/overlay.go)）：
   - 没有机器抽取结果时返回 `Extracted=false`、`Message="尚未抽取"`（供 MCP `get_extraction` 与界面使用）。
   - 有结果时按 `schema_version DESC, created_at DESC` 取最新机器结果，依次叠加 `extraction_edits` 中的 `add` → `set` → `remove` 与 `locator` 确认状态，不修改底层 `extractions`。
3. **导出（`ExportJSON` / `ExportMarkdown`）**（[export.go](../../internal/domain/extract/export.go)）：输出叠加后的字段、核对状态及版本/编辑注解。
4. **操作层与批量抽取（[extract.go](../../internal/app/ops/extract.go)）**：
   - `extraction.get` / `extraction.run` / `extraction.export` / `extraction.confirm` / `extraction-edit.{set,add,remove,keep,discard}` / `extraction-schema.list`。
   - `extraction.batch`（支持 `dryRun: true` 统计范围内的 `eligiblePapers`、`skippedCached`、`skippedNoChunks`、`skippedPrivate` 与按 `EstimateSegmentCount` 计算的 `estimatedLlmCalls`，并生成 `planToken` 后入队 `JobExtract`）。
   - `extraction.apply-tags`（将抽取关键词按 `source = "auto"` 写入 `paper_tags` 并保留已有 `"user"` 标签来源，同时刷新 `paper_fts`）。
   - `extraction.list`（按可见性返回叠加用户修改后的紧凑卡片摘要 `tldr`、`paperType`、`method`、`bestResult`，供紧凑表格列按需拉取）。
5. **设置配置与连通性检测（[llm_test_conn.go](../../internal/app/wire/llm_test_conn.go)、[setting.go](../../internal/app/ops/setting.go)、[probe.go](../../internal/app/wire/probe.go)）**：
   - `service.list` 与 `service.probe` 对 LLM 仅返回单一 `"llm"` 服务行（不再重复生成 `"anthropic"` 行），并核验凭据槽（`openai_api_key` / `anthropic_api_key` / `gemini_api_key` / `llm_api_key`）而不回传明文密钥。
   - `llm.test` 在发包与读取密钥前先行执行提供方/预设/API 校验、`privacy.KindLLM` 出站放行与非回环 HTTPS/Origin 审批检查，随后探活轻量模型端点（`404`/`405` 时回退单 token 结构化调用）。

## 状态转换

### 证据核对状态（`evidence[].check`，[evidence.go](../../internal/domain/extract/evidence.go)）

- `no_quote`：引句在 `chunks` 中找不到，或 LLM 未提供对应 `results` 项的引句；证据引句匹配会对 PDFium 断行软连字符（`U+FFFE`、`U+00AD`）及换行连字符做折叠匹配。
- `quote_found`：引句在 `chunks` 中找到，但未同时满足数值、指标与数据集核对；非 `results` 字段自动核对最高到此档。
- `value_in_quote`：仅适用于 `results` 项（含同一稳定键 `results[k]` 拆分出的已定位子字段引句 `.value` / `.metric` / `.dataset` 的合并核对）；在 `quote_found` 基础上，引句同时包含边界安全的 `value`（兼容表头 `%`/单位分离）、`metric`（兼容去括号与常见缩写如 `R@100`）与 `dataset`（`ResultMatchesQuote`）。**自动核对永远不会升级到 `confirmed`**。
- `confirmed`：仅当用户在 `extraction_edits` 中显式调用 `ConfirmEvidence`（或附带 `locator`）后在叠加阶段产生。

### 用户修改与版本兼容（[overlay.go](../../internal/domain/extract/overlay.go)）

- 重抽后若某 `set` 修改对应的稳定键 `k` 在新机器结果中不存在，该修改作为独立项保留并标记 `ItemAnnotation.FromPreviousVersion = true`。
- 若 `edit.SchemaVersion` 与当前抽取的 `schema_version` 不一致，保留显示并标记 `SchemaVersionMismatch = true` 与 `EditSchemaVersion`；由用户通过 `KeepEdit` 升级版本或 `DiscardEdit` 丢弃。

### LLM 错误分类（[llm.go](../../internal/domain/llm/llm.go)）

- `transient`（可重试）：HTTP `408`/`429`/`5xx`、网络临时错误、尝试级超时、损坏的 JSON 响应。
- `needs_user`（不重试）：`ErrNonLoopbackEndpoint`、`ErrInvalidEndpoint`、`ErrMissingAPIKey`、HTTP `401`/`403`/`404`。
- `permanent`（不重试）：非法 `Request`/Schema、`ErrSchema`（模式校验失败，不作为 `transient` 由传输层或任务队列重试）、HTTP `400`/`413`/`422`、`context.Canceled`。

## 重要约束

- **`code_url` 守卫**：模型会为没有开源代码的论文编造仓库、本地路径甚至论文标题，因此只保留在论文文本中出现过的 http(s) URL。论文里引用的第三方仓库无法由此排除。
- **回环限制**：非回环地址必须显式设置 `AllowNonLoopback: true`；默认 `HTTPClient` 同时拦截跳转到非回环地址的重定向。
- **无 PDF 不带定位**：来自 `abstract`（`attachment_id` 为空）的引句可核对为 `quote_found`，但 `Locator` 为 `nil`。
- **用户数据隔离**：`extraction_edits` 仅由用户编辑接口（`SetEdit`/`SetEditTx`、`AddEdit`/`AddEditTx`、`RemoveEdit`/`RemoveEditTx`/`RemoveValueEditTx`、`ConfirmEvidence`/`ConfirmEvidenceTx`、`KeepEdit`/`KeepEditTx`、`DiscardEdit`/`DiscardEditTx`）修改；`*Tx` 变体允许与 `op.RunIdempotentTx` 共享同一 SQLite 写事务；抽取与重建过程只写 `extractions`。未指定 `[k=...]` 的 `AddEditTx` 会自动按模式 `KeySpecs` 或元素值计算不冲突的稳定键 `k`，`SetEditTx` 在 `locator == nil` 时保留已有确认状态而不越权提升或抹除确认。

## 失败时的行为

- 论文不存在返回 `ErrPaperNotFound`；无可用分块返回 `ErrNoChunks`；私密论文尝试发往非回环 LLM 返回 `ErrPrivatePaperRemote`。
- 模式校验连续重试 `2` 次仍失败返回 `ErrSchemaValidation`，不写入部分抽取结果。
- 传输或提供方错误保留 `ErrorClass`（`transient` / `needs_user` / `permanent`），供上游任务队列映射 `jobs.error_class`。

- **评测套件（[eval/extract](../../eval/extract/eval.go)）**：支持对 20 篇基线或 10 篇真实 arXiv 金样卡片（[gold_cards.json](../../eval/datasets/bilingual_arxiv/gold_cards.json)，支持 `paper_file` 引用外部分块）逐字段评估（支持 CJK 字符级 `tokenF1`、数值/百分比/单位归一化与去括号/缩写的 `scoreResults` 模糊匹配）并输出四档证据核对比例；除 `replay` / `ollama` / `openai` / `anthropic` / `gemini` / `openai-compatible` 外，亦支持 `-provider opencodego`（默认 `deepseek-v4.1-flash`，读取 `OPENCODE_API_KEY`）、`-limit`、`-paper-timeout`（默认 `300s`，对临时错误退避重试 1 次、单篇失败记录错误并继续而不中止整轮评测）、在结果中保存 `extractedCard` 与 `evidence` 以便 `-rescore` 离线重算评分，以及逐篇原子持久化 `-json-out` 与 `-resume`（跳过已成功论文并重跑失败或缺失论文）。
  - **真实论文基线集**：`papers_real.json`（20 篇真实 arXiv 论文的解析文本，金样为模型撰写、未经人工核对；数据不入库，重建方法见 [eval/datasets/bilingual_arxiv/README.md](../../eval/datasets/bilingual_arxiv/README.md)）；每个金样条目带逐字引句 `gold_evidence`。`-provider replay` 在没有录制响应时用金样构造"金样预言机"响应，离线自测播种、模式校验、证据定位和评分（满分为 1.0）。首次真实模型基线（`opencodego` / `deepseek-v4.1-flash`，宏平均 36.2%，对模型撰写金样），报告 JSON 可用 `-rescore` 离线复算。

## 验证命令

```sh
CGO_ENABLED=0 go test -v ./internal/domain/llm/... ./internal/domain/extract/... ./eval/extract/...
CGO_ENABLED=0 go run ./eval/extract
CGO_ENABLED=1 go test -race -count=1 ./internal/domain/llm/... ./internal/domain/extract/...
# 可选实机 OpenCode Go 验证（需显式提供密钥与 -tags live 或 eval/extract）：
OPENCODE_API_KEY=... CGO_ENABLED=0 go test -tags live -v -run TestOpenCodeGoNativeLiveProtocols ./internal/domain/llm
OPENCODE_API_KEY=... CGO_ENABLED=0 go test -tags live -v -run TestOpenCodeGoLivePaperCardExtraction ./internal/domain/extract
OPENCODE_API_KEY=... CGO_ENABLED=0 go run ./eval/extract -dataset eval/datasets/bilingual_arxiv/gold_cards.json -provider opencodego -model deepseek-v4.1-flash -json-out .artifacts/eval-extract-opencodego.json -resume
make fmt vet test
```
