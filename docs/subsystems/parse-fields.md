# 解析引擎字段矩阵（`parse-fields`）

> 适配器细节见 [parse-external.md](parse-external.md)，文档模型见 [parse.md](parse.md)。

这页回答一个问题：**同一篇论文交给不同的解析引擎，armari 最后能拿到哪些字段，每个字段从引擎的哪个原生字段来。** 它也是“某个引擎能给什么”的唯一依据：设置页每个解析器分区里的“提供”一行（`ServiceCapabilities.provides`）、静态能力表（[capabilities.go](../../internal/domain/parse/capabilities.go) 的 `StaticServiceCapabilities`）都按这页维护。换引擎、升级引擎或改适配器时，先改这页，再改代码。

## 1. 共同核心与归一化

各引擎的原生输出差别很大（GROBID 是 TEI XML，Docling 是 `texts/tables/pictures` 加 `$ref` 树，MinerU 是 `middle.json` 或 docvortex，PaddleOCR 是 `parsing_res_list`），但进入 armari 的都是同一个 `docjson.Document`。不管引擎是什么，下面这些**共同核心**都有，并且在转换时被归一成同一种形状：

| 共同核心 | DocJSON 里的形状 | 归一化规则 |
|---|---|---|
| 章节 | `BlockTitle`（全文第一个标题）、`BlockHeading`（`Level` ≥ 1）、每个块的 `SectionPath` | 引擎给层级就用引擎的；没给就从编号推（`2.1` 是 2 级，`2.1.1` 是 3 级，`II.` 与无编号是 1 级）。`SectionPath` 一律由适配器按层级栈维护 |
| 正文 | `BlockParagraph`（`Text`） | 软换行合并成空格，行尾连字符去掉 |
| 表格 | `BlockTable`（`Text` 是单元格纯文本，`Markdown` 是 Markdown 表格） | HTML 表（Docling `grid`、MinerU 与 PaddleOCR 的 `<table>`）统一转 Markdown；不能转时只留纯文本 |
| 公式 | `BlockEquation`（`Text` 与 `Markdown` 都是 LaTeX 或原文） | PaddleOCR 与 MinerU 去掉 `$…$`/`$$…$$`/`\[…\]` 外壳，只留 LaTeX；GROBID 与 Docling 给 PDF 里的原文 |
| 图与图注 | `BlockFigure`（图本身）、`BlockCaption`（图注、表注） | 图内识别出的文字不当正文 |
| 脚注 | `BlockFootnote` | — |
| 参考文献 | `BlockReference`（原文）；能解析的另有 `RefEntry`（`Raw/Title/Authors/Year/DOI`） | 编号标记（`[1]`、`(2)`、`3.`）从 `Raw` 里去掉，一块里多条按编号拆开 |
| 页眉页脚、页码 | **丢弃**，不进 DocJSON | 引擎标了 `header/footer/page_number/aside_text` 的块一律不要 |
| 阅读顺序 | `Blocks` 的数组顺序 | 引擎给的阅读顺序；多栏由引擎负责 |
| 位置 | 每块的 `Spans[]`，`Rect` 为 PDF 点（左上原点） | 各引擎的坐标系统一换算到 PDF 点 |

引擎之间**不同**的只有“有没有”和“精细到哪一层”：元数据与解析后的参考文献基本只有 GROBID 有；公式 LaTeX 只有 MinerU 与 PaddleOCR 有；位置精度从句子（GROBID）到块（其余）。这些差异就是  的矩阵，也是设置页“提供”一行显示的内容。

## 2. 字段矩阵

图例：**N** 引擎原生提供（括号里是原生字段）；**D** 由适配器从别的字段推出；**—** 没有。

列：`builtin` 是进程内纯 Go 文本抽取（无版面）；`GROBID`、`Docling` 是各自的服务；`MinerU 2/3` 是 2.x–3.x 的 `mineru-api`；`MinerU 4` 是 4.x 的 docvortex；`MinerU 云` 是 mineru.net（结果包里的 `layout.json` 可能是前两种形态之一）；`Paddle-VL` 是 PaddleOCR-VL（1.5/1.6/1.8）；`PP-SV3` 是 PP-StructureV3。**自建服务与 AI Studio 云端的 PaddleOCR 在每一格都相同**（同一个转换器）。

### 2.1 元数据（`FrontMetadata`）

| 字段 | builtin | GROBID | Docling | MinerU 2/3 | MinerU 4 | MinerU 云 | Paddle-VL | PP-SV3 |
|---|---|---|---|---|---|---|---|---|
| 标题 | — | N（`titleStmt/title`） | D（首个 `title` 文本，仅作 `BlockTitle`） | D（`text_level=1` 的首块，仅作 `BlockTitle`） | D（`doc_title`，仅作 `BlockTitle`） | 同对应形态 | D（`doc_title`，仅作 `BlockTitle`） | D（同左） |
| 摘要 | — | N（`profileDesc/abstract`，含坐标） | — | — | — | — | —（`abstract` 块成为标题加正文段落，不进元数据） | —（同左） |
| 作者 | — | N（`persName`，含 ORCID `idno`） | — | — | — | — | — | — |
| 年、日期 | — | N（`publicationStmt/date`） | — | — | — | — | — | — |
| 期刊或会议、出版者、卷、期、页 | — | N（`monogr/title`、`publisher`、`biblScope`） | — | — | — | — | — | — |
| DOI | — | N（`idno[@type=DOI]`） | — | — | — | — | — | — |
| 关键词 | — | N（`textClass/keywords`） | — | — | — | — | — | — |

> **现状**：流水线目前只存 `ParseOutput.Result` 与 `References`，不读 `ParseOutput.Metadata`；元数据识别走 scrape 与 Crossref 等路径。这一节记录的是适配器**能给**什么，供后续把版面解析得到的标题和摘要接进元数据时使用。

### 2.2 块类型

| 字段 | builtin | GROBID | Docling | MinerU 2/3 | MinerU 4 | MinerU 云 | Paddle-VL | PP-SV3 |
|---|---|---|---|---|---|---|---|---|
| 标题块 `BlockTitle` | — | N（`titleStmt`） | N（`title`） | D（`text_level=1` 的首块） | N（`doc_title`） | 同对应形态 | N（`doc_title`） | N（`doc_title`） |
| 章节标题与层级 `BlockHeading.Level` | — | N（`head/@n` 点分层级） | N（`section_header.level`） | N（`text_level`） | N（`paragraph_title` 加层级） | 同对应形态 | D（从编号推；PaddleX 的 JSON 不带层级字段） | D（同左） |
| 正文 `BlockParagraph` | N（每页一块纯文本） | N（`p`） | N（`text`） | N（`text`） | N（`text`） | 同对应形态 | N（`text`、`vertical_text`、`abstract`） | N（同左） |
| 公式 `BlockEquation` | — | N（`formula`，原文，非 LaTeX） | N（`formula.orig`，原文） | N（`interline_equation`，LaTeX） | N（`equation`，LaTeX） | 同对应形态 | N（`display_formula`，LaTeX，去外壳） | N（同左） |
| 表格 `BlockTable` 与 Markdown | — | N（`table`） | N（`table` 的 `grid/table_cells`） | N（`table_body`，HTML） | N（`table_body`，HTML） | 同对应形态 | N（`table`，HTML；开 `mergeTables` 后跨页合并） | N（同左，跨页合并另有 `mergeTables`） |
| 图 `BlockFigure` | — | N（`figure`） | N（`pictures`） | N（`image`） | N（`image`） | 同对应形态 | N（`image`） | N（`image`） |
| 图表数据 | — | — | — | N（3.x，`chart_body`） | N（`chart_body`） | 同对应形态 | N（`chart`，需 `useChartRecognition`；`列|列` 文本转 Markdown 表） | N（同左） |
| 图注、表注 `BlockCaption` | — | N（`figDesc`、`head`） | N（`caption`） | N（`*_caption`） | N（`*_caption`） | 同对应形态 | N（`figure_title`） | N（`figure_title`） |
| 脚注 `BlockFootnote` | — | N（`note[@place=foot]`） | N（`footnote`） | N（`*_footnote`、`page_footnote`） | N（`*_footnote`、`page_footnote`） | 同对应形态 | N（`footnote`、`vision_footnote`） | N（`footnote`） |
| 列表 `BlockList` | — | N（`list`） | N（`list`/`ordered_list` 组） | N（`list`） | N（`list`、`index`） | 同对应形态 | D（目录 `content` 块按行转列表） | D（同左） |
| 代码与算法 | — | — | N（`code`） | N（2.5 起 `code`、`algorithm`） | N（`code`、`algorithm_body`） | 同对应形态 | N（`algorithm`，围栏 Markdown） | N（`algorithm`） |
| 页眉页脚页码 | — | 不输出 | 丢弃（`furniture`） | 丢弃（`discarded_blocks`） | 丢弃（`header/footer/page_number`） | 同对应形态 | 丢弃（`header*`、`footer*`、`number`、`aside_text`） | 丢弃（同左） |
| 印章、公式编号 | — | — | — | — | — | — | 丢弃（`seal`、`formula_number`） | 丢弃 |
| 阅读顺序 | N（页序） | N（TEI 文档序） | N（`body.children` 的 `$ref` 序） | N（`para_blocks` 序） | N（docvortex 序） | 同对应形态 | N（`parsing_res_list` 序，服务端已按阅读顺序排好） | N（同左） |

### 2.3 位置

| 字段 | builtin | GROBID | Docling | MinerU 2/3 | MinerU 4 | MinerU 云 | Paddle-VL | PP-SV3 |
|---|---|---|---|---|---|---|---|---|
| 精度 | 页 | **句子**（`teiCoordinates`，含 `s`） | 块 | 块 | 块 | 块 | 块 | 块 |
| 原生坐标系 | — | 页面点，左上原点（`x,y,w,h`） | `BOTTOMLEFT`/`TOPLEFT` 原点，页点 | `middle.json` 页点；`content_list.json` 是 `0..1000` 归一化 | 页点 | 同对应形态 | **服务端渲染图的像素**（`block_bbox`，左上原点） | 同左 |
| 到  PDF 点 | — | 直接用 | 按页高翻转（`BOTTOMLEFT`） | 直接用；归一化的按页宽高缩放 | 直接用 | 同对应形态 | 逐页：`点 = 像素 × 页点尺寸 ÷ 渲染图像素尺寸`，像素尺寸取 `prunedResult.width/height`（没有则 `dataInfo.pages[i]`） | 同左 |
| 页面尺寸 | — | N（`facsimile/surface`） | N（`pages[].size`） | N（`page_size`） | N（`page_size`） | 同对应形态 | N（`prunedResult.width/height`，是像素） | 同左 |

### 2.4 参考文献与其他

| 字段 | builtin | GROBID | Docling | MinerU 2/3 | MinerU 4 | MinerU 云 | Paddle-VL | PP-SV3 |
|---|---|---|---|---|---|---|---|---|
| 参考文献原文 `BlockReference`、`RefEntry.Raw` | D（末尾章节启发式，仅块） | N（`biblStruct` 的 `raw_reference`） | D（“References”章节下的列表项，仅块） | —（`ref_text` 当段落） | —（`ref_text` 当段落） | 同对应形态 | N（`reference`；整块按 `[n]` 拆条，只认同一种形式、逐个加一的编号） | N（同左） |
| 参考文献标题、作者、年份、DOI（`RefEntry`） | — | N（`analytic/title`、`author`、`date`、`idno`） | — | — | — | — | D（`Year` 与 `DOI` 用正则从原文取；无标题与作者） | D（同左） |
| 参考文献可写入 `refs` 表 | — | 是（结构化，可替换旧值） | 否 | 否 | 否 | 否 | 是，但**只补空缺**：`RefsRawOnly` 标记使它不会覆盖 GROBID 已解析出标题或作者的引用 | 同左 |
| 文档语言/OCR | — | — | N（OCR，可选） | N（OCR） | N（OCR） | 同对应形态 | N（VL 模型识别，109 种语言；扫描件可直接解析） | N（PP-OCRv5） |

## 3. 位置的统一换算

`Spans[].Rect` 是  的“PDF 点、左上原点”。PaddleOCR 的坐标是**服务端渲染的整页图像上的像素**，不是 PDF 点，所以适配器不假定缩放倍率：

1. PaddleX 用 pypdfium2 渲染 PDF，默认 `scale = 2.0`（144 DPI），遇到像素上限会缩小，所以倍率不固定。
2. 每页取结果自带的 `prunedResult.width/height`（像素），回退 `dataInfo.pages[i].width/height`。
3. 分别按横纵向换算：`x_pt = x_px × 页宽(pt) ÷ 图宽(px)`，`y_pt = y_px × 页高(pt) ÷ 图高(px)`，页点尺寸取 PDF 自己的（旋转后的）页框。
4. 渲染图与 PDF 页的宽高比相差超过 3% 时（旋转、裁剪框不一致）不换算，该页的块只记页码、不记矩形，而不是给出错位的框（`HasCoords` 是整份文档的，别的页有矩形时仍为真）。
5. 结果超出页框的坐标夹到页框内。

## 4. 云与自建的差异（PaddleOCR）

PaddleX serving 的 `POST /layout-parsing` 与 AI Studio 异步任务的结果，**页面条目是同一种形状**（`layoutParsingResults[].prunedResult.parsing_res_list`），只有外层不同。适配器在转换前把两种外层归一，之后走同一个转换器：

| | 自建（PaddleX serving） | AI Studio（异步任务） |
|---|---|---|
| 外层 | 一个 JSON：`{logId, errorCode, errorMsg, result:{layoutParsingResults, dataInfo}}` | 结果 JSONL，每行 `{"result":{layoutParsingResults, …}}`，一行或多行，按页序拼接 |
| 错误 | HTTP 状态与 `errorCode` 同值 | 提交与轮询的 HTTP 状态；`state:failed` 带 `errorMsg` |
| 图片字段 | `markdown.images` 与 `outputImages` 是 base64 或空 | 是 BOS 签名链接（armari 不下载） |
| 页数 | 服务默认只处理前 10 页（`max_num_input_imgs`），页数不足视为永久失败并提示改配置 | 无此限制，单文件 50 MB、1000 页 |
| 请求参数 | 同一组字段：`useChartRecognition`、`useSealRecognition`、`markdownIgnoreLabels`、`restructurePages` 等 | 同一组，放在 `optionalPayload` |

## 5. 维护

- 加一个引擎或改一个适配器，先在  加一列或改一格，再改代码；`StaticServiceCapabilities` 与设置页的“提供”必须跟矩阵一致。
- 探测只能**收窄**静态能力（例如 PaddleX 的 `/openapi.json` 没有 `useChartRecognition` 字段就去掉“图表”），不能凭探测凭空增加矩阵里没有的能力。
- 红测放在 `internal/domain/parse/*_test.go`，样例放 `testdata/<引擎>/`，只用手写、脱敏的样例，不连真实服务。
