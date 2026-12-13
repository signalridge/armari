# 外部文档解析与服务管理（`parse-external`）


## 1. 职责与边界

- **职责**：将外部版面与元数据解析服务（GROBID、Docling、MinerU、PaddleOCR）的输出适配为统一 `DocJSON`、首页元数据与参考文献条目（供 `refs` 表），把各类坐标显式转换为  约定的页面坐标，并管理外部服务的地址配置、非回环地址确认、私密条目拦截、定期健康探测与状态变更通知。
- **边界**：
  - 统一文档格式 `docjson.Document` 与 `parse.Parser` 接口由 [parse.md](parse.md)（`internal/domain/docjson`、`internal/domain/parse/parse.go`）定义；外部适配器直接实现 `parse.Parser` 并通过 `DetailedParser` 补充返回首页元数据、参考文献与 `InspectDoc` 统计。
  - 不直接读写数据库或操作任务队列，也不直接触发前端事件；通过 `EndpointAuthorizer` 接口向 `internal/domain/privacy` 询问策略，通过 `StatusChangeCallback` 通知上层（`app` / `pipeline`）。
  - 外部服务默认仅连接本机回环地址；非回环地址与重定向在未确认前一律拒绝。

## 2. 数据的唯一来源

- **服务配置与状态**：运行期保存在 [ServiceManager](../../internal/domain/parse/services.go) 中，持久化配置由调用方（`config` / `settings` 表）在启动或修改设置时通过 `Configure` 注入。
- **隐私与外发允许列表**：通过 [EndpointAuthorizer](../../internal/domain/parse/services.go) 接口由 `internal/domain/privacy` 提供；接口缺失或返回错误时按拒绝处理。
- **页面几何盒（`MediaBox`、`CropBox`、`Rotate`）**：直接读取 PDF 文件本身（[ReadPDFPageBoxes](../../internal/domain/parse/services_docjson.go)），若离线回放无 PDF 文件，则回退至解析器自身报告的页面尺寸（GROBID `<facsimile><surface>`、Docling `pages`、MinerU `page_size`）。

## 3. 主要运行路径

> 各引擎能给出哪些字段、字段来自引擎的哪个原生字段，见 [parse-fields.md](parse-fields.md) 的字段矩阵；本页只写适配器与服务管理。

1. **服务配置与探测（[ServiceManager](../../internal/domain/parse/services.go)）**：
   - `Configure` 校验 URL 合法性（`http`/`https` 与主机名）；若非回环地址且启用服务，必须通过 `EndpointAuthorizer.ConfirmNonLoopback` 或显式 `Confirmed=true` 才允许保存，否则返回 `ErrNonLoopbackUnconfirmed`。
   - `Start` / `Stop` 管理后台定时轮询协程（默认间隔 30s）；每次 `Probe` 在不持锁的前提下探测健康与版本，仅在提交快照时加锁；状态变化时在锁外触发 `StatusChangeCallback`，供上层发送 `services.status` 事件并在 `Available` 从 `false` 变为 `true` 时重新排队 `skipped` 任务。
   - `CheckSendAllowed` 在每次解析前核对服务已启用、URL 已确认且满足私密条目约束：当 `paperPrivate == true` 且目标非回环地址时返回 `ErrPrivatePaperDisallowed`。

2. **GROBID 适配器（[GROBIDParser](../../internal/domain/parse/grobid.go)）**：
   - 健康探测 `GET /api/isalive`（需返回 `"true"`）、版本读取 `GET /api/version`（兼容 `0.9.x` 的 JSON `{"version":...}` 与旧版纯文本）。
   - 解析调用 `POST /api/processFulltextDocument`，上传 `input` PDF 并附带 `teiCoordinates`（`persName`、`figure`、`ref`、`biblStruct`、`formula`、`s`、`p`、`head`、`note`、`listItem`）与 `includeRawCitations=1`。
   - [ParseGROBIDTEI](../../internal/domain/parse/grobid.go) 提取 `<teiHeader>`（标题、摘要及其坐标、作者/ORCID、DOI、期刊/会议、年份、关键词）、`<body>`（按 `head/@n` 层级还原 `section_path`、段落、公式、表格 Markdown、图注、列表、脚注，过滤合成 `foot_N` 锚点）以及 `<back>` 参考文献（`RefEntry` 与 `BlockReference`）。

3. **Docling 适配器（[DoclingParser](../../internal/domain/parse/docling.go)）**：
   - 健康探测 `GET /health`、版本读取 `GET /version`（回退 `/openapi.json`）。
   - 解析调用 `POST /v1/convert/file`（`to_formats=json`），[ParseDoclingJSON](../../internal/domain/parse/docling.go) 按 `body.children` 的 `$ref` 顺序遍历 `texts`、`groups`、`tables`、`pictures`：过滤 `furniture`（`page_header`/`page_footer`），将 `"References"`/`"Bibliography"` 章节下的列表项转为 `BlockReference`，保留公式 `orig` 文本，将表格 `grid`/`table_cells` 转为 Markdown 表格，并将 `BOTTOMLEFT` 边界框按显示页高转换为  坐标。

4. **MinerU 适配器（[MinerUParser](../../internal/domain/parse/mineru.go)）**：
   - 本机：支持 HTTP API 与可选 CLI，按服务实际的 API 自动区分版本（见下面的“版本矩阵”）。HTTP 先读 `GET /openapi.json` 的路径表：有 `/v1/file_parse` 走 4.x，有 `/file_parse` 走 2.x–3.x，只有 `/v1/tasks`（`mineru-kit api-server`，没有同步路由）则明确报错并提示改指向 `mineru-kit file-parse-server`；读不到 openapi 按旧版处理。判定结果在解析器内缓存。CLI 的可执行文件名是 `mineru-kit` 时按 4.x 的 `parse <pdf> -o <文件> --format middle_json [--tier t]` 调用，其他名字（`mineru`、`magic-pdf`）按旧版 `-p -o -b` 调用，输出目录读取 `middle.json` 或 `*_content_list.json`。
   - 云（`services.mineru.mode = "cloud"`，[mineru_cloud.go](../../internal/domain/parse/mineru_cloud.go)）：mineru.net 精准解析 API v4。流程：`POST /file-urls/batch`（`files`、`model_version`，文件名固定为 `paper.pdf`，不带论文标题）→ 向预签名地址 `PUT` PDF（不带令牌、不加头）→ 退避轮询 `GET /extract-results/batch/{id}` 到 `done` / `failed`（单次作业默认 20 分钟超时，随 ctx 取消；轮询遇到网络抖动、5xx 或忙码时保持同一个 batch_id 继续轮询到截止时间，不重新上传）→ 下载 `full_zip_url` 的结果包，只读取 `layout.json`（没有时读 `*_content_list.json`）交给同一个 `ParseMinerUJSON`，原始输出落成 `raw.json`。上传前先拒绝超过 200 MB 或 200 页的文件（`ErrParseRejected`，不重试）。
   - 结果包解压：从不把条目写到磁盘，只在内存里读取被选中的那一个条目。选择顺序是 `layout.json`（云接口 v4）、`middle_json.json`（4.x）、`*content_list.json`，同级取路径最短的。含 `..`、绝对路径、反斜杠或 NUL 的条目名（zip-slip）**不读取、不参与选择，但不使整个包作废**——包里别的安全条目照常使用（云端已经解析并计费，整包丢弃只会逼用户重传）；只剩不安全条目时报“没有可用条目”并说明跳过了几个。包内含 `pagination/plan.json`（4.x 对超长页自动分页，`page_idx` 指向派生 PDF）时拒绝并提示在服务端设 `MINERU_LONG_PAGE_PAGINATION=off`。压缩包上限 1 GiB（流式写入临时文件，只读一个有上限的条目；超限是永久失败）、条目上限 128 MiB（既查声明大小也限制实际读取），条目数上限 10000。
   - 错误分类：HTTP 401/403 或接口码 `A0202`/`A0211` → `ErrMinerUCloudAuth`（流水线标记"需要用户"）；日额度码（`-60018`、`-60019`）按暂时性处理（只发生在创建批次时，尚未上传）（429 + 1 小时重试间隔，文案说明额度用完）；队列满、模型不可用（`-60009`、`-60007`、`-10001`）按 503；`failed` 状态、不可恢复的码（超限、空文件、`-60010` 解析失败等）、云端超时（20 分钟无结果），以及云端报告完成之后的所有失败（缺 layout、压缩包超限、无法识别的内容、下载失败）都是 `ErrParseRejected`：永久失败，不重试，因为每次重试都会重新上传整份 PDF 并再花一次额度。解析层 worker 的超时设为 25 分钟（`layoutJobTimeout`），高于云端作业截止时间，调度器默认的 5 分钟不会提前取消它。
   - [ParseMinerUJSON](../../internal/domain/parse/mineru.go) 兼容 `/file_parse` 结果信封、`middle.json`（PDF 点坐标）、`content_list.json`（`0..1000` 归一化坐标按页面宽高缩放到 PDF 点）以及 4.x 的 `docvortex.middle`（顶层有 `schema` 键即按此判定，由 [mineru_docvortex.go](../../internal/domain/parse/mineru_docvortex.go) 转换；`schema` 或 `schema_version` 不是 `docvortex.middle` / `2.0` 一律报错，不猜）。本机与云共用这个入口，云结果包里的 `layout.json` 无论是旧的 `pdf_info` 形态还是 docvortex 形态都能读。
   - **本机服务的版本兼容（2026-12 对照官方仓库各发布标签核对）**：
     - 适配的是 MinerU 2.x–3.x 的 `mineru-api`（`POST /file_parse`，表单字段 `files`、`backend`、`return_middle_json`、`return_content_list`；响应 `{"version", "results": {<名>: {"middle_json", "content_list", "md_content"}}}`，其中 JSON 可能是内嵌字符串）与 CLI `mineru -p <pdf> -o <目录> -b <backend>`。核对过 `mineru-2.5.4`、`2.7.6`、`3.4.5`：`/file_parse` 的字段与响应信封未变；VLM 的 `middle.json` 仍是 `pdf_info[].para_blocks`（PDF 点坐标）加 `discarded_blocks`（页眉页脚等，适配器不读取），`content_list.json` 的坐标仍是 `0..1000` 归一化。
     - 2.5 起 VLM 新增 `code`（`sub_type` 为 `code` 或 `algorithm`，嵌套 `code_caption`/`code_body`/`code_footnote`）、3.x 新增 `chart`（嵌套 `chart_body`/`chart_caption`/`chart_footnote`）。它们像表格一样把内容放在子块里、父块没有 `lines`，旧版转换器因此丢掉代码与算法正文；现在两种输入（`middle.json` 与 `content_list.json` 的 `code`/`chart`）都保留，代码保留换行并带围栏 Markdown，样例见 `internal/domain/parse/testdata/mineru/vlm-2.5-*.json`。`ref_text`（参考文献条目）沿用原有行为：`middle.json` 里按段落保留，`content_list.json` 里忽略。
     - **MinerU 4.x（2026-12 对照 `mineru-4.4.2` 标签实现）**：见下面的版本矩阵与“4.x 本机服务”。
     - `deploy/compose.yaml` 不含 MinerU 服务，没有镜像标签需要更新。

### MinerU 版本矩阵

| 部署 | 版本 | 接口 | 结果 | 状态 |
|---|---|---|---|---|
| 本机 HTTP | 2.x–3.x（`mineru-api`） | `POST /file_parse`（`files`、`backend`、`return_middle_json`、`return_content_list`） | JSON 信封，`middle.json` 为 `pdf_info[].para_blocks`（PDF 点坐标） | 支持（红测用 `vlm-2.5-*.json`） |
| 本机 HTTP | 4.x，`mineru-kit file-parse-server`（默认端口 8003） | `POST /v1/file_parse`（`file`、可选 `tier`、`request_id`、`wait_timeout`）；超时 202 后 `GET /v1/file_parse/{request_id}` 轮询、`/result` 取包 | ZIP：`markdown.md`、`middle_json.json`（`docvortex.middle`）、`structured_content.json`、`images/` | 支持（红测用 `testdata/mineru/v4-middle.json`） |
| 本机 HTTP | 4.x，`mineru-kit api-server`（Tasks API，默认端口 8000） | 只有 `POST /v1/tasks`，没有同步路由 | — | 不支持，明确报错，提示指向 file-parse-server |
| 本机 CLI | 2.x–3.x（`mineru`、`magic-pdf`） | `-p -o -b` | 输出目录里的 `middle.json` 或 `*_content_list.json` | 支持 |
| 本机 CLI | 4.x（`mineru-kit`） | `parse <pdf> -o <文件> --format middle_json [--tier t]` | `docvortex.middle` | 支持（靠可执行文件名 `mineru-kit` 判定） |
| 本机 CLI | 4.x（`mineru`） | 文档库命令 `mineru parse`，带缓存与续读，不是无状态转换 | — | 不支持 |
| 云 | mineru.net 精准解析 API v4 | `/api/v4/file-urls/batch` 等 | ZIP；`layout.json` 的形态以官方文档为准（见下） | 支持两种形态 |

4.x 的 tier（`flash/basic/standard/advanced`）取代了旧的 `backend`：设置里 Backend 填 tier 名时随请求发送，填 `pipeline`、`vlm-*` 等旧名字则不发（由服务选），不从旧名字猜 tier。4.x 要求把 `file-parse-server` 放在 `api-server` 前面；`file-parse-server` 没有自己的认证，只适合回环或可信网络。该服务的 openapi 版本是接口版本 `1`，不是 MinerU 版本，所以状态里显示为 `file-parse/1`，文档的 `parser_version` 取结果里的 `metadata.producer.version`（如 `4.4.2`）。

### MinerU 4.x 的 `docvortex.middle`

来源：MinerU `mineru-4.4.2` 的 `docs/next/middle-json/*`、`docs/en/reference/output_files.md`，以及 DocVortex 0.8.4 的 `docvortex/schema.py`。

- 外层：`schema = "docvortex.middle"`、`schema_version = "2.0"`、`metadata.producer.version`、`extensions`、`is_full_document`、`pages[].{page_idx, blocks[]}`。没有 `pdf_info`、`page_size`。
- 坐标：块的 `bbox` 是 `[x0, y0, x1, y1]`，**归一化到 `[0,1]`**，原点在左上，方向与展示页一致；页面尺寸（PDF 点，取整）在 `extensions.docvortex_layout.pages[].{page_idx, width_pt, height_pt}`（较新的 4.x 才有）。转换时优先用 PDF 自身的页盒（精确，已含旋转），页盒缺失或与 layout 相差超过 1.5 点时用 layout 的尺寸；两者都没有就**不存坐标**（0–1 的框不能当 PDF 点存）。
- 顺序：`blocks` 数组顺序即阅读顺序，顶层 `index` 严格递增。
- 块类型：`doc_title`（第一个成为 `title`，其后当一级标题）、`paragraph_title`（`level` 2–6，转为标题级别 `level-1`，节路径照旧）、`text` / `ref_text`（段落；参考文献条目沿用旧行为按段落保留）、`equation`（`content` 是不带定界符的 LaTeX）、`list`（递归，展开成带缩进的 `- ` 行）、`index`（目录，同样展开为列表）、`page_footnote`（脚注）；`header` / `footer` / `page_number` / `aside_text` 丢弃（对应旧 `discarded_blocks`）。视觉父块 `image` / `table` / `chart` / `code` 的 `content` 是 body + caption + footnote 子块，按文件顺序输出：`table_body` 是安全 HTML（转 Markdown，没有 `<tr>` 时是空间投影文本，原样保留）、`chart_body` 是 HTML 或文本、`image_body` 只产生图（不取 OCR 文本）、`code_body` 是字符串、`algorithm_body` 是行内 span（保留换行），代码和算法带围栏 Markdown。
- 行内：`content` 是 InlineSpan 列表（`text`、`equation_inline`、`code_inline`、`hyperlink`），文本按顺序直接拼接（span 自带空白），行内公式保留 LaTeX 原文、链接只保留可见文字。`continues_prev`（跨页续段）暂不合并，保持分块。
- 局限：4.x 对超长页自动分页后页数变化的结果（`pagination/plan.json`）不支持，见上。

### 云结果的格式核对（未实测）

官方文档（`mineru.net/apiManage/docs`）至今写的是“`layout.json` 对应中间处理结果（middle.json）”，MinerU 仓库自带的 API 客户端也把云端 ZIP 的 `layout.json` 当作旧 `pdf_info` 形态迁移（`docs/archive/superpowers/plans/2026-09-17-remote-3x-legacy-compat.md`），同一个客户端对本机 4.x 的 ZIP 读 `middle_json.json`。所以云端 `layout.json` 目前应是旧形态，但没有用真实令牌验证过；`ParseMinerUJSON` 两种形态都能读，结果包里没有 `layout.json` 而有 `middle_json.json` 时也能用，云端以后换形态不需要改代码。

5. **坐标转换与能力判定（[coords.go](../../internal/domain/docjson/coords.go)、[parse.go](../../internal/domain/parse/parse.go)、[services_docjson.go](../../internal/domain/parse/services_docjson.go)）**：
   - GROBID 使用 [docjson.FromTopLeftWH](../../internal/domain/docjson/coords.go)、Docling `BOTTOMLEFT` 使用 [docjson.FromBottomLeftRect](../../internal/domain/docjson/coords.go)、PDF 页盒与旋转坐标测试使用 [docjson.FromPDFRect](../../internal/domain/docjson/coords.go) 与 [docjson.RotatedPageSize](../../internal/domain/docjson/coords.go)；MinerU `content_list.json` 的 `[0..1000]` 归一化坐标由 [NormalizedTopLeftToPageRect](../../internal/domain/parse/services_docjson.go) 按页面宽高缩放并调用 `docjson.NormalizeRect`。
   - 解析器通过 [InspectDoc](../../internal/domain/parse/parse.go) 统计 `has_sections`、`has_coords`、`has_tables`、`has_equations`、`text_chars`、`pages_ok` 与 `status`（`ok`/`empty`），并交由 [WriteArtifacts](../../internal/domain/parse/parse.go) 与 [SaveAndSelect](../../internal/domain/parse/parse.go) 落盘和选用。

### PaddleOCR（PaddleOCR-VL 与 PP-StructureV3）

- **两个部署，一个转换器**：[PaddleOCRParser](../../internal/domain/parse/paddleocr.go) 有两种传输，转换只有一个——[ParsePaddleLayoutResults](../../internal/domain/parse/paddleocr_convert.go)。自建（`services.paddleocr.mode = "local"`）是 PaddleX serving 的 `POST /layout-parsing`；云（`"cloud"`）是百度 AI Studio 的异步任务。两者的 `layoutParsingResults[]` 页面条目同形（`prunedResult.parsing_res_list`），只有外层不同（自建是单个 JSON 信封，云是 JSONL，每行 `{"result":…}`），一个 `json.Decoder` 流把两者归一后再进转换器。因此两种模式的 DocJSON 完全一致，测试直接比对（`TestParsePaddleLayoutResultsCloudJSONLEqualsSelfHosted`）。
- **请求参数**：两种模式共用 [PaddleOCROptions](../../internal/domain/parse/paddleocr.go)（`chart_recognition`、`restructure_pages`、`markdown_ignore_labels`），同一组字段名（`useChartRecognition`、`restructurePages`、`markdownIgnoreLabels`…）自建放请求体、云放 `optionalPayload`。`restructure_pages` 只合并跨页表格（`restructurePages` 加 `mergeTables`），不会给标题分级。固定关闭文档方向与展平（会改变页面几何，坐标就对不上）、不返回图片、不可视化。`ConfigHash` 含模式、云模型与这些参数。
- **自建**：`GET /health` 探测（`errorCode == 0`）；版本没有端点，`GET /openapi.json` 的路由与请求字段识别管线（有 `/restructure-pages` 或 `useLayoutDetection` 是 `paddleocr-vl`，有 `useTableRecognition` 是 `pp-structurev3`）。PDF 以 base64 放进 JSON 请求体（`file`、`fileType = 0`），从文件流式编码进请求体而不整份驻留内存（上限 200 MB）。解析时不再请求 `/openapi.json`：版本取自探测并随配置传入，一次探测只读一次 `/openapi.json`。错误：HTTP 422/400/413 是永久拒绝（`ErrParseRejected`），其余 5xx 与 429 是暂时错误并保留 `Retry-After`。**页数检查**：服务默认只读前 10 页（`Serving.extra.max_num_input_imgs`），结果页数少于 PDF 页数时按永久失败处理并提示改配置，不保存被截断的文档。
- **云（[paddleocr_cloud.go](../../internal/domain/parse/paddleocr_cloud.go)）**：`POST https: / paddleocr.aistudio-app.com/api/v2/ocr/jobs`（multipart：`file`、`model`、`optionalPayload`，文件名固定为 `paper.pdf`，请求头 `Authorization: bearer <token>`）→ 取 `jobId` → 退避轮询 `GET …/jobs/{jobId}`（始终同一个 `jobId`，轮询中的网络抖动与 5xx 不重新上传）→ `state = done` 后下载 `resultUrl.jsonUrl`（对象存储，不带令牌，每一跳经隐私层与 `modelstore.NewHardenedTransport`，只接受 https，错误里去掉 URL）。上传前拒绝超过 50 MB 或 1000 页的文件（官方限制）；上传前 `RecheckApproval` 复核批准；日额度（每个模型每天 3000 页）与限速是 429，默认 1 小时后重试，不算永久；`failed`、体积页数超限、云端完成后任何不可用的结果都是 `ErrParseRejected`（重试只会再次上传并再花额度）。令牌槽位 `paddleocr_api_token`（`ARMARI_SECRET_PADDLEOCR_API_TOKEN`），只发往 API 主机。作业超时 30 分钟，解析层 worker 超时（`layoutJobTimeout`）为 35 分钟。
  - **错误分类（官方错误码表 `Mml7n69e7`）**：401，以及不带 `12001` 的 403 才是令牌问题（`ErrPaddleOCRCloudAuth`，需要用户）；403 加码 `12001` 是**日页数额度用完**，不是令牌错：按暂时性 429 处理，等到额度重置（按北京时间零点后 5 分钟估算，至少 10 分钟）再试，轮询中遇到同样保持同一个任务继续轮询；429 或码 `12002` 是请求频率限制，默认 1 分钟后重试（尊重 `Retry-After`），不会让整个提供方停一小时。
  - **结果下载重试**：作业完成后下载失败（传输错误、存储主机 5xx/429）最多试 3 次、间隔翻倍，不重新上传；仍失败才算最终失败。被拒绝的地址或超大结果不重试。
- **批准**：云模式 `ServiceConfig.URL` 固定为 `https: / paddleocr.aistudio-app.com`，按（库、用途 `parse`、该地址）批准，私密条目与 `offline`/`no_upstream` 一律零请求，机制与 MinerU 云相同（见下节）。自建服务在非回环地址时同样要求确认。
- **选用**：外部版面解析器的选用顺序是 MinerU、PaddleOCR、Docling（取第一个已启用且可用的）；`ParserPriority` 在同一论文存在多份结果时的并列取舍中 PaddleOCR 排在 MinerU 之后、Docling 之前。
- **参考文献**：PaddleOCR 只给参考文献原文（`reference` 块，按 `[n]` 拆条，用正则取年份与 DOI），不给标题与作者。`ParseOutput.RefsRawOnly` 标记这种引用：只补空缺，不会替换 GROBID 已解析出标题或作者的引用（[refs.go](../../internal/app/pipeline/refs.go)）。
- **标题层级**：PaddleX 的 JSON 不带标题层级（`parsing_res_list` 只有 `block_label/content/bbox/id/order/group_id`），所以层级一律从编号推（`2.1` 是 2 级，罗马数字与无编号是 1 级）。

### 能力发现（`ServiceCapabilities`）

- 每个外部解析器的探测除了健康与版本，还产出一份 [ServiceCapabilities](../../internal/domain/model/service.go)：`engine`（背后的管线）、`model`、`provides`（`metadata`、`authors`、`abstract`、`references`、`references_raw`、`sections`、`tables`、`formulas_latex`、`formulas`、`figures`、`code`、`charts`、`footnotes`、`ocr`）、`coords`（`none`/`block`/`sentence`）、`languages`、`source`（`probe` 或 `static`）。
- 来源有两层：**静态知识**（[capabilities.go](../../internal/domain/parse/capabilities.go) 的 `StaticServiceCapabilities`，对应 [parse-fields.md](parse-fields.md)）和**探测读到的**。探测读到什么因引擎而异：GROBID 的 `/api/version`、Docling 的 `/version`、MinerU 的 openapi 路径与 4.x 版本串（决定 `code`、`charts`）、PaddleX 的 `/openapi.json`（管线与 `useChartRecognition` 等字段）。探测只收窄静态能力，不凭空增加。
- 使用处：设置页每个解析器分区的“提供”一行（`provides`、位置精度、来源是服务自报还是 armari 的静态知识），已配置服务列表里的解析器条目；`ServiceStatus.Capabilities` 变化算状态变化。没有自动路由引擎（按能力挑解析器）：选用顺序仍是固定的。

### MinerU 云的外发与批准

- **服务地址与批准**：云模式下 `ServiceConfig.URL` 固定为 `https: / mineru.net`（`ServiceConfig.Mode = "cloud"`），按（库、用途 `parse`、该地址）批准；设置页的 MinerU 区块在批准前说明"整份 PDF 上传到第三方云"和日额度。`CheckSendAllowed` 对私密条目、未批准、`offline` / `no_upstream` 一律拒绝，被拒时零请求。
- **上传和下载主机**：接口返回的预签名上传地址和结果地址在别的主机（对象存储、CDN）。采用"最小正确"方案：不要求用户批准这些主机，而是由 [`privacy.WithJobOrigin`](../../internal/domain/privacy/privacy.go) 把接口在当次解析里返回的 `https` 主机写进该次请求的 `RequestMeta.JobOrigins`，`Policy.Check` 对本地可选类（含解析）把它们视为已确认；联网模式、私密条目、该用途的撤销、`https` 与公网主机的要求仍然生效，并且每一跳（含重定向）都逐跳检查——重定向到没被接口点名的主机会被拒绝，也不会带着凭据过去。流水线在 `RequestMeta` 上显式设置 `Purpose = parse`。
- **主机解析与上传前复核**：接口点名的上传和下载主机在拨号层再检查一次：云作业用 `modelstore.NewHardenedTransport`（解析一次域名、拒绝回环/私有/链路本地/CGNAT 等非公网地址、直接拨已验证的 IP，没有 DNS 重绑定窗口）做底层传输，所以域名指向内网的预签名地址会被拒（隐私层只能看出字面 IP）。注入了非 `*http.Transport` 的传输（测试替身）时不替换；设置了 `HTTPS_PROXY` 等代理环境变量时该辅助函数按设计不加固（域名由代理解析）。创建批次和上传是两步，期间用户可能撤销批准，而预签名地址不在被撤销的来源上，每请求的隐私检查发现不了；所以上传前 `RecheckApproval` 重新读论文并调用 `CheckSendAllowed`，不通过就以 `privacy.ErrDenied` 结束作业（流水线按“跳过”处理，PDF 不外发）。
- **令牌**：槽位 `mineru_api_token`（环境变量 `ARMARI_SECRET_MINERU_API_TOKEN`）。只在发往 mineru.net 接口地址的请求里带 `Authorization: Bearer`，上传和下载请求不带任何认证；传输错误会去掉 URL（预签名地址含签名）；令牌不进日志、错误和审计。
- **状态与探测**：云接口没有便宜的带认证检查，`ServiceManager.Probe` 在云模式下不发请求，只检查令牌是否已设置（`Available` = 令牌存在且已批准且联网模式允许）。令牌被云拒绝在第一次解析时暴露。
- **并发**：云与非回环的解析服务走独立的 `parse_remote` 车道（入队时按服务状态决定车道，见 [sched.md](sched.md)）。
- **配置**：`services.mineru.mode`（`local` 默认 / `cloud`）、`services.mineru.cloud_model`（`vlm` 默认 / `pipeline`）是新增可选键，`config_version` 不变。`ConfigHash` 含云模式和模型版本，换模型会产生新的解析结果。

## 4. 状态转换与约束

- **服务状态**：`Disabled` ↔ `Enabled (Available=false)` ↔ `Enabled (Available=true)`；每次实质字段变化递增 `ServiceStatus.Generation`。
- **文档状态**：解析失败返回错误（`failed`）；解析成功但文本量过少标记为 `empty`（不作为 `is_current`）；否则为 `ok`。
- **安全约束**：纯 Go（`CGO_ENABLED=0`）；默认 HTTP 客户端阻止重定向到非回环主机（除非 `AllowNonLoopback=true`）；单测不访问外网与真实用户目录。

## 5. 失败时的行为

- 服务不可达、超时或返回非 2xx：返回包装错误，[ServiceManager](../../internal/domain/parse/services.go) 将 `Available` 置为 `false` 并记录 `Error`；不影响进程内 `builtin` 解析（符合  降级表）。
- 未确认的非回环地址或私密条目外发非回环地址：在发起网络请求前直接拒绝（`ErrNonLoopbackUnconfirmed` / `ErrPrivatePaperDisallowed`）。
- PDF 缺少 `CropBox` 或损坏导致页盒读取失败：回退到外部服务返回的页面尺寸或 0 尺寸并继续解析文本。

## 5.1 一键启动（ P1）

桌面版检测到 Docker 时，设置 → 解析器页提供“启动解析服务”按钮，内部写出嵌入的 `deploy/compose.yaml` 并运行 `docker compose -p armari-parse up -d`，成功后触发一次服务探测；不会自动启用服务。实现与测试见 [app-shell.md](app-shell.md) 的“启动本机解析服务”一节。

## 6. 验证命令

```sh
make check
CGO_ENABLED=1 go test -race -count=1 ./internal/domain/parse/...
# 可选：连接本机 docker compose 服务运行真实 PDF 集成测试
ARMARI_EXTERNAL_TEST_PDF=/path/to/paper.pdf go test -v -tags external_integration ./internal/domain/parse/...
# 可选：用自己的令牌对真实 mineru.net 跑一次（会上传测试 PDF，消耗额度；make check 不跑）
ARMARI_SECRET_MINERU_API_TOKEN=... ARMARI_EXTERNAL_TEST_PDF=/path/to/paper.pdf go test -v -tags external_integration -run MinerUCloudLive ./internal/domain/parse/...
```
