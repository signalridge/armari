# PDF 阅读器与批注

在 armari 内置阅读器中分片加载 PDF、使用系统 CJK 回退字体渲染、记录文本与区域批注，并随时撰写关联 Markdown 笔记。

<img src="../../assets/screenshots/reader-dark.png#gh-dark-mode-only" alt="armari PDF 阅读器">
<img src="../../assets/screenshots/reader-light.png#gh-light-mode-only" alt="armari PDF 阅读器">

## 阅读器工作原理

内置阅读器将编译为 WebAssembly 的 PDFium 运行在独立的 Web Worker（`@embedpdf/pdfium`）中：

- **分片流式加载**：PDF 内容按 256 KiB HTTP `Range` 请求分块读取，Worker 内维护 4 MiB LRU 缓存（若遇损坏的交叉引用表则临时整文件加载）。关闭标签页即销毁 Worker 并释放内存。
- **系统 CJK 回退字体**：遇到未内嵌 `gb2312`、`big5`、`shiftjis` 或 `hangeul` 字符集的 PDF 时，armari 自动匹配系统字体目录，通过本地 `armari-font://` 或 `/api/v1/fonts/*` 提供回退字体；若当前系统缺少相应字库，顶部横幅会给出明确提示。
- **纸张配色**：在深色外观下，可通过工具栏按钮在传统白底与护眼暗色纸面间切换。阅读进度与纸面偏好按附件保存在本地存储中。

## 创建与管理批注

从顶部工具栏选择工具或直接在正文划词：

- **高亮、下划线与便签**：划选文本或在任意位置落点添加便签，选择语义配色并填写批注内容。批注实时写入 SQLite，其引文与批注内容会随文献一同建立索引，检索时可直接命中并展示对应批注片段。
- **区域框选（`image`）**：框选论文中的图表或公式保存为 PNG 局部截图。截图显示在右侧批注栏中，支持复制、下载及随 Markdown 一同导出。
- **侧栏视图**：可在缩略图、文档大纲与按颜色/类型筛选的批注列表间切换。
- **带引用复制**：划选文本后，或在批注弹窗中，可以把摘录连同引用键和页码一起复制，例如 `“…” [@smith2024attention, p. 5]`。若快速粘贴设为 LaTeX 格式，则写成 `\cite[p.~5]{…}`。

## 链接与跳转

PDF 内的链接可以点击。引文、图表和章节链接会跳到目标位置；按 `Cmd+[`（`Alt+Left`）后退、`Cmd+]`（`Alt+Right`）前进，也可以用工具栏上的箭头。网页链接会先显示地址，确认后才在浏览器中打开。

## 互通标准 PDF 内嵌批注

通过阅读器菜单或命令行，可将批注以标准 PDF `/Annot` 对象（`/Highlight`、`/Underline`、`/Squiggly`、`/Text`、`/FreeText`、`/Square`）与外部阅读器交换：

```sh
armari annotation import-pdf --attachment-id <id>
armari annotation export-pdf --attachment-id <id> --dest-path /path/to/annotated.pdf
```

`annotation export-pdf` 始终写出到新文件路径，绝不会原地修改文献库目录中的受管 PDF。在无头 Web UI 中，可通过 `/api/v1/attachments/{id}/annotated-pdf` 下载带批注的副本。

## 导出 Markdown 批注

将指定附件的所有批注导出为 Markdown（支持嵌入区域截图）：

```sh
armari annotation export --attachment-id <id>
```

可通过批注模板命令（`armari annotation-template get` / `set`）自定义导出格式。

## 笔记编辑器

在阅读器旁打开**笔记**面板编写 Markdown 笔记，停止输入约 220 ms 后自动保存；若保存出错，本地未保存草稿会继续保留并弹出错误提示，避免丢失内容。如需将已有的 Markdown 附件转为论文笔记，可执行 `armari note from-attachment`。

通过 CLI 或 MCP 创建或修改的笔记会在已打开的阅读器窗口中实时刷新显示。
