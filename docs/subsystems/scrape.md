# 隐私判定与元数据补全（`privacy` / `scrape`）

负责对外请求的隐私闸门、PDF 首页线索提取、六个元数据数据源的查询与交叉核对、字段级合并、DOI 撤稿/更正检查以及 arXiv/OA 开放获取 PDF 的安全下载。

## 1. 职责与边界

- **`internal/domain/privacy`**：
  - 维护全局联网模式（`offline` / `identifiers_only` / `identifiers_and_title`）、按数据流类别的开关（`RequestKind`）以及非回环服务（`parse` / `embed` / `llm`）的显式确认清单。
  - 提供 [`RoundTripper`](../../internal/domain/privacy/privacy.go) 与 [`WrapClient`](../../internal/domain/privacy/privacy.go)，拦截所有对外 HTTP 请求及每次重定向跳。
  - **边界**：只判定"请求是否允许发出"，不持有密钥、不读写数据库。
- **`internal/domain/scrape`**：
  - `identify`：通过 `pdftext.Extractor` 与 `internal/domain/ident` 提取首页文本、文档元数据、DOI/arXiv 候选与标题线索；[`ExtractURLIdentifiers`](../../internal/domain/ident/url.go) 负责本机从 URL 提取百分比编码 DOI（并剥离视图及 `.pdf`/`.html` 后缀）与 arXiv 编号，供 `importer.ParseIdentifier` / `ClassifyPastedText` 在本地粘贴与导入路径使用（MCP `import_identifier` 继续拒绝任意出版商 URL）。
  - 数据源抓取：实现 [`Scraper`](../../internal/domain/scrape/types.go) 接口（arXiv API、Crossref、DBLP、OpenAlex、Semantic Scholar，以及 [`NewPubMedScrapers`](../../internal/domain/scrape/pubmed.go) / [`NewPubMedClient`](../../internal/domain/scrape/pubmed.go) 依托共享 [`internal/domain/provider/pubmed`](../../internal/domain/provider/pubmed/pubmed.go) 按精确引用 `[DOI]`、严格过滤的 PMID 或 `field=title` 生物医学标题补全摘要、中英文双摘要 `OtherAbstract`、CJK `<VernacularTitle>` 回退、期刊、MeSH/关键词与 PMCID 链接，支持可选 API Key 从 3 req/s 提速至 10 req/s 并在错误链与日志片段中对原始及 URL 编码密钥脱敏）。[`NewDefaultScrapers`](../../internal/domain/scrape/registry.go) 把 PubMed 排在最后作为生物医学兜底（`FallbackScraper`：只在没有其他来源匹配或条目已有 `Draft.PMID` 时才查，已被 Crossref 等匹配的条目不向 NCBI 发请求），`wire.buildScrapers` 注入 NCBI API Key，请求受联网模式、私密条目与出站批准约束。
- **`internal/domain/retraction`**：
  - 在线撤稿与更正检查：[`Checker.Check`](../../internal/domain/retraction/retraction.go) 针对非私密且具备有效 DOI 的条目，查询 Crossref `/works/{doi}`（解析 `updated-by`、`relation.is-retracted-by` / `is-corrected-by` / `has-expression-of-concern` 及 Retraction Watch 开放字段，规范化带空格或复合类型名并按 `label` 回退，严格区分通告本身的 `update-to` 且禁止无时间戳撤稿被历史 `reinstatement` 误清除）与 OpenAlex `is_retracted`，输出 `retracted` / `concern` / `corrected` / `clean` / `unchecked` 状态及通知 DOI、日期、原因，并提供 `Extra["retraction"]` 缓存序列化辅助函数；全程经 `privacy.Checker` 与 [`OutboundAuthorizer`](../../internal/domain/retraction/retraction.go)（含重定向每跳，缺少 `Authorizer` 时 fail-closed 拒绝外发，且不以部分/空体错误响应误判 `clean`）门控，私密条目与 `offline`/`no_upstream` 零网络请求。
  - 接线：[`runRetractionCheckStage`](../../internal/app/pipeline/retraction_check.go) 是 `retraction_check` 作业（扫描模式逐篇扇出、单篇模式查询；没有 scrape 后立即入队，新条目由扫描接手，避免批量导入时的请求突发）。只有撤稿/关注声明/更正写入 `papers.extra.retraction`（含检查时的 DOI；“无”即缺省，所以首次检查不改 `updated_at`），用单条 `json_set`/`json_remove` 写，不经过富化路径；检查时间和 DOI 记在 `retraction_checks` 水位表，DOI 变了水位失效、下次扫描重查，DOI 被清空则删除已存结果。视图（`RetractionView`）只在结果的 DOI 与条目当前 DOI 一致时显示。`unchecked` 结果（未知 DOI、被撤销的来源、OpenAlex 日额度耗尽的 `quota` 结果）推进水位而不重试，瞬时错误才重试。`wire` 的 [`retractionAuthorizer`](../../internal/app/wire/retraction.go) 复查私密位、库网络模式和 `metadata` 用途的隐私策略；限流器把 Crossref 映射到 `scrape` 池、OpenAlex 映射到 `openalex` 池，冷却双向共享。`paper.get`/`paper.list` 带类型化的 `retraction` 视图，库列表显示徽标、详情显示横幅并链接通知。
  - 逐站点抓取：[`SiteRegistry`](../../internal/domain/scrape/sites/sites.go) 加载内嵌数据驱动适配器表 [`sites.json`](../../internal/domain/scrape/sites/sites.json)（覆盖 IEEE Xplore、ACM DL、Springer、Nature、ScienceDirect、Wiley、MDPI、ACL Anthology、PMLR、NeurIPS、CVF、OpenReview、JMLR、PubMed/PMC、arXiv、bioRxiv/medRxiv 及通用 Highwire/Dublin Core/JSON-LD 回退），通过 [`ProviderLimiter`](../../internal/domain/scrape/sites/sites.go) / [`NewSiteRegistry`](../../internal/app/wire/site_gate.go) 接入共享 [`ProviderPool`](../../internal/platform/sched/limiter.go)（按 `"site:<id>"` 控制并发与 `429` 冷却），同时执行每站点独立限速与 `Retry-After` 冷却、`privacy.Checker`（`KindScrapeIdentifier`，`offline`/`no_upstream` 及私密条目 fail-closed 拒绝，`identifiers_only` 允许已批准的 URL 抓取）与 [`DeviceSiteOutboundGate`](../../internal/app/wire/site_gate.go)（`device.PurposeSiteScrape`）逐跳校验请求与重定向；优先提取结构化书目元数据（防止包含 Turnstile/CAPTCHA 字样的论文误报），仅在缺少结构化元数据时识别并拒绝反爬/登录页（`ErrAntiBotChallenge` -> `needs_user`，绝不绕过），且仅对已验证开放获取站点或显式开放许可记录 `OpenAccessEvidence`；`scrape.site` 签发 `CandidateToken` 供 `scrape.apply`（经 `ApplyEnrichmentTx` 保留按字段来源、`citation_key`、OA 证据、摘要分块及下游作业）端到端落库。
  - Google Scholar 入口：[`PrepareScholarSearch`](../../internal/domain/scrape/scholar.go) / `scholar.search`（由 `scrape.search` 与 `metadata.candidates` 在 0 命中时通过 `ScholarFallback` 与 `disclosureKey: "scholarDisclosure"` 提示）强制在用户显式手势确认（`confirm: true`）前先展示隐私披露，并在无 GUI 能力的宿主机上对 `openBrowser: true` 返回 `unsupported`，在 `offline`、`no_upstream`、`identifiers_only` 及私密条目下拒绝外发；绝不自动抓取 Scholar。
  - 交叉核对与合并：将标识符查回的标题与首页文本比对，拒绝不匹配的标识符并回退标题搜索；输出 [`Patch`](../../internal/domain/scrape/types.go)，通过 [`PatchApplier`](../../internal/domain/scrape/types.go) 接口交由上层写入文献库。
  - `fetch_pdf`：M1 按 arXiv 编号下载 PDF，执行 HTTPS、重定向次数与跳点协议、200 MB 上限及 `%PDF-` 魔数校验。
  - **边界**：不直接依赖 `internal/platform/store` 或写 SQLite 表；`mygo` 不进入这两个包。

## 2. 数据的唯一来源

- **隐私策略**：由上层（配置/设置模块）构造并同步到 [`Manager`](../../internal/domain/privacy/privacy.go)；通过 [`NewDynamicManager`](../../internal/domain/privacy/privacy.go) 与 [`PolicySource`](../../internal/domain/privacy/privacy.go) 在每次请求/检查前比对 SQLite `settings["config_revision"]`，版本变化时在单次只读快照事务中重载策略（[`BuildPrivacyPolicySnapshot`](../../internal/app/wire/privacy.go)），确保运行中的 stdio MCP 等并行进程在桌面撤销联网或端点授权后立即拒绝外发；未初始化、无法识别的 `NetworkMode` 或读取/解码修订失败均按 fail-closed 拒绝（调用方自身上下文取消仅拒绝当次请求）。
- **单次请求上下文**：每次 HTTP 请求必须通过 [`WithRequestMeta`](../../internal/domain/privacy/privacy.go) 携带 [`RequestMeta`](../../internal/domain/privacy/privacy.go)（含 `RequestKind`、`PaperID`、`Private`）；缺少 `RequestMeta` 一律拒绝（`ErrMissingRequestMeta`）。
- **字段锁定状态**：已有条目的 `papers.field_sources` 中标记为 `"user"` 的字段是用户修改的唯一权威来源，[`MergePatches`](../../internal/domain/scrape/merge.go) 永不覆盖。

## 3. 主要运行路径

1. **HTTP 隐私闸门**（[`RoundTripper.RoundTrip`](../../internal/domain/privacy/privacy.go)）：
   - 提取上下文中的 `RequestMeta` → 调用 `Checker.CheckContext` / `Checker.Check`（[`Manager.CheckContext`](../../internal/domain/privacy/privacy.go) 先向 `PolicySource` 核对 `config_revision`，必要时重载已提交策略）→ 检查功能开关、私密条目标记、`NetworkMode`（对 `KindScrapeTitle` 在 `identifiers_only` 下拒绝）、以及本地可运行服务（`KindParse` / `KindEmbed` / `KindLLM`）的回环/已确认非回环地址。
   - 任何重定向后的新 URL 也会再次经过 `RoundTrip`，阻断从回环或已允许域名重定向到未确认非回环主机。
2. **本地线索提取**（[`Identify`](../../internal/domain/scrape/identify.go) / [`IdentifyFromPage`](../../internal/domain/scrape/identify.go) / [`local_meta.go`](../../internal/domain/scrape/local_meta.go)）：
   - 通过 [`IdlePDFium`](../../internal/domain/scrape/identify.go) 懒加载 `pdftext.PDFiumExtractor`（默认空闲 `10s` 后自动通过 `release` / `closeIfIdle` 关闭池并触发 `runtime.GC()` + `debug.FreeOSMemory()` 回收 Go 堆与 OS 可回收页，并支持再次获取；仅停机时调用 `Close()` 并返回 [`ErrIdlePDFiumClosed`](../../internal/domain/scrape/identify.go)），读取第 1 页与页数、PDF 文档 Info 与 Catalog `/Metadata` XMP 元数据（忽略内嵌插图 XObject 的 XMP），并预留 [`HeaderParser`](../../internal/domain/scrape/identify.go) 接口供 GROBID 首页解析接入；[`pdftext`](../../internal/domain/pdftext/lines.go) 结合 PDFium 空格流与字符框间隙合并小型大写字母（small-caps）并按大水平间隔切分并列作者，[`GuessTitle`](../../internal/domain/pdftext/title.go) 规范化全大写标题为保留缩写词的 Title Case 并修复冒号前空格与拆字。
   - 借助 `ident.FindDOIMatches`、`ident.FindArXivIDs`、`ident.ReferencesOffset` 与 `pdftext.GuessTitle` 收集候选标识符（区分页边 arXiv 垂直水印 `OriginArXivStamp`、Catalog XMP `OriginXMP`、原始导入文件名 `OriginFilename` 与正文/参考文献区），在可信时优先采用一致的嵌入 XMP/Info 标题与作者（离散 XMP `dc:creator` 条目不做无逗号空格拆人名，`xmp:CreateDate` 不视为发表年份），并通过 `extractLocalAuthors`（跳过页边水印行、支持 Unicode/CJK 姓名带数字或希腊字母上标转为分隔符、拆分无逗号并列作者并过滤机构名）与 `extractLocalYear`（首页题头与版权/会议注脚优先于 XMP 日期回退）提取作者与年份；`identify` 阶段以 `"identify"` 来源写入解锁且为空的草稿条目及经 [`ConfidentArXiv`](../../internal/domain/scrape/identify.go) 识别的高置信度 arXiv 编号（正文引用的 DOI/arXiv 仍仅存于 `Extra["identify"]` 供 `scrape` 交叉核对，且 `"identify"` 来源在 `MergePatches` 中始终可被正式外部数据源覆盖；若核对失败或晋升 `status='ok'` 时未被外部源验证则置 `ClearDOI`/`ClearArXivID` 清除）。
   - **GROBID 页眉线索**：`IdentifyOptions.HeaderParser` 由流水线（[`grobidHeaderParser`](../../internal/app/pipeline/identify_scrape.go)，两处 `Identify` 调用都传入）在 GROBID 已启用、探测可用且 `CheckSendAllowed` 放行该论文时提供，调用 `GROBIDParser.ParseHeader`（`processHeaderDocument`，只取页眉）；其标题、作者、年份优先于首页猜测，DOI 与 arXiv 编号以 `OriginGROBID` 排在候选之首。服务不可用、被闸门拒绝或请求失败都静默跳过。
3. **编排、交叉核对与合并**（[`Orchestrator`](../../internal/domain/scrape/orchestrator.go)）：
   - **前置隐私检查**：分别检查 `KindScrapeIdentifier` 与 `KindScrapeTitle`；仅当两类均被禁止（如离线模式、私密条目或两项开关均关闭）时直接返回 `PrivacyBlocked=true`、`Status="draft"`。仅关闭标识符外发而允许标题搜索时，跳过阶段 1 并在阶段 2 执行标题检索（I27）。
   - **阶段 1（标识符查询与核对）**：依次尝试候选 DOI 与候选 arXiv ID；对每个返回的 `Patch`，先用 [`TitleMatchesFirstPage`](../../internal/domain/scrape/similarity.go) 将标题与首页猜测标题及页首正文比对，低于阈值（默认 `0.72`）则丢弃该标识符并记录到 `RejectedDOIs` / `RejectedArXivIDs`；对通过核对的补丁在阶段 1A/1B 统一用 [`conflictsWithExistingIdentity`](../../internal/domain/scrape/orchestrator.go) 检查条目已有可靠标识符冲突，冲突候选送入 `ScrapeOutcome.Candidates` 并转 `needs_review`（不再以 `MergePatches` 全部拒收后的空结果误标 `ok`）。若条目原有非 `"user"` 锁定的可靠标识符被首轮交叉核对驳回，[`existingIdentityPaper`](../../internal/domain/scrape/orchestrator.go) 会连同剥离来自旧外部抓取来源的残留字段，并置 `ResetExternalFields=true` 由 `resetExternalColumnsTx` 连同清空库内非 `"user"` / 非 `"identify"` 的陈旧外部字段（完整覆盖 `year`、`creators`、`type`、所有字符串字段、旧 `extra` 键、非用户 `citation_key` 与对应 `field_sources` 项）；此时若后续又匹配到替代作品，不自动升为 `ok`，而是输出清理后的候选进 `needs_review` 交由人工确认。有 PDF 但无文本层（扫描件）时不能验证标识符，拒绝自动采信。
   - **阶段 1C（二次补全）**：若已验证的 arXiv/DOI 结果带出另一标识符（如 arXiv 元数据中的已发表 DOI），或正式出版信息仍缺失，继续向其他数据源补全（标题级补全受 `KindScrapeTitle` 隐私限制控制），并校验返回的正式 DOI、arXiv ID、PMID 及作者列表不与已验证作品冲突。
   - **阶段 2（标题回退与作品聚类）**：无可用/通过核对的标识符且允许 `KindScrapeTitle` 时，用标题查询数据源（同源多条高相似度命中通过 [`ScrapeCandidates`](../../internal/domain/scrape/source.go) 与 [`selectTitleCandidates`](../../internal/domain/scrape/source.go) 仅允许 `patchTypeQuality == 2` 的预印本/仓储桩在具备非空且名姓均相容的作者、年份兼容性或相同强标识符时由正式出版条目消解，非预印本如 `"dataset"` vs `"journal-article"` 及同姓异名不同 DOI 候选完整保留，不受类型优先级或响应顺序影响；[`creatorsCompatible`](../../internal/domain/scrape/orchestrator.go) 同步校对姓氏重叠与名字首字母/全称兼容性）；仅当相似度 `>= TitleSearchThresh`（默认 `0.82`）时纳入候选，再通过 [`clusterTitlePatches`](../../internal/domain/scrape/orchestrator.go) 按强标识符（非 arXiv 正式 DOI、arXiv ID、PMID）与作者/年份兼容性分簇，对无正式 ID 的多源通过冲突邻域等价关系保证 `>=3` 兼容源正常合簇且拒绝 `A~B, B~C, A!~C` 非传递合并，同时校验与条目已有可靠标识符（不论来源是否为用户编辑）的冲突。仅当收敛到唯一无冲突候选作品且 `existing` 未发生被驳回标识符身份切换时执行二次标识符补全并合并为 `ok`；否则各候选簇独立合并并输出到 `ScrapeOutcome.Candidates`，同时由 `Orchestrator` 将带可验证 `openAccessEvidence` 的候选列表序列化到 `Extra["needs_review_candidates"]` 并由 [`ApplyPatch`](../../internal/app/pipeline/patch_applier.go) 落库，条目记为 `needs_review`（不混写字段）。
   - **合并**（[`MergePatches`](../../internal/domain/scrape/merge.go)）：按字段优先级合并（默认正式出版 `crossref` > `dblp` > `openalex` > `semanticscholar` > `arxiv`；`venue_short` 优先 `dblp`；`abstract` 优先 `arxiv`/`semanticscholar`/`openalex`），拒绝合并携带冲突正式 DOI / arXiv ID / PMID（含与用户锁定标识符及已有条目可靠标识符冲突）的补丁（`Orchestrator` 亦通过 `mergeAdoptsAnyPatch` 兜底禁止零采纳补丁标 `ok`）；正式出版覆盖预印本的会议/年份并清理过时的 `"arXiv"` `venue_short`，始终保留 `arxiv_id`，跳过聚合源对超长作者列表（如 >100 位作者）的截断覆盖；仅当上游满足开放获取判定条件（禁止 Crossref 普通 PDF 链接、`OpenAlex` 仅认 `is_oa` 位置、`Semantic Scholar` 认 `isOpenAccess` 且非 `CLOSED`、`arXiv`）时写入 `Extra["open_access_pdf_url"]` 与 `Extra["oa_evidence"]`。
   - **人工候选查询与应用**（[`metadata.candidates` / `metadata.apply`](../../internal/app/ops/metadata.go)）：按 `ScrapeCandidates` 展平单源并列冲突候选，仅在补丁具备真实可验证 `oa_evidence` 时对外暴露 `openAccessPdfUrl`，并通过 HMAC 签名的短期 `candidateToken` 将可验证候选（含 `oa_evidence`）绑定到指定论文，应用候选时验签并区分"确认同一作品"与"身份切换／冲突替换"；未经过外部查询验证的候选绝不伪造 `"<source>.verified"`。
4. **PDF 下载**（[`PDFFetcher.FetchArXivPDF`](../../internal/domain/scrape/fetch_pdf.go) / [`FetchURL`](../../internal/domain/scrape/fetch_pdf.go)）：
- **开放获取 PDF 证据校验与按需拉取（``）**（[openaccess.go](../../internal/domain/model/openaccess.go)、[paper_write.go](../../internal/app/ops/paper_write.go)、[paper_dedupe.go](../../internal/app/ops/paper_dedupe.go)、[identify_scrape.go](../../internal/app/pipeline/identify_scrape.go)、[fetch_pdf.go](../../internal/domain/scrape/fetch_pdf.go)）：
  - 全仓开放获取 PDF 证据校验收拢在 [`model.VerifiedExtraOpenAccessEvidence`](../../internal/domain/model/openaccess.go) 与 [`model.VerifiedPaperOpenAccessEvidence`](../../internal/domain/model/openaccess.go)（对照 `OAEvidence*` 白名单校验 `https: / ` URL 与判据），不再在各包重复实现 `.verified` 检查。
  - 流水线 `fetch_pdf` 阶段依据上述统一辅助函数（或非空 `ArXivID`）验证下载来源，仅允许 `https: / `；经 `privacy.RoundTripper` 检查；限制最多 5 次重定向且每跳均须 `https: / `；预检 `Content-Length` 并用 `io.LimitReader` 强制上限 200 MB；验证前 5 字节为 `%PDF-` 后流式写入临时文件并计算 SHA-256，校验通过后原子重命名到目标路径。无 OA 证据或源返回 `ErrNoOpenAccess` 时记录 `extra.fetch_pdf_reason = "no_open_access"`，受隐私策略拦截（含重定向或离线降级）时记录 `"privacy_denied"`，下载成功时清空该原因。
  - `paper.download-pdf` op（[`handlePaperDownloadPDF`](../../internal/app/ops/paper_dedupe.go)）同样调用 [`model.VerifiedPaperOpenAccessEvidence`](../../internal/domain/model/openaccess.go) 与 `privacy.KindFetchPDF`，清除 `sched_paper_cancels` 取消标记后确定性入队 [`model.JobFetchPDF`](../../internal/domain/model/job.go)（绝不在空作业时返回 `Queued: true`）；`PaperGetOut.OpenAccessEvidence` 向前端直接投影已验证证据。
- **元数据候选查询与应用（``）**（[metadata.go](../../internal/app/ops/metadata.go)）：
  - `metadata.candidates` 支持可选手动覆盖参数 `doi` / `arxivId`（经 `ident.NormalizeDOI` / `ident.NormalizeArXiv` 规范化）与 `queryTitle` 重查：仅提供手动标识符时禁用标题查询并不使用无关草稿标题打分，仅提供手动标题时不回落旧标识符；对源自 `Extra["identify"]` 或条库中 `field_sources["doi"/"arxiv_id"] == "identify"` 的未核验首页标识符候选均执行 `scrape.TitleMatchesFirstPage` 交叉核验并按相似度优先排序，避免首页引文 DOI/arXiv 排在精确标题匹配之前。每个 `MetadataCandidateView` 携带服务端签名 `candidateToken` 与已校验的 `OpenAccessEvidence`；离线或无实时结果时从 `extra.needs_review_candidates` 回填。`metadata.apply` 校对 `paper.revision`（`expectedRevision`）与 `candidateToken` 绑定，`ResetExternalFields` 一并清除过时 `open_access_pdf_url` 与 `oa_evidence`（`ExtraKeyOpenAccessEvidence`），并在入队 `fetch_pdf` 前检查是否已有主 PDF、是否私密与 `privacy.KindFetchPDF`；状态转为 `ok` 时清理 `needs_review_reason` / `needs_review_candidates`。

## 4. 状态转换

```
draft ──(隐私阻止 / 无线索)──────────────────────────► draft（零网络请求或无结果）
  │
  ├──(标识符核对通过 或 标题搜索 >= 阈值)─────────────► ok（返回完整 Patch 供生成引用键）
  │
  └──(标题搜索 < 阈值 / 扫描件 / 候选标识符均未通过核对)► needs_review（附 NeedsReviewReason）
```

- `fetch_pdf` 的失败独立于条目元数据状态，返回 [`FetchError`](../../internal/domain/scrape/fetch_pdf.go) 与机器可读原因码（`no_open_access`、`privacy_denied`、`https_required`、`too_many_redirects`、`too_large`、`not_pdf`、`timeout`、`http_error`）。

## 5. 重要约束

- **不带用户身份**：所有数据源客户端不发送 Cookie 或身份标识；Crossref `mailto`（`SourceConfig.CrossrefMailto`）与 Semantic Scholar API Key（`SourceConfig.SemanticScholarAPIKey`）默认均为空、不发送。
- **独立限速与退避**：每个数据源由独立的 [`SourceClient`](../../internal/domain/scrape/source.go) 控制最小请求间隔与指数退避（支持 `Retry-After`），可单独开关（`SourceConfig.Enabled`）。持锁期间只更新时间戳，不在锁内休眠或执行 I/O。
- **纯 Go**：全程 `CGO_ENABLED=0`，无外部非标准库依赖（PDF 提取复用 `internal/domain/pdftext`）。

## 6. 失败时的行为

- **隐私拒绝**：返回封装了 `privacy.ErrDenied` 及具体原因哨兵（`ErrOffline`、`ErrTitleQueryNotAllowed`、`ErrPrivatePaper`、`ErrFeatureDisabled`、`ErrNonLoopbackUnconfirmed`、`ErrMissingRequestMeta`）的 [`DeniedError`](../../internal/domain/privacy/privacy.go)，供 `errors.Is` 判断；HTTP 层零请求发出。
- **数据源错误分类与按源重试**（[`ErrorClass`](../../internal/domain/scrape/types.go)、[`SourceOutcome`](../../internal/domain/scrape/orchestrator.go)、[`runScrapeStage`](../../internal/app/pipeline/identify_scrape.go)）：
  - `transient`：网络超时、`408`/`425`/`429`/`5xx`，在单次调用内按配置重试并在队列层支持退避重排。
  - `needs_user`：`401`/`402`/`403`、隐私策略拒绝、以及 DBLP 返回反爬 HTML 质询页（如 Anubis 202/HTML 响应，绝不尝试绕过）。
  - `permanent`：`404`/`410`、空结果（`ErrNotFound`）、数据源禁用、无效输入或非 PDF 响应。
  - 当所有数据源均未成功且存在混合错误时，`Orchestrator` 通过 `SourceOutcomes` 保留每源状态；`runScrapeStage` 在 `Extra["scrape_source_outcomes"]` 中按同一 `job_id` 持久化重试状态：只要仍有 `transient` 源则以 `TransientError` 退避重试且仅重试 `transient` 源（跳过此前已 `not_found`/`needs_user`/`permanent` 的源），若无 `transient` 源但存在 `needs_user` 源则返回 `NeedsUserError`，避免把失败任务标成 `done`。

## 7. 网页站点抓取引擎（Zotero 逻辑纯 Go 移植）

- **核心模块**：
  - [dom_helpers.go](../../internal/domain/scrape/sites/dom_helpers.go)：纯 Go HTML DOM 查询与选择器工具（`domQueryAll`/`domQueryFirst` 仅遍历后代节点、`domTextExcluding` 支持复合选择器、`:first-child`/`:last-child`/`:only-child`/`:empty` 等伪类）。
  - [zotero_utils.go](../../internal/domain/scrape/sites/zotero_utils.go)：作者名拆分（含中西日韩姓名、全大写修正、西班牙语双姓、首字母缩写空格、无空格 CJK 多作者逗号拆分）、日期规范化（ISO/HTTP/斜杠/中文年月，忽略时刻与超长噪声串）、DOI/ISBN/ISSN 校验清洗，以及 `citeEntryToPatch` 复用 [`internal/domain/cite`](../../internal/domain/cite/entry.go) BibTeX/RIS 解析结果。
  - [embedded_meta.go](../../internal/domain/scrape/sites/embedded_meta.go)、[embedded_meta_jsonld.go](../../internal/domain/scrape/sites/embedded_meta_jsonld.go)、[embedded_meta_fallback.go](../../internal/domain/scrape/sites/embedded_meta_fallback.go)：复现 Zotero `Embedded Metadata.js` 与 `RDF.js` 优先级链（Highwire `citation_*` > Dublin Core / PRISM / eprints / bepress / RDFa > Schema.org JSON-LD / Parsely；OpenGraph 兜底与低优先级 DOM `<title>` / Byline 延迟到站点 `HTMLSelectors` 与 `EnhanceHTML` 之后，避免截断 SEO 摘要覆盖正文），并发现 `<link rel="alternate">` BibTeX/RIS 导出链接。
  - [sites.json](../../internal/domain/scrape/sites/sites.json)、[site_translators.go](../../internal/domain/scrape/sites/site_translators.go)、[site_translators_publishers.go](../../internal/domain/scrape/sites/site_translators_publishers.go)、[site_translators_extra.go](../../internal/domain/scrape/sites/site_translators_extra.go)、[site_translators_cn.go](../../internal/domain/scrape/sites/site_translators_cn.go)：20 个高频站点专用 DOM 增强与二次引用导出端点（全部复用 [`doSiteHTTP`](../../internal/domain/scrape/sites/sites.go) 在 `client.Jar == nil` 下经重定向后 `finalSpec` 绑定的 `AuthorizeHop`、`privacy.Checker` 与每源限速发出；即使 `HasScholarlyMeta=false` 也可触发 `FetchExport` 并在 `!ok` 时回退通用 `ExportLinks`；未授权跨域导出优雅降级为 HTML 元数据，绝不破坏 `` 闭源 PDF 仅存 `Extra["pdf_url"]` 的约束）。
  - 注：`wanfang` 目前仅移植页面 DOM 提取与通用 `ExportLinks` 回退（未移植万方站点 gRPC-Web Protobuf 二次接口）。

### 上游对照表（用于后续 diff 跟进）

| Armari 站点 ID | 上游来源仓库与文件 | 上游基准提交 |
|---|---|---|
| `embedded_meta` | `zotero/translators/Embedded Metadata.js` | `b8ffbf0fae5f4017ecf6250b95072e25ca7f6d5d` |
| `embedded_rdf` | `zotero/translators/RDF.js` | `b8ffbf0fae5f4017ecf6250b95072e25ca7f6d5d` |
| `ieee` | `zotero/translators/IEEE Xplore.js` | `b8ffbf0fae5f4017ecf6250b95072e25ca7f6d5d` |
| `acm` | `zotero/translators/ACM Digital Library.js` | `b8ffbf0fae5f4017ecf6250b95072e25ca7f6d5d` |
| `sciencedirect` | `zotero/translators/ScienceDirect.js` | `b8ffbf0fae5f4017ecf6250b95072e25ca7f6d5d` |
| `springer` | `zotero/translators/Springer Link.js` | `b8ffbf0fae5f4017ecf6250b95072e25ca7f6d5d` |
| `nature` | `zotero/translators/Nature Publishing Group.js` | `b8ffbf0fae5f4017ecf6250b95072e25ca7f6d5d` |
| `wiley` | `zotero/translators/Wiley Online Library.js` | `b8ffbf0fae5f4017ecf6250b95072e25ca7f6d5d` |
| `tandf` | `zotero/translators/Taylor and Francis+NEJM.js` | `b8ffbf0fae5f4017ecf6250b95072e25ca7f6d5d` |
| `jstor` | `zotero/translators/JSTOR.js` | `b8ffbf0fae5f4017ecf6250b95072e25ca7f6d5d` |
| `acl` | `zotero/translators/ACLWeb.js` | `b8ffbf0fae5f4017ecf6250b95072e25ca7f6d5d` |
| `arxiv` | `zotero/translators/arXiv.org.js` | `b8ffbf0fae5f4017ecf6250b95072e25ca7f6d5d` |
| `pubmed` | `zotero/translators/PubMed.js` + `PubMed Central.js` | `b8ffbf0fae5f4017ecf6250b95072e25ca7f6d5d` |
| `openreview` | Armari 原生规则（`__NEXT_DATA__` / Highwire；上游无对应文件） | `—` |
| `semanticscholar` | `zotero/translators/Semantic Scholar.js` | `b8ffbf0fae5f4017ecf6250b95072e25ca7f6d5d` |
| `oxford` | `zotero/translators/Silverchair.js` + `Oxford University Press.js` | `b8ffbf0fae5f4017ecf6250b95072e25ca7f6d5d` |
| `iop` | `zotero/translators/Institute of Physics.js` | `b8ffbf0fae5f4017ecf6250b95072e25ca7f6d5d` |
| `mdpi` | `zotero/translators/MDPI Journals.js` | `b8ffbf0fae5f4017ecf6250b95072e25ca7f6d5d` |
| `frontiers` | `zotero/translators/Frontiers.js` | `b8ffbf0fae5f4017ecf6250b95072e25ca7f6d5d` |
| `plos` | `zotero/translators/PLoS Journals.js` | `b8ffbf0fae5f4017ecf6250b95072e25ca7f6d5d` |
| `cnki` | `l0o0/translators_CN/CNKI.js` | `527c5fc1865ac86398c31d3fbd7e43a03116d8ef` |
| `wanfang` | `l0o0/translators_CN/Wanfang Data.js` | `527c5fc1865ac86398c31d3fbd7e43a03116d8ef` |

## 作者名规范化

`splitAuthorName` 的结果统一经 [`model.NormalizeCreator`](../../internal/domain/model/creator_norm.go)（scrape 与 discover 共用）：整段全大写的姓（`SANH`、`VAN DER MAATEN`、`O'BRIEN`）改为首字母大写并保留 `van`/`de` 等小写姓氏小品词；“Given van der Family”的小品词归入姓；`JR`/`III` 这类后缀不改，姓为全大写时名也一并修正（缩写保持原样）；含 `Team`、`Collaboration`、`University`、结尾大写 `AI`（`Meta AI`）等机构词，以及唯一点名的 `Hugging Face`的名字（含 `Face, Hugging` 这种倒置写法）存为单个 `literal`（`creators.literal`：机构作者）。混合大小写的输入不动。导出直接使用入库后的规范形式；已入库的旧数据不迁移（v1 前不做兼容）。

## 8. 验证命令

- **元数据/OA 下载的批准与撤销**：外部元数据请求（`KindScrapeIdentifier`/`KindScrapeTitle`、`KindFetchPDF`）默认只受联网模式控制（数据流表“按联网模式”）。用户对某个来源 origin 撤销 `metadata`（或 `oa_pdf`）批准后，[`BuildPrivacyPolicySnapshot`](../../internal/app/wire/privacy.go) 把它按用途写入 `Policy.RevokedOrigins`（`RequestMeta.Purpose`，空值取 kind 默认用途；discover、订阅、图谱、逐站点抓取显式设置自己的用途，不受 metadata 撤销影响），[`Policy.Check`](../../internal/domain/privacy/privacy.go) 的外部分支（逐请求与逐重定向跳）对该 origin 返回 `ErrApprovalRevoked`；同一 origin 之后再次批准则解除。`nil` URL 预检语义不变。策略随 `device.db` 的 `policy_revision` 刷新，因此撤销立即对常驻进程生效，进行中的作业在下一次请求前即被拒。撤稿查询沿用 `metadata` 用途。

```sh
# 单元测试与离线回放评测（不访问外网）
CGO_ENABLED=0 go test -v ./internal/domain/privacy/... ./internal/domain/provider/pubmed/... ./internal/domain/scrape/... ./internal/domain/retraction/... ./eval/metadata/...

# 并发竞争检查
CGO_ENABLED=1 go test -race -count=1 ./internal/domain/privacy/... ./internal/domain/provider/pubmed/... ./internal/domain/scrape/... ./internal/domain/retraction/... ./eval/metadata/...

# 50 正例 + 16 反例离线回放评测报告与 Unpaywall OA 增益探针
CGO_ENABLED=0 go run ./eval/metadata
CGO_ENABLED=0 go run ./eval/metadata -unpaywall

# 全仓检查
make check
```
