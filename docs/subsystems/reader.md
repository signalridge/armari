# 子系统：PDF 协议、系统回退字体与阅读器（R3b）

> 代码位置：[`src/features/reader/engine/`](../../src/features/reader/engine/index.ts)、[`src/features/reader/view/`](../../src/features/reader/view/ReaderView.ts)、[`src/features/reader/view/mount.ts`](../../src/features/reader/view/mount.ts)、[`src/features/reader/view/ReaderMountView.ts`](../../src/features/reader/view/ReaderMountView.ts)、[`internal/platform/sysfonts/`](../../internal/platform/sysfonts/sysfonts.go)、[`internal/app/pdfserve/`](../../internal/app/pdfserve/pdfserve.go)、[`internal/app/shell/pdfproto.go`](../../internal/app/shell/pdfproto.go)、[`internal/transport/httpapi/server.go`](../../internal/transport/httpapi/server.go)。

> 目录：`src/features/reader/{engine,view,dev}`（引擎、界面、仅开发用的 `dev/dev.ts`）。`reader-dev.html` 默认不是 Vite 构建入口，只由 `bun run dev:web` 的开发服务器提供；打包应用的内存验收（`ARMARI_V1=1`）需用 `ARMARI_READER_DEV=1 bun run build` 构建才会嵌入该页面。`src/arch.test.ts` 检查默认配置（未设置该变量）不含它。

## 1. 职责和边界

- **按范围服务与传输 PDF**：
  - 共享核心 [`internal/app/pdfserve/Handler`](../../internal/app/pdfserve/pdfserve.go) 对注册附件校验路径（`managed` 模式下经 `filepath.EvalSymlinks` 限制在文件库根目录内）、Content-Type 与 `%PDF-` 魔数，并按 `Range` 返回 `206 Partial Content`（不提供 HTML 或脚本，设置 `X-Content-Type-Options: nosniff`）。
  - 桌面端由 [`internal/app/shell/pdfproto.go`](../../internal/app/shell/pdfproto.go) 挂载在 `armari-pdf: / localhost/<attachment_id>`；无头 HTTP API 由 [`internal/transport/serve/run.go`](../../internal/transport/serve/run.go) / [`internal/app/resident/attachments.go`](../../internal/app/resident/attachments.go) 将 [`resident.Host`](../../internal/app/resident/host.go) 注入 [`httpapi.Config.PDFResolver`](../../internal/transport/httpapi/server.go) 与 [`httpapi.Config.DownloadResolver`](../../internal/transport/httpapi/server.go)，分别挂载在 `GET/HEAD /api/v1/attachments/{id}/pdf` 与 `GET/HEAD /api/v1/attachments/{id}/download`（带作用域 `ScopeContent` 与 `private`/授权校验，后者由 [`download.go`](../../internal/app/pdfserve/download.go) 执行本地 SHA-256 核验并以 `Content-Disposition: attachment` 输出）。
  - 前端 [`ArmariRangeTransport`](../../src/features/reader/engine/transport.ts) 只负责按 256 KiB（`READER_RANGE_CHUNK_SIZE`）发送 HTTP `Range` 请求、校验 206 `Content-Range` 与响应体长度，并透传 `getOpClientAuthHeaders()`（主线程不保留块缓存）。
- **EmbedPDF WASM 引擎与按需分块加载（[`src/features/reader/engine/`](../../src/features/reader/engine/index.ts)）**：
  - 使用 [`@embedpdf/pdfium`](../../package.json)（`2.15.1`）在单线程模块 Web Worker（[`embedpdf-worker.ts`](../../src/features/reader/engine/embedpdf-worker.ts) + [`embedpdf-core.ts`](../../src/features/reader/engine/embedpdf-core.ts)）中运行 PDFium WASM。
  - 主线程编译并缓存 `WebAssembly.Module`（[`embedpdf.ts`](../../src/features/reader/engine/embedpdf.ts) `getCompiledWasmModule`），从本机同源 `getEmbedPDFWasmUrl()` 与 Vite Worker 入口加载（严禁外网 CDN URL）；最后一个文档关闭时调用 `worker.terminate()` 释放 Worker 及其 WASM 线性内存。
  - 通过 PDFium `FPDFAvail_Create` / `FPDFAvail_IsDocAvail` / `FPDFAvail_GetDocument` / `FPDFAvail_IsPageAvail` 与自定义 `FPDF_FILEACCESS` / `FX_FILEAVAIL` 实现按需分块读取，`IsDataAvail` 会记录缺失区间供外层重试循环（`getOutline` 与 `getPageLabels` 均带缺失重试）；每文档异步操作通过 `enqueueDocOp` 串行化。
  - **加载与内存语义**：
    - Worker 维持 **4 MiB** LRU 块缓存（`MAX_WORKER_CACHED_BYTES`，固定头尾块）；无论是已线形化（Linearized）还是有效交叉引用表的非线形化 PDF，顺序翻页与跨页大跳转均只按需拉取 PDFium 实际经 `m_GetBlock` 读取的字节范围。
    - `ensurePageAvailable` 会忽略 PDFium 在非线形化文档上发出的整文件或超缓存窗口提示（`[0, totalBytes]` 或 `> MAX_WORKER_CACHED_BYTES`），不再因此开启 `bypassCacheCap` 拉取整文件；后续 `withPage` / `getPageDimensions` / `getOutline` / `getPageLabels` 在操作期间通过 `withPinnedOp` 临时固定当前页所需分块（单页硬上限 `MAX_SINGLE_OP_CACHED_BYTES = 64 MiB`，避免单页大图超过 4 MiB 时自驱逐抖动），操作结束立即 `pruneChunks` 回到 4 MiB 静息上限，并在空响应或重复缺失区间时立即报错终止重试。
    - 仅对**损坏交叉引用表（broken xref）**并触发 `FPDF_LoadCustomDocument` 整文件恢复的文档，才在文档打开期间保留 `bypassCacheCap = true` 全文件缓存，保证多页超过 4 MiB 时后续翻页与大纲解析不丢块或重新下载；一旦 `IsDocAvail` 确认结构不可增量加载则直接进入 `FPDF_LoadCustomDocument`，不再空转 32 次 `FPDFAvail_GetDocument` 重试。文档关闭且无其他打开文档时终止 Worker 释放所有缓存与 WASM 堆。
  - 渲染启用 `FPDF_ANNOT | FPDF_REVERSE_BYTE_ORDER`，约束画布像素预算（`MAX_PAGE_CANVAS_PIXELS = 16_000_000`、`MAX_RASTER_DPR = 2`），提供 LRU 离屏位图缓存（上限 18 页 / 56M 像素；缩略图使用 `bypassBitmapCache: true` 不驱逐正文缓存）、按需惰性文本层（[`renderTextLayerInto`](../../src/features/reader/engine/embedpdf.ts)）以及从主线程按页调用 `searchPage` 可中止（`AbortSignal` / `onProgress`）的全文搜索。
- **OS 系统 CJK 回退字体（[`internal/platform/sysfonts`](../../internal/platform/sysfonts/sysfonts.go)）**：
  - 扫描操作系统字体目录并经 `golang.org/x/text/unicode/norm` 将文件名与候选词统一做 Unicode **NFC** 规范化（避免 macOS APFS NFD 文件名导致日文 `shiftjis` 误退回 `Hiragino Sans GB`），对相同真实路径只分配唯一 SHA-256 `font-<hex>` ID 与 URL；验证 `OTTO`/`ttcf`/`true`/`0x00010000` 魔数后经 `armari-font: / localhost/*` 或 `/api/v1/fonts/*`（HTTP 携带 op client 鉴权头）返回。
  - Worker 内 `FallbackFontBridge` 仅对 CJK 字符集（`gb2312`/`big5`/`shiftjis`/`hangeul`）启用字体回退并用精确日文字体规则避免非 CJK Gothic（如 `Century Gothic`）误触发；按文档重置并在缺失实际请求的 CJK 字符集时上报 `available: false` 与 `missingCharsets`。
- **UI v2 纯 TypeScript + `lit-html` 阅读器与 R3a 壳层集成（[`src/features/reader/view/`](../../src/features/reader/view/ReaderView.ts)、[`src/features/reader/view/mount.ts`](../../src/features/reader/view/mount.ts)）**：
  - [`ReaderMountView.ts`](../../src/features/reader/view/ReaderMountView.ts) 静态导入 [`renderReaderView`](../../src/features/reader/view/mount.ts)；退出阅读器触发 `ref(undefined)` 时退订 store、销毁调度器与全局快捷键（`disposeReaderShortcuts`）、冲刷未保存笔记草稿、递增 `targetResolveSeq` 取消尚未完成的 `paper.get` 并调用 `closeActiveViewer()`。
  - 连续滚动与位图虚拟化（[`ReaderViewport.ts`](../../src/features/reader/view/ReaderViewport.ts) 与 [`ThumbnailStrip.ts`](../../src/features/reader/view/ThumbnailStrip.ts) 保留页容器以维持滚动定位，按视口 `IntersectionObserver` 对可见页及相邻页虚拟化渲染位图与惰性文本层，并按页缓存模板与节流搜索进度；在 `lit-html` `ref()` 晚于子列表提交时经 `queueMicrotask` 延迟绑定视口/缩略图观察器、通过 `inFlightBitmapKey` 去重避免重绘自取消正在进行的页面渲染、预按页分组批注与搜索高亮、以首页真实宽高为未渲染页尺寸基准、`rangeStatsStore` 独立更新底部状态栏、`createAnnotation` 指针失败与渲染错误捕获至 `actionError` 横幅）。
  - 使用「暗勃艮第（Archival Burgundy）」UI v2 tokens（`--accent: #6E1F36 / #F2B4C4`、`--bg-selected` / `--bg-selected-strong` 两级选中态、危险态配 `circle-x` 图标、暗色主题默认原白纸面与一键切换暖暗纸面）；`exportAnnotationsMarkdown` 直接调用后端 `annotation.export` op。
- **坐标与定位跳转**：[`embedpdf-core.ts`](../../src/features/reader/engine/embedpdf-core.ts) 经 `FPDF_PageToDevice` 提取页面旋转+CropBox 规范化坐标；[`resolveLocator`](../../src/features/reader/engine/locator.ts) 仅在附件 `sha256` 已知且一致时判 `"exact"`，否则按 `quote` 就近重定位或降级提示。路由与 `armari: / open` 深链接透传完整 `Locator`（`attachment_id`、`rects`、`quote`、`page_label`、`sha256`）至 `openReaderTarget`。
- **区域截图批注（`type="image"`，[`regionCapture.ts`](../../src/features/reader/view/regionCapture.ts)）**：框选工具提交时从已渲染页画布裁剪 PNG（或列表/弹窗打开时通过 `viewer.renderPageInto` 离屏按需补全）缓存在 `annotationsStore.imagePreviews`，支持侧栏/弹窗缩略图预览、PNG 复制/下载以及在 Markdown 导出弹窗勾选内嵌截图输出。
- **安全边界**：笔记与 Markdown 导出预览经 [`renderSafeMarkdown`](../../src/features/reader/engine/markdown.ts) 转义原始 HTML，禁用脚本与外链图片。

## 2. 数据的唯一来源

| 数据 | 唯一来源 | 说明 |
|---|---|---|
| PDF 字节流 | [`internal/app/pdfserve`](../../internal/app/pdfserve/pdfserve.go) | 通过 `armari-pdf: / localhost/<id>` 或 `/api/v1/attachments/{id}/pdf` Range 返回 |
| OS 回退字体 | [`internal/platform/sysfonts`](../../internal/platform/sysfonts/sysfonts.go) | 通过 `armari-font: / localhost/` 或 `/api/v1/fonts/` 只读服务系统字体 |
| 标注、导出模板与笔记 | SQLite（经 `annotation.*`、`annotation-template.*`、`note.*` ops） | [`annotationsClient.ts`](../../src/features/reader/view/annotationsClient.ts) 调用生成 `OpClient` |
| 阅读位置与纸张表面模式 | 浏览器 `localStorage` | `armari.reader.positions.v1` 与 `armari.reader.paperSurface.v1` |
| 查找、缩放、标签页会话 | [`readerState.ts`](../../src/features/reader/view/readerState.ts) | 仅前端会话态，`openSeq` / `targetResolveSeq` / `AbortController` 防并发竞争 |

## 3. 主要运行路径

1. **挂载与打开文档**：`ReaderMountView` 调用 `renderReaderView(props)` → `openReaderTarget(...)` 调用 `paper.get` 获取目标附件详情及 `sha256` → `openDocument(...)` 递增 `openSeq`、创建 `AbortController` 并调用 `openPDF(null, url, { renderMode: "managed", ... })`。
2. **WASM 启动与按需读取**：`openEmbedPDF` 从同源 `getEmbedPDFWasmUrl()` 加载并用 `WebAssembly.compile` 缓存 WASM 模块；在 Worker 内用 `ArmariRangeTransport` 初始 256 KiB 分块创建 `EmbedPDFSession`，顺序、线形化及有效非线形化跨页跳转均在有界 4 MiB LRU 缓存内按需拉取所需分块；损坏 xref 恢复路径、以及 PDFium 通过 `FX_FILEAVAIL`/`IsDocAvail` 要求整个文件（如乱序 PDF 1.5）的路径，在文档打开期间保留全文件缓存（`bypassCacheCap`）。
3. **非内嵌字体解析与渲染**：Worker 调用 `renderPage` → `FallbackFontBridge` 从 Go `armari-font: / ` manifest 解析缺失字符集字体；发现所需系统字体时按需 fetch 后同步重开文档渲染位图，并将字体状态上报至 `ReaderView` 状态横幅。
4. **虚拟滚动与标注交互**：[`ReaderViewport.ts`](../../src/features/reader/view/ReaderViewport.ts) 在子节点提交后通过 `IntersectionObserver` 渲染 `visible ± 1` 位图与惰性文本层，支持选区/划线/便签/框选标注与 `expectedRevision` 乐观锁更新/删除；[`NotesEditor.ts`](../../src/features/reader/view/NotesEditor.ts) 维持 220ms 防抖自动保存与失败草稿保留；“新建笔记”进入显式的 composing 状态（不会被同步逻辑重新选中第一条笔记），保存标签按 `noteSaveStatus` 显示；删除笔记先弹出与资料库笔记删除相同的确认对话框（`requestDeleteReaderNoteConfirm`，笔记没有回收站）。

## 4. 状态转换与重要约束

- **内存与 Worker 生命周期**：主线程不保留块缓存；Worker 对顺序/线形化与有效非线形化 PDF 均维持有界 **4 MiB** LRU 块缓存（头尾索引块锁定），仅在**损坏 xref 整文件恢复**路径下于当前文档打开期间保留全文件缓存；单文档打开期间 WASM 堆随访问页面字节数增长，最后一篇文档关闭时 `worker.terminate()` 释放 Worker 缓存与 WASM 堆。
- **WASM trap 恢复**：PDFium 一旦报告整文件可用，其 `CPDF_ReadValidator` 不再重新检查可用性，之后若某块被 LRU 淘汰则 `m_GetBlock` 失败并触发 WASM `unreachable` trap；因此 `FX_FILEAVAIL`/`IsDocAvail` 要求整文件时必须禁用淘汰（[`embedpdf-docentry.ts`](../../src/features/reader/engine/embedpdf-docentry.ts) 的 `requireWholeFileResident`）。**内存上界**：此类文档在打开期间整份留在 Worker 内存（外加 PDFium 自身副本），`isDataAvail` 路径上限为已缓存部分，`IsDocAvail` 路径对任意大小文件都会全量拉取（与损坏 xref 恢复路径一致），例如 300 MB 扫描件会占用约 300 MB。trap 发生后 Worker 置 `poisoned` 并对后续请求回复 `fatal`；主线程（`embedpdf.ts`）终止并重建 Worker、拒绝所有在途请求（`WorkerCrashedError`），各 viewer 在下一次调用时用保存的打开参数重新 `open` 文档（`callDoc`），多页并发共享一次恢复；连续崩溃超过 `MAX_CONSECUTIVE_WORKER_CRASHES`（指数退避）后抛出分类错误，`reportRenderError` 把带 `code === "worker-crashed"` 的错误归为横幅类型 `crash`（其余渲染错误为 `render`，标注保存错误为 `annotation`），`crash` 横幅显示本地化的 `readerRendererCrashed` 并与 `render` 一样提供 Retry（`retryAfterCrash` 重置崩溃额度；仅当存活的 Worker 尚未持有该文档时才重新 `open`，已打开则不重发；失败才重载标签）；崩溃额度只在成功渲染后恢复。`needRange` 回复只发给发起请求的 Worker，Worker 被替换后丢弃迟到的回复。`freeDocEntry` 幂等，打开期间关闭文档不会重复释放；未完成打开的文档对 `requireDoc` 不可见。
- **翻页同步**：lit-html 不会在同一 `<main>` 重新渲染时再次调用 `ref()`，因此 `renderReaderViewport` / `renderThumbnailStrip` 每次渲染后通过微任务重新同步控制器（缩略图仅 observe 新增卡片），`goToPage` 递增的 `scrollToPageSeq` 才能滚动视口。程序化跳转记录 `pendingTargetPage`：到达目标页、`scrollend` 、跳转未移动视口、1 秒定时器兜底（无 `scrollend` 的 WebKit 上，拖动滚动条不会触发 wheel/pointer/keydown，只能靠该定时器释放）或用户输入（wheel/pointer/touch/keydown）前，滚动派生的页码更新被忽略，布局漂移时自动重新对齐。fit-width 自动适配只在挂载/文档变化或视口宽度变化（`ResizeObserver`）时运行，换页绝不触发。
- **渲染错误标签**：页面渲染失败走 `reportRenderError`（`actionErrorKind: "render"`，文案 `readerPageRenderFailed`，带 Retry），仅标注保存失败使用 `readerAnnotationSaveFailed`。
- **并发切页与关闭安全**：`targetResolveSeq`、`openSeq` + `AbortController` 在每次切换标签、离开阅读器或打开新文档前取消未完成请求并关闭过期 viewer；失败删除笔记后保留未保存草稿与错误提示直至后端成功。
- **阅读器 chrome 视觉约定**：工具栏从左到右为 返回（带文字 ghost）| 侧栏开关 + 页码步进器（带边框的整体，与返回键明确区分）| 缩放组 | 工具与语义色 …… 右侧为 纸面/搜索/导出 | 笔记面板开关（前置分隔线）；侧栏页签的批注筛选是药丸形 `button`（选中态来自共享的 `.is-selected`）；批注卡片头依次为 色点、类型、语义色、线型图示、页码；缩略图与大纲选中项使用 `--bg-selected` + 强调色（缩略图页码标签与大纲页码同色）；无批注时不显示计数行。`ui-lint` 增加 `reader-thumbnails`、`reader-annotations` 两个状态覆盖侧栏页签。该轮不涉及渲染/导航逻辑。
- **焦点与无障碍**：[`overlay.ts`](../../src/ui/overlay.ts)（`modalOverlayLifecycle` / `pushPopoverOverlay`）与 [`dialog.ts`](../../src/ui/dialog.ts) 维护统一 LIFO 栈式弹窗/浮层 `Escape` 关闭（只关最顶层）、Tab 焦点圈与焦点归还；[`ReaderView.ts`](../../src/features/reader/view/ReaderView.ts) 按层处理 `Escape`（搜索条 → 非选择工具 → 窄屏浮层侧栏 → 关闭阅读器返回文献库）。

## 5. 失败时的行为

- **非内嵌字体缺失**：`fontStatus.available === false` 时顶部渲染 `.reader-banner.is-warning`，明确列出缺失脚本字符集并允许关闭提示，不崩溃。
- **Range / 解析 / 写操作错误**：`loadError`（`.reader-empty-state`）与 `actionError`（`.reader-banner.is-danger`）以及笔记保存错误均附带 `circle-x`（`✕`）图标与错误原因，不吞掉错误且保留本地草稿。
- **Locator 失配**：`resolveLocator` 在 `[pageIndex, ±1..±3]` 检索 `quote`；找回则高亮重定位矩形并提示，未找回则跳至截断页码并展示 `readerLocatorMoved` 横幅。

## 6. 验证命令

```sh
bun run typecheck
bun test src/features/reader
CGO_ENABLED=0 go test -v ./internal/platform/sysfonts ./internal/app/pdfserve ./internal/app/shell ./internal/transport/httpapi
make check
make race
```

## 实时刷新

`refreshReaderOnPaperEvent`（[`readerState.ts`](../../src/features/reader/view/readerState.ts)）由 `main.ts` 在收到 `paper` 域事件时调用：当前阅读标签的论文被事件点名（或事件不带 ID）时重新读取该论文的笔记和附件批注，因此 CLI 或其他窗口新增的笔记无需重开阅读器。未保存的草稿存在单独的 store 里，不会被覆盖。
