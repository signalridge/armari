# 导入（importer）

## 职责和边界

导入功能由三层协作完成：

- **`internal/domain/importer`**（无写副作用的解析、分类与只读迁移包）：
  - 标识符规范化与解析（[`ParseIdentifier`](../../internal/domain/importer/parse.go)、[`ParsedIdentifier`](../../internal/domain/importer/parse.go)）
  - 书目格式识别与解析（[`ParseBibliography`](../../internal/domain/importer/parse.go)、[`IsBibliographyPath`](../../internal/domain/importer/parse.go)），支持 BibTeX、RIS、EndNote、CSL-JSON
  - 快速粘贴文本自动分类与标识符提取（[`ClassifyPastedText`](../../internal/domain/importer/parse.go)）
  - Zotero 7 SQLite 迁移（[`ImportZoteroSQLite`](../../internal/domain/importer/zotero.go)）：先只读复制到独立临时快照（含并存 `-wal`/`-shm`），以只读方式解析条目、作者角色（含 `fieldMode=1` 机构作者）、嵌套文件夹、彩色与自动标签、HTML 净化转 Markdown 笔记（[`HTMLToMarkdown`](../../internal/domain/importer/zotero_html.go)）、托管/链接附件以及 Zotero 7 原生 PDF 标注（`itemAnnotations`）
  - Zotero / Paperlib CSV 导入（[`ParseZoteroCSV`](../../internal/domain/importer/zotero_csv.go)、[`ParseZoteroCSVReader`](../../internal/domain/importer/zotero_csv.go)）
- **`internal/domain/pdfannot`**（纯 Go `CGO_ENABLED=0` PDF 标注导入与带标注副本导出，基于内嵌 `pdfium.wasm` + `wazero`）：
  - 提取 PDF 页面裁剪框、旋转角度与页码标签（[`Engine.ReadPageBoxes`](../../internal/domain/pdfannot/ops.go)）
  - 提取标准 PDF `/Annot` 标注（`/Highlight`、`/Underline`、`/Squiggly`、`/Text`、`/FreeText`、`/Square`），按 `` 将 `/QuadPoints` / `/Rect` 换算为旋转后的 CropBox 左上角坐标，并提供幂等去重指纹（[`Engine.ImportFile`](../../internal/domain/pdfannot/ops.go)、[`DeduplicateImported`](../../internal/domain/pdfannot/types.go)）
  - 将库内标注写入新导出的 PDF 副本（[`Engine.ExportCopy`](../../internal/domain/pdfannot/export.go)），通过临时文件原子发布且拒绝覆盖源文件（[`ErrSameSourceAndDest`](../../internal/domain/pdfannot/types.go)）
- **`internal/app/ops`**（唯一的导入编排与执行入口）：
  - 统一实现 `import.file`、`import.identifier`、`import.bibliography`、`import.text`、`import.clipboard`、`import.zotero` 以及 PDF 标注往返操作 `annotation.import-pdf`、`annotation.export-pdf`，所有传输面（Desktop UI、桌面启动参数/单实例转发 `shell/app.go`、CLI、HTTP、MCP）均通过 `op.Registry` 调用同一套实现。
  - `import.zotero`、`annotation.import-pdf` 与 `annotation.export-pdf` 均强制校验 `caller.LibraryID` 库绑定（`enforceCallerLibraryBinding`）及本地路径访问策略（`LocalOnly` + `AllowedImportDirs`）。

边界：

- `internal/domain/importer` 不持有持久化数据库连接、任务队列或 `Service` 状态，不依赖 `mygo`；[`ImportZoteroSQLite`](../../internal/domain/importer/zotero.go) 仅对用户源库执行只读快照复制，绝不修改或以写模式打开原始 `zotero.sqlite`。
- `internal/domain/pdfannot` 不依赖 `mygo`，绝不修改源 PDF；坐标正逆变换与 [`internal/domain/docjson`](../../internal/domain/docjson/coords.go) 保持严格互逆。
- `internal/app/ops/import.go` 负责文件校验、SHA-256 读回核验、原子落盘（`files.PrepareAttachmentWithInfo`）、单一写事务提交（条目 + 附件 + 任务入队 + 幂等回执）以及 `moveSource` 删源保护。

## 数据的唯一来源

- **标识符归一化**：[`internal/domain/ident`](../../internal/domain/ident/ident.go)（`NormalizeDOI`、`NormalizeArXiv`、`FindDOIMatches`、`FindArXivIDs`）。
- **书目解析与引用键生成**：[`internal/domain/cite`](../../internal/domain/cite/entry.go)（`ParseBibTeXString`、`ParseRISString`、`ParseCSLJSONString`、`GenerateKey`、`Unique`）。
- **PDF 坐标换算**：[`internal/domain/docjson`](../../internal/domain/docjson/coords.go)（`FromPDFPoint`、`FromPDFRect`、`RotatedPageSize`）与 [`internal/domain/pdfannot`](../../internal/domain/pdfannot/coords.go)（`ToPDFPoint`、`ToPDFRect`、`RectToQuadPoints`、`QuadPointsToRect`）。
- **条目与附件唯一性**：SQLite `papers` 与 `attachments`（`attachments_path` 唯一索引、`attachments.sha256`、`papers.doi`、`papers.arxiv_id`）。

## 主要运行路径

1. **PDF 与书目文件导入（`ops` `import.file`）**
   - 桌面启动参数与单实例转发（[`importLaunchPaths`](../../internal/app/shell/app.go)）读取当前库默认 `link_mode` 后直接调用 `op.Registry.Invoke(..., "import.file", ...)`。
   - 对目录递归遍历可见 `.pdf` 与书目文件；PDF 先校验 `%PDF-` 文件头与 SHA-256 去重，再原子落盘并在单事务内写入条目、附件、入队 `identify` + `parse.builtin` 与保存幂等回执。
   - 书目文件（由 [`IsBibliographyPath`](../../internal/domain/importer/parse.go) 识别 `.bib`、`.bibtex`、`.ris`、`.enw`、`.csl.json`、`.json`、`.csl`）分派至书目解析路径。

2. **标识符导入（`ops` `import.identifier`）**
   - 通过 [`ParseIdentifier`](../../internal/domain/importer/parse.go) 归一化 DOI / arXiv 编号 / PMID（`10.48550/arXiv.*` 同时提取 DOI 与 arXiv 编号；版本号写入 `ArXivVersion`）。非标识符 URL 返回 [`ErrInvalidIdentifier`](../../internal/domain/importer/types.go)。
   - 在单事务内查重、建草稿并排入 `scrape`（以及 arXiv 对应的 `fetch_pdf`）。

3. **书目导入（`ops` `import.bibliography`）**
   - 通过 [`ParseBibliography`](../../internal/domain/importer/parse.go) 解析 BibTeX / RIS / EndNote / CSL-JSON，保留单条坏记录错误而不中断其余条目；完整元数据条目设为 `status='ok'` 并分配唯一引用键，否则设为 `status='draft'`。
   - 从文件导入时，条目 `file` 字段里存在且以 `%PDF-` 开头的文件按 `linkMode`（默认 `managed`）添加为附件；失败写入该条目的 `attachmentError`，不影响条目本身。

4. **快速粘贴（`ops` `import.text` / `import.clipboard`）**
   - 通过 [`ClassifyPastedText`](../../internal/domain/importer/parse.go) 依次检测 BibTeX、RIS、EndNote、CSL-JSON；若均不匹配则按单个标识符或自由文本内嵌 DOI/arXiv 列表提取去重后分派。

5. **Zotero 7 数据库与 CSV 迁移（`ops` `import.zotero` / `importer` `ImportZoteroSQLite` / `ParseZoteroCSV`）**
   - 桌面端通过 `+ 导入` 弹窗的「从 Zotero 导入」页签与 `文件 > 从 Zotero 导入…`（`file.import.zotero`）菜单项触发，调用原生文件/目录选择器（`Host.PickZoteroSource`）并执行两阶段 `dryRun` 预览与提交。
   - `dryRun: true` 返回条目总数、拟导入数、基于稳定标识符（`zotero_key` / DOI / arXiv / ISBN / 附件 SHA-256，不做标题碰撞误判）的冲突项、跳过项、净新增文件夹/标签与实际拟导入的附件/缺失附件/标注/笔记统计、缺失附件告警以及包含 `-wal`/`-journal` sidecar 的 `planToken`；`dryRun: false` 经 `op.RunIdempotentProjected` 排入 River `import_zotero` 长任务（`MaxAttempts: 1`），按 `100` 条分批事务提交并复用 `library.BulkImportCache`（避免 O(N²) 查表与孤儿作者扫描）、将缺失附件以 `state = "missing"` 持久化并保留其 Zotero 7 PDF 标注、`linked` + `keep_both` 路径冲突时自动回退托管副本并告警、按步长与时间节流通过 `river_job.metadata` 的 `$.armari_progress` 上报进度、在结束时单次排入 `reconcile_embed` 延迟嵌入，且对远程/`!CanSeePrivate` 调用方完全隐藏私密导入任务并脱敏摘要/路径。
   - [`ImportZoteroSQLite`](../../internal/domain/importer/zotero.go) 将源 `zotero.sqlite`（以及存在时的 `-wal` 或 `-journal`；若读取 sidecar 失败则立即报错拒绝）只读复制到临时目录并在快照上启用 `PRAGMA query_only = ON`，合并 `fields`/`fieldsCombined` 与 `itemTypes`/`itemTypesCombined`，过滤 `deletedItems` / `deletedCollections` 及其全部后代子文件夹、已删条目子笔记与非目标库标签，按父子拓扑顺序构建嵌套文件夹，优先读取 `syncedSettings` 的 `tagColors`，将无父条目的顶层独立 PDF 附件提升为草稿条目并保留其笔记/标注，对 `storage:<filename>` 与 `attachments:<relpath>` 严格执行单段 `items.key`、反斜杠归一化、词法与 `EvalSymlinks` 双重目录边界校验，并结合 [`pdfannot.Engine`](../../internal/domain/pdfannot/engine.go) 将 `itemAnnotations`（含 `ink` 的 `position.paths`）换算为 `` 坐标及规范点分隔 `SortIndex`。
   - [`ParseZoteroCSV`](../../internal/domain/importer/zotero_csv.go) 通过 [`ParseZoteroCSVReader`](../../internal/domain/importer/zotero_csv.go) 流式读取并自动区分 Zotero CSV 与 Paperlib CSV 表头，按方言准确解析机构作者与中文逗号作者名，使用大小写不敏感 `file: / ` URI 解码并拒绝未受限的相对路径。

6. **PDF 内嵌标注导入与副本导出（`ops` `annotation.import-pdf` / `annotation.export-pdf`、`pdfannot` `ImportFile` / `ExportCopy`、HTTP `GET /api/v1/attachments/{id}/annotated-pdf`）**
   - 阅读器工具栏统一提供标注导入/导出菜单（从 PDF 导入标注、导出带标注 PDF…、导出 Markdown…）；`annotation.import-pdf` 要求 `ScopeWrite` + `ScopeContent`；`annotation.export-pdf` 严格禁止写入 `DataDir` 或 `LibraryDir`（绝不覆盖任何托管 PDF，即便传入 `confirmOverwrite: true`），支持 `requestId` 幂等回执（``），对外置链接源文件确认覆盖时先做备份并在数据库更新失败时回滚还原并上抛错误；无头 Web 模式通过带认证的 `GET /api/v1/attachments/{id}/annotated-pdf` 经 `ResolveAttachmentDownload` + `pdfserve.VerifyAndOpenDownload`（`managed`-only、`os.OpenRoot` 约束与 SHA-256 核验）实时流式下载带标注副本。
   - [`Engine.ImportFile`](../../internal/domain/pdfannot/ops.go) 通过 `FPDF_GetPageBoundingBox` 继承父 `/Pages` 的 `MediaBox`/`CropBox` 并结合 `Rotate`/`PageLabel`，提取 `/QuadPoints` 或 `/Rect`、颜色、`/Contents`（含关联 `/Popup` 回退）、分钟精度 PDF 日期时区以及高亮/下划线覆盖区文本（`FPDFText_GetBoundedText`），输出带 [`AnnotationFingerprint`](../../internal/domain/pdfannot/types.go) 的标注列表；[`DeduplicateImported`](../../internal/domain/pdfannot/types.go) 同时按 `/NM` ↔ `ID` 与几何+评论指纹去重。
   - [`Engine.ExportCopy`](../../internal/domain/pdfannot/export.go) 将库内 `model.Annotation` 逆变换回 PDF 用户空间坐标（零矩形高亮/下划线降级为 `/Text` 便签），写入新标注后经 `FPDF_SaveAsCopy` 输出到临时文件并原子重命名发布，绝不改写源 PDF。WASM 实例设 512 MiB 线性内存上限且在 `go test` 下将编译缓存隔离在 `os.TempDir()`，由 `wire.Container` 延迟初始化并在 `Close()` 中统一回收。

## 重要约束

- `internal/domain/importer` 不再保留旧的 `importer.Service` 或 `wire` 适配器，杜绝导入双路径漂移。
- 未知 `.json` 内容若无有效书目字段，[`ParseBibliography`](../../internal/domain/importer/parse.go) 返回 [`ErrUnsupportedFormat`](../../internal/domain/importer/types.go)。
- Zotero 迁移对 `storage:<filename>` 与 `attachments:<relpath>` 强制执行目录边界检查，拒绝路径穿越；源 `zotero.sqlite` 永不以写模式打开。
- PDF 标注导出拒绝目标路径指向源文件（含符号链接与 `os.SameFile` 检测）。

## 验证命令

```sh
CGO_ENABLED=0 go test -count=1 ./internal/domain/importer ./internal/domain/pdfannot ./internal/platform/sched ./internal/app/ops ./internal/app/wire ./internal/transport/parity ./internal/app/shell
CGO_ENABLED=1 go test -race -count=1 ./internal/domain/importer ./internal/domain/pdfannot ./internal/platform/sched ./internal/app/ops ./internal/app/wire ./internal/transport/parity ./internal/app/shell
```
