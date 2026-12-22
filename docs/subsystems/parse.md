# 解析、DocJSON 与 `paperdoc` 索引

覆盖包：`internal/domain/docjson`、`internal/domain/parse`（`parse.go`、`builtin*.go`）、`internal/domain/paperdoc`。

## 职责与边界

- **`internal/domain/docjson`**：定义所有解析器共用的统一文档结构（[`Document`](../../internal/domain/docjson/docjson.go)、`Page`、`Block`、`Span`）、JSON 编解码与校验（[`Encode`](../../internal/domain/docjson/docjson.go)、[`Decode`](../../internal/domain/docjson/docjson.go)、[`Document.Validate`](../../internal/domain/docjson/docjson.go)），以及页面坐标系转换（[`FromPDFRect`](../../internal/domain/docjson/coords.go)、[`FromBottomLeftRect`](../../internal/domain/docjson/coords.go)、[`FromTopLeftWH`](../../internal/domain/docjson/coords.go)、[`RotatedPageSize`](../../internal/domain/docjson/coords.go)）。
- **`internal/domain/parse`**：定义 [`Parser`](../../internal/domain/parse/parse.go) 适配器接口、能力检查（[`InspectDoc`](../../internal/domain/parse/parse.go)）、不可变产物目录写入（[`WriteArtifacts`](../../internal/domain/parse/parse.go)），以及基于 `internal/domain/pdftext` 的纯 Go 内置解析器（[`BuiltinParser`](../../internal/domain/parse/builtin.go)）。外部解析器（`grobid`、`docling`、`mineru`、`paddleocr`）由独立文件实现同一 `Parser` 接口。
- **`internal/domain/paperdoc`**：将解析结果与 `DocJSON` 压缩编码为每附件一行（[`Prepare`](../../internal/domain/paperdoc/codec.go)），按解析器优先级（`mineru > paddleocr > docling > grobid > builtin`）经 [`UpsertTx`](../../internal/domain/paperdoc/store.go) 写入 `paper_docs`（`outline_json`、zstd `text_z` 与分离的 `layout_z`），并在同一事务内通过 `ftsindex` 同步更新无内容表 `paper_body_fts`；切换 `is_current` 解析结果或重新链接文件时在同一事务内维护当前索引一致性。

## 数据的唯一来源

- **解析原始输出与 DocJSON**：存放在 `<文件库目录>/derived/<attachment_sha256>/<parser>-<version>-<config_hash>/` 下的 `doc.json` 与可选 `raw.*`，由 [`WriteArtifacts`](../../internal/domain/parse/parse.go) 经临时目录原子重命名生成；写完后不可变，不覆盖已有 `doc.json`。
- **文档级派生正文与目录索引（`migrations/0002_paper_index.sql`）**：`paper_docs`（每附件一行，主键 `attachment_id`，包含 `status`、`outline_json`、`text_z`、`layout_z` 与 `body_hash`）及同步维护的无内容 FTS5 表 `paper_body_fts`（`rowid = paper_docs.seq`，含 `headings` 与 `body`）。
- **定位的真实性**：附件内容的唯一身份是 `attachments.sha256`；文件路径不在定位或派生数据中持久化。

## 主要运行路径

1. **解析与落盘**：调用方执行 `Parser.Parse(ctx, pdfPath)` 得到 `Result`（`DocJSON` + 可选 `Raw`），将产物原子写入 `derived/<sha256>/<parser>-<version>-<confighash>/`，更新 `attachments.page_count` 与 `has_text_layer`。
2. **编码与优选入库**：调用 [`paperdoc.Prepare`](../../internal/domain/paperdoc/codec.go) 构建目录树（含 8 位内容哈希 `hash` 与表格清单）并压缩正文与坐标；随后在写事务内调用 [`paperdoc.UpsertTx`](../../internal/domain/paperdoc/store.go)，校验附件当前 `sha256` 与解析器优先级，仅在优先级胜出、内容变化或无可用记录时更新 `paper_docs`（保留 `seq`）并先删后插同步 `paper_body_fts`；若同优先级升级版本失败而已有 `status='ok'` 行，保留可用正文与 FTS 仅更新失败版本号避免死循环。
3. **重链接与清理**：附件内容变更或重新链接时清除或替换对应 `paper_docs` 行，由 `AFTER DELETE` 触发器或 `ftsindex` 同步清理 `paper_body_fts`。

## 内置解析器的文本清理（BuiltinVersion 1.1.0）

[`BuiltinParser.Parse`](../../internal/domain/parse/builtin.go) 在生成 DocJSON 前，对按页的行切片依次执行三步（实现在 [`builtin_text.go`](../../internal/domain/parse/builtin_text.go)）：

1. **去页眉页脚**：每页顶部和底部各取 3 个非空行，数字归一化为 `#` 后，若同一归一化行出现在至少 `max(3, 30% 页数)` 页上就整行删除（页码、`Journal Vol. 3`、`Published as a conference paper at ...` 等）。长度超过 120 字符的行不参与。
2. **修复行尾连字符**：PDFium 把行尾连字符输出为词中间的 U+FFFE（行尾换行已被吞掉），另有 U+00AD。按全文词表判定：拼接后的词在文中别处出现则合并（`transduc\ufffetion` → `transduction`）；带连字符的复合词在别处出现则保留 `-`；两者都无证据时，右半部分以大写字母或数字开头保留 `-`（`Lucene-BM25`），否则合并（沿用 pdf.js 的做法，`position\ufffewise` → `positionwise`）。悬空标记直接丢弃。
3. **标记参考文献**：从前 1/10 页之后第一条独立整行的 `References` / `Bibliography` / `参考文献` 标题（可带序号，后面 10 行内须出现年份或 `[n]` 之类的条目特征，以排除 `Reference:` 表格标签）起，到附录标题（`Appendix`、`A. Appendix`、`10 APPENDIX`、`Supplementary material`）或短的字母编号标题（`A Extended derivations`、`B.1 Datasets`）止，或到第一页“条目特征行不足 1/5”的页起止，之间的行输出为 `BlockReference`。附录不会被当作参考文献。`paperdoc` 写入正文 FTS 与 L2 打分默认跳过该类型，但块仍保留在 `doc.json` 与 `paper_docs` 中，供 `includeReferences` 等路径使用。

行尾连字符与高亮：`BuiltinVersion` 已升到 `1.1.0`，`config_hash` 随之改变，旧版本解析结果不会被覆盖。**不会自动重新解析**：只有新导入、“重建派生数据”或手动重试才会产生 1.1.0 的解析结果，已有文库在那之前仍使用 1.0.0 的索引。

阅读器高亮：前端 `searchQuoteInPageItems`（`src/features/reader/engine/locator.ts`）的紧凑回退匹配同时忽略空白、`-`、U+00AD 和 U+FFFE，因此含已合并单词的引句仍能在文本层上高亮。

## 已知缺陷

- 内置解析器没有标题与双栏信息：`section_path` 为空，双栏顺序未评估。
- 目录页若含独立的 `References` 行且位于文档后 3/4，会被误判为参考文献起点（论文类文档极少见）。

## 状态转换

- **`parsed_docs.status`**：`ok`（`text_chars >= DefaultMinTextChars`）、`empty`（文本量过少如扫描件，`is_current` 恒为 0）、`failed`（解析出错，不影响已有 `is_current`）。

## 重要约束

- **坐标唯一约定**：所有进入 `DocJSON.Blocks[].Spans[].Rect`、`paper_docs.layout_z` 与 `model.Locator.Rects` 的矩形必须为 CropBox 左上角原点、应用旋转后 x 向右 y 向下、单位 PDF 点的 `[x1, y1, x2, y2]`。
- **`paper_docs` 一致性**：任何写 `paper_docs` 的代码必须经由 `internal/domain/paperdoc`；`UpsertTx` 校验附件当前 `sha256` 与解析器优先级，防止陈旧解析覆盖最新内容或高优先级解析。
- **无孤儿索引**：更新或删除 `paper_docs` 时在同一事务内同步先删后插 `paper_body_fts`（删除 `paper_docs` 由数据库 `AFTER DELETE` 触发器清理 `paper_body_fts`）。

## 失败时的行为

- 读取、解析或哈希缺失/为空一律视为未知或失效。
- `Parser.Parse` 返回错误时，事务仅记录 `status='failed'`，原有可用 `paper_docs` 行与 `paper_body_fts` 保持可用（降级）。

## 验证命令

```sh
CGO_ENABLED=0 go vet ./internal/domain/docjson/... ./internal/domain/parse/... ./internal/domain/paperdoc/...
CGO_ENABLED=0 go test -count=1 ./internal/domain/docjson/... ./internal/domain/parse/... ./internal/domain/paperdoc/...
CGO_ENABLED=1 go test -race -count=1 ./internal/domain/docjson/... ./internal/domain/parse/... ./internal/domain/paperdoc/...
```

- **云解析每日额度提示**：PaddleOCR AI Studio（`daily page quota used up`）与 MinerU（`daily quota reached`）的额度用尽错误保持英文原文，前端 `formatJobMessageLabel` 匹配 `paddleocr|mineru cloud daily … quota` 后以五种语言显示 `jobQuotaParserDaily`（“今日额度已用完，重置后自动重试”）。

## 云解析续传

`MinerUCloudConfig.Resume` 与 `PaddleOCRCloudConfig.Resume`（接口 [`CloudResumeStore`](../../internal/domain/parse/cloud_resume.go)）让一次云解析在上传成功后记住远端 id。重试先读 id：有则直接轮询，无则创建并上传。`settle` 的取舍：最终失败（`ErrParseRejected`，含超时、结果不可用）清除 id；隐私拒绝返回 `ErrCloudResumePending`（保留 id，调用方推迟）；取消与 token 失效保留 id。存储键是引擎（MinerU 含模型，PaddleOCR 用 ConfigHash）+ token 指纹 + PDF 内容 SHA-256，不依赖附件行；只有续传的 id 才把远端 404 / `-60012` 当作已过期。已超时的上下文遇到隐私拒绝按超时处理，不算暂停。实现和作业侧的处理见 [pipeline](pipeline.md)。
