# 在线论文搜索（`discover`）

负责在应用内并发搜索十个学术数据源（八个公开 HTTP 接口加经 MCP 接入的 Lacuna Research 和 alphaXiv）、跨源去重合并字段、标记本地文献库已有条目，并将选中结果转换为可导入文献库的 [`model.Paper`](../../internal/domain/model/paper.go)。

## 1. 职责与边界

- **`internal/domain/model/discover.go`**：定义跨包共享的数据源标识常量（`DiscoverSource*`）、执行状态常量（`ProviderStatus*`）、数据源状态与限流额度结构体（[`DiscoverProviderStatus`](../../internal/domain/model/discover.go)、[`DiscoverRateLimit`](../../internal/domain/model/discover.go)）；包内搜索查询、结果与响应结构体（[`Query`](../../internal/domain/discover/types.go)、[`Result`](../../internal/domain/discover/types.go)、[`Response`](../../internal/domain/discover/types.go)）定义在 `internal/domain/discover/types.go`。
- **`internal/domain/discover`**：
  - 统一数据源接口 [`Provider`](../../internal/domain/discover/types.go)（`Name()` 与 `Search(ctx, Query) ([]Result, error)`），涵盖十个数据源：
    - [`ArXivProvider`](../../internal/domain/discover/arxiv.go)（arXiv Atom API）
    - [`CrossrefProvider`](../../internal/domain/discover/crossref.go)（Crossref REST `/works`）
    - [`DBLPProvider`](../../internal/domain/discover/dblp.go)（DBLP publication search API）
    - [`OpenAlexProvider`](../../internal/domain/discover/openalex.go)（OpenAlex `/works`）
    - [`SemanticScholarProvider`](../../internal/domain/discover/s2.go)（Semantic Scholar Graph API）
    - [`EuropePMCProvider`](../../internal/domain/discover/europepmc.go)（Europe PMC REST `resultType=core`）
    - [`PubMedProvider`](../../internal/domain/discover/pubmed.go)（NCBI PubMed E-utilities `esearch` + `efetch`）
    - [`OpenReviewProvider`](../../internal/domain/discover/openreview.go)（OpenReview api2 `/notes/search`）
    - [`LacunaProvider`](../../internal/domain/discover/lacuna.go)（Lacuna Research 远程 MCP 服务，见下）
    - [`AlphaXivProvider`](../../internal/domain/discover/alphaxiv.go)（alphaXiv 远程 MCP 服务，需账户）
  - **MCP 数据源基础层** [`mcp_client.go`](../../internal/domain/discover/mcp_client.go)：[`sourceClient.callMCPTool`](../../internal/domain/discover/mcp_client.go) 用官方 MCP Go SDK 的 `StreamableClientTransport` 建立一次性短会话（连接、调用一个工具、关闭；关闭独立 SSE，不重试），每个源只调用自己写死的一个只读工具（Lacuna 是 `search_lacuna`，不调用 `tools/list`）。会话里的每个 HTTP 请求都走该源经 `privacy.WrapClient` 包装的客户端并带 `RequestMeta`，响应体上限 8 MiB；调用前复用 [`sourceClient.acquire`](../../internal/domain/discover/client.go)（启用检查、隐私预检与审计记录、429 冷却、限速等待），429 经 [`noteRateLimited`](../../internal/domain/discover/client.go) 进入同一套指数冷却。工具结果优先读 `structuredContent`，没有则解析首个 JSON 文本内容；`isError` 含 quota/limit 字样归 `needs_user`，其余归 `transient`；服务端 JSON-RPC 错误归 `permanent`。[`SourceConfig.MCPBearer`](../../internal/domain/discover/types.go) 是需要登录的 MCP 源（alphaXiv）的认证钩子：每个请求附 `Authorization: Bearer`，有它时 401/403 归 `needs_user`；钩子返回的错误若匹配 [`ErrNeedsUser`](../../internal/domain/discover/types.go)（未连接、授权过期、批准被撤销），则不发请求、直接归 `needs_user`。[`callMCP`](../../internal/domain/discover/mcp_client.go) 返回原始工具结果，给结果是文本而非 JSON 的源（alphaXiv）。Provider 可实现 `Timeout()` 覆盖服务级默认超时（Lacuna 15 秒）。
  - 数据源名汇总：[`canonicalDiscoverSources`](../../internal/domain/discover/defaults.go) 是唯一的有序列表，[`ForEachSourceConfig`](../../internal/domain/discover/defaults.go) 与 [`EnabledMap`](../../internal/domain/discover/defaults.go) 供 `ops`、`wire`（启用表、HTTP 客户端注入、配置指纹）使用，不再逐源手写；平台层的 `config/validate.go` 不能引用领域层，保留自己的名单，由 `TestConfigAcceptsEveryCanonicalDiscoverSource` 防止漂移。
  - 并发编排与超时隔离：[`Service.Search`](../../internal/domain/discover/service.go)。
  - 跨源去重、字段优先级合并与相关性排序：[`DeduplicateAndMerge`](../../internal/domain/discover/dedupe.go)、[`RankResults`](../../internal/domain/discover/dedupe.go)。
  - 本地文献库查重接口 [`LibraryMatcher`](../../internal/domain/discover/types.go) 与内存实现 [`SliceLibraryMatcher`](../../internal/domain/discover/service.go)。
  - 结果转换函数 [`ToPaper`](../../internal/domain/discover/service.go)，输出供上层导入和 `fetch_pdf` 流水线使用的 [`model.Paper`](../../internal/domain/model/paper.go)。
- **边界**：不抓取网页，不做浏览器插件，不直接写 SQLite 或调用 `internal/domain/library`；不引用 `github.com/egoist/mygo`。

## 2. 数据的唯一来源

- **隐私策略**：外部 HTTP 请求全部经 [`privacy.Checker`](../../internal/domain/privacy/privacy.go) 预检与 [`privacy.WrapClient`](../../internal/domain/privacy/privacy.go) 拦截（包括重定向跳点）；未传入 `Privacy` 时按 fail-closed 设为 `ModeOffline`。
- **本地查重结果**：`Result.InLibrary`、`LibraryPaperID` 与 `MatchReason` 仅来自调用方注入的 [`LibraryMatcher`](../../internal/domain/discover/types.go)。
- **限流与额度信息**：OpenAlex 等接口的额度信息直接解析响应头 `x-ratelimit-*`（`X-RateLimit-Limit`、`X-RateLimit-Remaining`、`X-RateLimit-Reset`、`X-RateLimit-Limit-USD`、`X-RateLimit-Remaining-USD`、`X-RateLimit-Cost-USD`）。

## 3. 主要运行路径

1. **查询归一化与隐私判定**：[`normalizeQuery`](../../internal/domain/discover/client.go) 规范关键词、作者、年份范围（自动纠正倒置区间）及每源条数上限（默认 `10`，上限 `50`）。[`classifyQueryRequestKind`](../../internal/domain/discover/client.go) 在纯 DOI/arXiv 编号查询时选用 `privacy.KindScrapeIdentifier`，其余关键词/作者/年份查询选用 `privacy.KindScrapeTitle`，并经 `PrivacyRecorder` 记录决策事件。
2. **默认预选与用户覆写优先级**：[`defaults.go`](../../internal/domain/discover/defaults.go)（[`DefaultAllSourcesConfig`](../../internal/domain/discover/types.go)、[`DefaultSourceEnabled`](../../internal/domain/discover/defaults.go)、[`ResolveEffectiveConfig`](../../internal/domain/discover/defaults.go)、[`ListSourceDescriptors`](../../internal/domain/discover/defaults.go)）规定初次默认预选 `arxiv`、`openalex`、`crossref`、`openreview`，配置 `semanticscholar_api_key` 后默认加选 `semanticscholar`；`dblp` 因 Anubis 反爬挑战默认关闭并给出 [`ReasonDBLPDefaultOff`](../../internal/domain/discover/defaults.go)；`europepmc`、`pubmed` 与 `lacuna` 默认不勾选；持久化用户开关 `discover.sources.<source>`（[`config.DiscoverSettings`](../../internal/platform/config/schema.go)）**取消勾选优先**于默认值与 API key，而单次查询传入显式 `sources` 可直接启用默认关闭的数据源。[`NewService`](../../internal/domain/discover/service.go)（`SearchSources`）与 [`DiscoverServiceAdapter`](../../internal/app/ops/discover.go) 在跨次检索和订阅查询间复用共享限速器与 429 冷却状态，并在 `discover.search` / `Container.NewDiscoverBackend` 中占用调度器共享 `"scrape"` 限流池。
3. **并发扇出**：[`Service.Search`](../../internal/domain/discover/service.go) / [`Service.SearchSources`](../../internal/domain/discover/service.go) 为每个已启用的 `Provider` 分配独立超时上下文（默认 [`DefaultProviderTimeout`](../../internal/domain/discover/types.go) = 8 秒，实现了 `Timeout()` 的源如 Lacuna 用自己的 15 秒）并发请求；已禁用的数据源直接标记 `disabled`，不发出网络请求。
4. **跨源去重合并**：[`DeduplicateAndMerge`](../../internal/domain/discover/dedupe.go) 按优先级 `规范化 DOI` → `规范化 arXiv 编号` → `规范化标题 + 年份（±1 年，且不合并两个不同的非 arXiv DOI）` 聚类，按正式出版物优先于预印本的规则合并字段、收集 `Sources` 与 `SourceURLs`、保留最大 `CitationCount`，并仅依据明确开放获取判定证据（`oa_evidence`）计算 `OpenAccessPDFURL` 与 `CanDownloadPDF`。
5. **排序与本地两级查重标记**：[`RankResults`](../../internal/domain/discover/dedupe.go) 结合标识符精确匹配、标题相似度、关键词覆盖、作者匹配及多源共识排序；随后调用 [`LibraryMatcher.MatchPaper`](../../internal/domain/discover/types.go) 执行两级库内查重（[`SetDiscoverLibraryMatch`](../../internal/domain/discover/types.go)）：
   - `confirmed`：DOI 或 arXiv 编号命中本地条目，`InLibrary = true`；
   - `suspected`：仅归一化标题 + 年份（±1 年）命中且双方不存在 DOI 或 arXiv 冲突，`InLibrary = false`（通过 `LibraryPaperID` 与 `Extra["library_match"]` 保留疑似关联）。
6. **Lacuna 映射**：[`lacuna.go`](../../internal/domain/discover/lacuna.go) 把关键词（加作者名，Lacuna 只接受作者 ID）作为 `query`，`search_type=paper`、`sort=relevance`，年份映射为 `date_from`/`date_to` 并在本地再过滤一次。结果不含作者和摘要（不逐篇追加 `get_paper` 请求，服务端要求"少量调用"）；跨源去重按 DOI 或 arXiv 编号合并，`lacuna` 排在所有字段优先级末尾。`10.48550/arXiv.*` DOI 只用来补 `ArXivID`；只有有 arXiv 编号（用 arXiv PDF）或 `openreview.net/pdf` 链接才算开放获取依据，`doi.org` 与出版社 PDF 不算；`published_date` 在 `date_precision=year` 时不当作真实日期。
7. **转入文献库**：[`ToPaper`](../../internal/domain/discover/service.go) 将 `OpenAccessPDFURL` 与 `oa_evidence` 分别写入 `model.Paper.Extra` 的 `open_access_pdf_url` 与 `oa_evidence` 键，供 `fetch_pdf` 校验使用。前端 [`addDiscoverResultToLibrary`](../../src/features/discover/state/discover.ts) 对所有来源一视同仁：结果有 DOI 或 arXiv 编号但缺作者时调用 `import.identifier`（走正常识别、补全和 PDF 下载流水线）；其余按结果元数据 `paper.create`，缺作者时再排一次 `paper.refresh`（尽力而为，受联网模式约束）。

## 4. 状态转换

每个数据源在 `DiscoverResponse.Providers` 中返回以下状态之一：

```
启用检查 ──(未启用)──────────────────────────────► disabled（不发起请求）
   │
   ├──(隐私拒绝 / 超时 / HTTP 错误 / 反爬挑战)────► error（附 ErrorClass）
   │
   ├──(HTTP 429 或冷却退避窗口内)────────────────► rate_limited（附 RateLimit）
   │
   └──(HTTP 2xx，含 0 条结果)────────────────────► ok（附 Count、DurationMs、可选 RateLimit）
```

## 5. 重要约束

- **不带默认用户身份**：Crossref `mailto`、OpenAlex `api_key`（密钥槽 [`SlotOpenAlexAPIKey`](../../internal/platform/secret/secret.go)）、Semantic Scholar `x-api-key`（[`SlotSemanticScholarAPIKey`](../../internal/platform/secret/secret.go)）、PubMed `api_key`（[`SlotPubMedAPIKey`](../../internal/platform/secret/secret.go)）默认均为空且不发送，仅在用户显式配置时附带；`config.toml` 的 `[discover]` 保存持久化 `sources` 勾选覆盖（`discover.sources`）。
- **独立限速与防重试风暴**：每个数据源持有独立的 [`sourceClient`](../../internal/domain/discover/client.go)（PubMed 的 `esearch` 与 `efetch` 共用同一实例以守住 3 请求/秒上限；Semantic Scholar 有 key 时 1 请求/秒）。持锁期间仅更新时间戳，绝不在锁内休眠或 I/O。收到 HTTP 429 时不进行循环重试，而是进入指数退避冷却期（5s 起，上限 60s），冷却期间直接返回 `rate_limited`。
- **不绕过反爬验证**：DBLP 返回 HTML 质询页（如 Anubis）时直接返回 `error`（`needs_user`），不尝试求解或绕过。
- **开放获取 PDF 标记**：仅采信有明确 OA 证据的 `https: / ` 链接（`arxiv`、`openalex.best_oa_location.is_oa`、`openalex.primary_location.is_oa`、`europepmc.isOpenAccess`、`europepmc.availability_oa`、`semanticscholar.isOpenAccess`、`openreview.pdf`，并预留 `unpaywall`），拒绝 Crossref 普通 `application/pdf` 链接或 OpenAlex 未经 `is_oa` 验证的 `primary_location`；`Extra` 中统一使用 `open_access_pdf_url` 与 `oa_evidence`。实际下载交给已有的 `fetch_pdf` 流水线处理。

## 6. 失败时的行为

- **单源隔离**：单个数据源超时（8s）、网络错误、反爬挑战或限流不会取消或阻塞其他数据源的结果返回。
- **离线与只读隐私保护**（含 MCP 源，Lacuna 同样遵守）：`ModeOffline` 下预检直接拒绝（`privacy.ErrOffline`），零网络请求、零限速等待；`ModeIdentifiersOnly` 下拦截关键词/标题搜索（`privacy.ErrTitleQueryNotAllowed`）。
- **错误与诊断脱敏**：[`sanitizeTransportError`](../../internal/domain/discover/client.go) 与 [`redactSensitiveText`](../../internal/domain/discover/client.go) 对传输错误与 HTTP 错误响应片段剥离 URL 查询参数、API key、Crossref `mailto` 与用户检索词，仅保留来源、协议主机与必要错误原因（同时保留 `errors.Is` 错误链，I13）。
- **额度用尽提示**：OpenAlex 返回 `x-ratelimit-remaining: 0`、`x-ratelimit-remaining-usd: 0` 或 HTTP 429 时，`RateLimit.Exhausted` 置为 `true` 并生成 `QuotaNotice` 提示用户配置免费 API key。

## 7. 验证命令

```sh
# 单元测试（httptest + testdata 录制回放，不访问外网；Lacuna 用进程内假 MCP 服务器回放 `testdata/lacuna_search_*.json`）
CGO_ENABLED=0 go test -v -count=1 ./internal/domain/discover/...

# 并发竞争检查
CGO_ENABLED=1 go test -race -count=1 ./internal/domain/discover/...

# 可选：对真实 Lacuna 服务做一次匿名检索（默认跳过）
ARMARI_LIVE_LACUNA=1 CGO_ENABLED=0 go test -run TestLacunaLiveAnonymous ./internal/domain/discover/

# 实时联调各数据源（会访问真实网络）
CGO_ENABLED=0 go run ./eval/discover -q "attention is all you need"

# 全仓检查
make check
```

## 8. alphaXiv 账户连接

alphaXiv 需要用户自己的账户。本步只做连接、断开和状态，搜索接入（provider）随后提供，所以 alphaXiv 在源列表里出现但禁用（芯片置灰，提示"即将支持"）；`discover.list` 为它追加 `auth`（`connected`/`not_connected`/`expired`）、`authMethod`（`oauth`/`api_key`）、`canConnect`、`quotaNote` 字段。

- 通用 OAuth 客户端在 [`internal/platform/oauthclient`](../../internal/platform/oauthclient/oauthclient.go)；alphaXiv 的接线在 [`internal/app/wire/alphaxiv_auth.go`](../../internal/app/wire/alphaxiv_auth.go)，令牌存 `alphaxiv_oauth` 槽位（JSON，含动态注册的 `client_id`），API key 存 `alphaxiv_api_key`（两者都有时优先 API key；`discover.list` 的 `hasOauth` 表示 OAuth 凭据存在，此时即使用 key 连接，界面仍显示“断开 OAuth”）。只读密钥后端（`headless_readonly`）`canConnect=false`，只能用 key。
- 操作 `discover-auth.begin|wait|disconnect`（注册表要求 `名词.动词`，所以不是 `discover.auth.*`）：桌面与 CLI 可用，MCP 关闭，HTTP 仅本机。`begin` 在本机宿主打开浏览器。
- 隐私：授权服务器必须与 MCP 端点同源，共用"发现"批准；`offline`/`no_upstream`/`identifiers_only` 下不发出任何请求（`begin`、刷新、撤销都先过预检）。令牌与授权码不进日志、错误和事件（`TokenError` 只带状态码和错误码）。
- 步骤 3 接线：provider 设置 `cfg.AlphaXiv.MCPBearer = c.AlphaXivBearer`，把 `errors.Is(err, oauthclient.ErrNeedsReconnect)` 归 `needs_user`。
- 界面：[`AlphaXivAccount.ts`](../../src/features/discover/view/AlphaXivAccount.ts)（Discover 页账户行：状态、连接/断开、API key 表单与帮助链接、额度提示、撤销失败提示）。ui-lint 用 `discover-alphaxiv-*` 六个状态（播种事件，不碰后端）。
- 测试：假授权服务器（元数据、DCR、授权重定向、换令牌、刷新、撤销失败）；错误路径含 state/iss 不符、用户取消、超时、端口占用。`make check` 不访问真实 alphaXiv。

## 9. alphaXiv 搜索

范围只有"在发现里搜索 + 加入文献库"，不做元数据补全、书库同步和 AI 卡片。账户连接见上一节。

- [`alphaxiv.go`](../../internal/domain/discover/alphaxiv.go)：只调用写死的 `discover_papers`（账户的其他工具一律不调用）。查询映射：关键词（加作者名，写成"by <作者>"）作为 `question`；取至多 4 个去停用词的词作为 `keywords`；`difficulty` 固定 3；`prioritize=default`；年份映射为 `published_after`/`published_before`；条数在本地截断。超时 90 秒，不做应用层重试，最小间隔 2 秒。
- 结果解析：文档只说是"带 `[ID=...]`、标题、alphaXiv 链接、首次发表日期、机构、投票和浏览数、摘要预览的文本列表"，没有给精确格式，所以解析器按内容而不是位置：优先读结构化内容或 JSON 文本（`results`/`papers` 数组），否则按文本分块（以 `[ID=` 为界，没有则按编号列表）。每条必须能得到 arXiv 编号（alphaXiv 或 arXiv 链接、`[ID=]` 句柄、`arXiv:` 引用，最后才是裸编号），没有就丢弃；其余字段尽力读取。机构放 `Extra["alphaxiv_orgs"]`，不当作者；类型是预印本，开放获取按 arXiv 规则。`alphaxiv` 在字段优先级里排在其他源之后，摘要预览只在没有其他源时使用。**精确格式尚未用真实账户验证**。
- 认证与状态：[`wire.Container.alphaXivBearerForDiscover`](../../internal/app/wire/discover_subs.go) 把 `AlphaXivBearer`（API key 优先，其次 OAuth 令牌）接到 `SourceConfig.MCPBearer`，并把"需要重新连接"和策略拒绝包成 `discover.ErrNeedsUser`；`AlphaXivResourceURL` 覆盖端点（测试、自托管）。`discover.list` 在 [`overlayAlphaXivSource`](../../internal/app/ops/discover_auth.go) 里把账户状态叠加到 alphaXiv 条目：账户未连接时 `enabled=false` 并带 `disabledReason`，前端芯片置灰（不再有"即将支持"）。
- 订阅：alphaXiv 每次搜索耗账户额度，`subscription.create/update` 拒绝它，检索式订阅的 `RunQuery` 也一律排除。
- 隐私：用途 `discover`，批准键为 `(库, 发现, https: / api.alphaxiv.org)`；`offline`、`no_upstream`、`identifiers_only` 下不发请求；检索词预检与其他源相同。
- 测试：`alphaxiv_test.go`（假 MCP 服务端：文本与结构化解析、请求参数、只调用允许的工具、401/403/429/503/配额错误分类、冷却、未连接零请求、格式错误、离线零请求）；`wire/alphaxiv_discover_test.go`（未连接→需要用户，API key→可搜索）；`ops/subscription_sources_internal_test.go`；前端芯片测试。真实服务只在 `-tags external_integration` 且设置 `ARMARI_LIVE_ALPHAXIV_KEY` 时才测，`make check` 不访问。

## 10. 逐源出结果（discprog）

问题：一次多源搜索要等最慢的源（alphaXiv 可到 90 秒超时），快源的结果被一起挡住。

做法（前端，后端不变）：`discover.search` 本来就接受 `sources` 子集，所以 [`searchDiscover`](../../src/features/discover/state/discover.ts) 对每个勾选的源各发一次调用并行等待，每个源返回就合并进列表。没有新建传输；ops 没有部分结果事件，所以没有选"在进度通道里带部分结果"的方案。MCP 和命令行仍走一次多源调用。

- 状态：`runs[]`（每源 `pending/done/failed/cancelled`、下一页游标、已取行数、后端给的源状态）。`loading` 在所有源结束或取消时才变假。
- 合并：[`mergeDiscoverItems`](../../src/features/discover/state/discover.ts) 按规范化 DOI、arXiv 编号（含 `10.48550/arXiv.` DOI）、标题加年份（DOI 冲突或年份不同不合并）识别同一篇；就地补全缺字段并合并来源，新论文追加，已显示行不动。排序因此是"先到先显示"，不再是后端的跨源相关度排序；摘要等字段按先到者为准，不按后端的字段优先级（这是已知取舍）。
- 取消：`cancelDiscoverSearch` 递增代数、把 `pending` 的源标为 `cancelled`；每次搜索持有一个 `AbortController`，其 `signal` 随每个按源的 `discover.search` 传到后端，取消后 ctx 一路传到 `AcquirePool` 和 HTTP 调用，`discover:<source>` 槽位立即释放；晚到的结果被丢弃。被取消的“加载更多”保留该源的游标并回到 `done`+`hasMore`，可再次加载；首页被取消的源为 `cancelled`。新搜索同样让旧搜索的结果作废。
- 加载更多：对 `done` 且有游标的源各取下一页；`total` = 已显示行数 + 各源剩余数（跨源重复会略高估）。
- 界面：芯片上 `pending` 显示转圈、失败显示叉；芯片下方的状态行显示各源"检索中/N 条/错误/已停止"；检索中出现"停止"按钮。
- 测试：[`discoverProgress.test.ts`](../../src/features/discover/state/discoverProgress.test.ts)（快源先显示、乱序到达、失败源、取消丢弃晚到结果、新搜索作废旧搜索、加载更多、合并规则）；ui-lint 状态 `discover-progress`（一个源完成、一个失败、alphaXiv 检索中）。
