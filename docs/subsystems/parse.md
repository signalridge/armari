# 解析、DocJSON 与分块

覆盖包：`internal/domain/docjson`、`internal/domain/parse`（`parse.go`、`builtin*.go`）、`internal/domain/chunk`。

## 职责与边界

- **`internal/domain/docjson`**：定义所有解析器共用的统一文档结构（[`Document`](../../internal/domain/docjson/docjson.go)、`Page`、`Block`、`Span`）、JSON 编解码与校验（[`Encode`](../../internal/domain/docjson/docjson.go)、[`Decode`](../../internal/domain/docjson/docjson.go)、[`Document.Validate`](../../internal/domain/docjson/docjson.go)），以及页面坐标系转换（[`FromPDFRect`](../../internal/domain/docjson/coords.go)、[`FromBottomLeftRect`](../../internal/domain/docjson/coords.go)、[`FromTopLeftWH`](../../internal/domain/docjson/coords.go)、[`RotatedPageSize`](../../internal/domain/docjson/coords.go)）。
- **`internal/domain/parse`**：定义 [`Parser`](../../internal/domain/parse/parse.go) 适配器接口、能力检查（[`InspectDoc`](../../internal/domain/parse/parse.go)）、不可变产物目录写入（[`WriteArtifacts`](../../internal/domain/parse/parse.go)）、`parsed_docs` 持久化与当前结果选用/切换（[`SaveAndSelect`](../../internal/domain/parse/parse.go)、[`SelectBest`](../../internal/domain/parse/parse.go)、[`ReconcileCurrentTx`](../../internal/domain/parse/parse.go)），以及基于 `internal/domain/pdftext` 的纯 Go 内置解析器（[`BuiltinParser`](../../internal/domain/parse/builtin.go)）。外部解析器（`grobid`、`docling`、`mineru`）由独立文件实现同一 `Parser` 接口。
- **`internal/domain/chunk`**：按分块规则将 DocJSON 与论文摘要、笔记、标注切分为分块，并作为写入 `chunks` 表的唯一入口（[`ChunkDocTx`](../../internal/domain/chunk/store.go)、[`ReplacePaperAbstractTx`](../../internal/domain/chunk/store.go)、[`ReplacePaperNotesTx`](../../internal/domain/chunk/store.go)、[`ReplaceAttachmentAnnotationsTx`](../../internal/domain/chunk/store.go)），在同一事务内按内容/输入哈希复用未变更分块的 `embeddings` 并同步维护 `chunk_fts`。

## 数据的唯一来源

- **解析原始输出与 DocJSON**：存放在 `<文件库目录>/derived/<attachment_sha256>/<parser>-<version>-<config_hash>/` 下的 `doc.json` 与可选 `raw.*`，由 [`WriteArtifacts`](../../internal/domain/parse/parse.go) 经临时目录原子重命名生成；写完后不可变，不覆盖已有 `doc.json`。
- **解析元数据与当前选用**：`parsed_docs` 表记录解析状态、实际能力标记与 `is_current`；同一附件至多有一条 `is_current = 1`（受 `parsed_docs_current` 唯一索引约束）。
- **分块与全文索引**：`chunks` 表及其同步的 `chunk_fts`（由 `ftsindex.InsertChunk` / `ftsindex.DeleteChunk` 维护）；`chunks.text` 只存原文，不含上下文头（`论文标题 > 章节路径` 由 `embed.FormatChunkInput` 在计算向量时拼接）。
- **定位的真实性**：附件内容的唯一身份是 `attachments.sha256`；文件路径不在定位或派生数据中持久化。

## 主要运行路径

1. **解析与落盘**：调用方执行 `Parser.Parse(ctx, pdfPath)` 得到 `Result`（`DocJSON` + 可选 `Raw`），随后调用 `parse.SaveAndSelect`：
   - 若解析成功：将产物原子写入 `derived/<sha256>/<parser>-<version>-<confighash>/`，调用 `InspectDoc` 统计 `has_sections`、`has_coords`、`has_tables`、`has_equations`、`text_chars`、`pages_ok`，判定 `status = 'ok'` 或 `'empty'`；更新 `attachments.page_count` 与 `has_text_layer`。
   - 若 `parseErr != nil`：在 `parsed_docs` 记录 `status = 'failed'`，不修改现有 `is_current`。
2. **当前结果选用与切换**：`ReconcileCurrentTx` 在同一事务中读取该附件所有 `status = 'ok'` 的记录，经 `SelectBest` 按 `has_coords > has_sections > (has_tables + has_equations) > text_chars > (mineru > docling > grobid > builtin)` 选出最优结果。若胜出者不同于当前 `is_current = 1`，则先清除旧 `is_current`、置新 `is_current = 1`，同时排入新的 `chunk` 任务；**不提前删除旧分块或向量**，保留现有分块与 `embeddings` 供随后运行的 `chunk` 任务按内容/输入哈希复用，避免解析器升级时全量重算向量，也避免切换与重分块窗口期内检索为空。
3. **分块写入**：`chunk.ChunkDocTx` 从 `parsed_docs JOIN attachments` 反查 `attachment_id`、`paper_id`、`is_current`、`attachment_sha256`，拒绝非 `is_current` 或哈希不一致的文档；按分块规则切分并按内容哈希复用原有同附件分块及其 `embeddings`（更新 `doc_id`、位置与定位信息），仅删除不再存在的旧分块并同步 `chunk_fts`（同时通知驻留进程内存向量索引删除已移除的分块 ID）。

## 当前结果与附件内容

`parsed_docs` 的唯一键是（`attachment_id`、`attachment_sha256`、`parser`、`parser_version`、`config_hash`），同一份 PDF 挂在两篇论文下各自有解析记录（产物目录仍按哈希共用）。`ReconcileCurrentTx` 只在附件**当前** `sha256` 的解析结果中选用；换链接或内容变化后，[`ClearStaleCurrentTx`](../../internal/domain/parse/parse.go) 清除指向旧内容的 `is_current`，`attachment.relink` 在同一事务里调用它，并在新内容没有当前解析时排入解析任务（入队失败会让整次重新链接回滚）。

## 内置解析器的文本清理（BuiltinVersion 1.1.0）

[`BuiltinParser.Parse`](../../internal/domain/parse/builtin.go) 在生成 DocJSON 前，对按页的行切片依次执行三步（实现在 [`builtin_text.go`](../../internal/domain/parse/builtin_text.go)）：

1. **去页眉页脚**：每页顶部和底部各取 3 个非空行，数字归一化为 `#` 后，若同一归一化行出现在至少 `max(3, 30% 页数)` 页上就整行删除（页码、`Journal Vol. 3`、`Published as a conference paper at ...` 等）。长度超过 120 字符的行不参与。
2. **修复行尾连字符**：PDFium 把行尾连字符输出为词中间的 U+FFFE（行尾换行已被吞掉），另有 U+00AD。按全文词表判定：拼接后的词在文中别处出现则合并（`transduc\ufffetion` → `transduction`）；带连字符的复合词在别处出现则保留 `-`；两者都无证据时，右半部分以大写字母或数字开头保留 `-`（`Lucene-BM25`），否则合并（沿用 pdf.js 的做法，`position\ufffewise` → `positionwise`）。悬空标记直接丢弃。
3. **标记参考文献**：从前 1/10 页之后第一条独立整行的 `References` / `Bibliography` / `参考文献` 标题（可带序号，后面 10 行内须出现年份或 `[n]` 之类的条目特征，以排除 `Reference:` 表格标签）起，到附录标题（`Appendix`、`A. Appendix`、`10 APPENDIX`、`Supplementary material`）或短的字母编号标题（`A Extended derivations`、`B.1 Datasets`）止，或到第一页“条目特征行不足 1/5”的页起止，之间的行输出为 `BlockReference`。附录不会被当作参考文献。分块器已跳过该类型，但块仍保留在 `doc.json` 中，供将来需要参考文献的路径使用。

行尾连字符与高亮：`BuiltinVersion` 已升到 `1.1.0`，`config_hash` 随之改变，旧版本解析结果不会被覆盖。**不会自动重新解析**：只有新导入、“重建派生数据”或手动重试才会产生 1.1.0 的解析结果，已有文库在那之前仍使用 1.0.0 的分块；触发重建时几乎所有分块文本都会改变，嵌入基本无法复用，需要整库重新嵌入。

阅读器高亮：前端 `searchQuoteInPageItems`（`src/features/reader/engine/locator.ts`）的紧凑回退匹配同时忽略空白、`-`、U+00AD 和 U+FFFE，因此含已合并单词的引句仍能在文本层上高亮。

## 已知缺陷

- 内置解析器没有标题与双栏信息：`section_path` 为空，双栏顺序未评估。
- 目录页若含独立的 `References` 行且位于文档后 3/4，会被误判为参考文献起点（论文类文档极少见）。

## 状态转换

- **`parsed_docs.status`**：`ok`（`text_chars >= DefaultMinTextChars`）、`empty`（文本量过少如扫描件，`is_current` 恒为 0）、`failed`（解析出错，不影响已有 `is_current`）。

## 重要约束

- **坐标唯一约定**：所有进入 `DocJSON.Blocks[].Spans[].Rect`、`chunks.rects` 与 `model.Locator.Rects` 的矩形必须为 CropBox 左上角原点、应用旋转后 x 向右 y 向下、单位 PDF 点的 `[x1, y1, x2, y2]`。
- **`chunks.paper_id` 一致性**：任何写 `chunks` 的代码必须经由 `internal/domain/chunk`；`ChunkDocTx` 与 `ReplaceAttachmentAnnotationsTx` 从数据库连接关系反查 `paper_id`，不信任调用方传入的外部 `paper_id`。
- **无孤儿行**：删除/重切分块必须在同一事务内同步删除 `chunk_fts` 行与外键关联的 `embeddings` 行，并在事务提交后由上层驻留进程从内存向量索引 `vindex.Flat` 中移除已删除的 `chunk_id`。
- **不误删用户标注**：解析结果切换或重新分块只删除 `doc_id IS NOT NULL` 的文档派生分块，不动 `kind = 'annotation'` 的用户标注分块。

## 失败时的行为

- 读取、解析或哈希缺失/为空一律视为未知或失效。
- `Parser.Parse` 返回错误时，事务仅记录 `status='failed'`，原有 `is_current`、分块与全文索引保持可用（降级）。
- `ChunkDocTx` 在 `is_current = 0` 或 `sha256` 不匹配时返回 `ErrDocNotCurrent` / `ErrPaperMismatch` 并回滚事务。

## 验证命令

```sh
CGO_ENABLED=0 go vet ./internal/domain/docjson/... ./internal/domain/parse/... ./internal/domain/chunk/...
CGO_ENABLED=0 go test -count=1 ./internal/domain/docjson/... ./internal/domain/parse/... ./internal/domain/chunk/...
CGO_ENABLED=1 go test -race -count=1 ./internal/domain/docjson/... ./internal/domain/parse/... ./internal/domain/chunk/...
```

- **云解析每日额度提示**：PaddleOCR AI Studio（`daily page quota used up`）与 MinerU（`daily quota reached`）的额度用尽错误保持英文原文，前端 `formatJobMessageLabel` 匹配 `paddleocr|mineru cloud daily … quota` 后以五种语言显示 `jobQuotaParserDaily`（“今日额度已用完，重置后自动重试”）。

## 云解析续传

`MinerUCloudConfig.Resume` 与 `PaddleOCRCloudConfig.Resume`（接口 [`CloudResumeStore`](../../internal/domain/parse/cloud_resume.go)）让一次云解析在上传成功后记住远端 id。重试先读 id：有则直接轮询，无则创建并上传。`settle` 的取舍：最终失败（`ErrParseRejected`，含超时、结果不可用）清除 id；隐私拒绝返回 `ErrCloudResumePending`（保留 id，调用方推迟）；取消与 token 失效保留 id。存储键是引擎（MinerU 含模型，PaddleOCR 用 ConfigHash）+ token 指纹 + PDF 内容 SHA-256，不依赖附件行；只有续传的 id 才把远端 404 / `-60012` 当作已过期。已超时的上下文遇到隐私拒绝按超时处理，不算暂停。实现和作业侧的处理见 [pipeline](pipeline.md)。
