# 快速上手

通过本指南完成首次文献库初始化、PDF 导入、混合检索、阅读批注与引用导出。

## 1. 完成首次初始化

在 macOS 或 Windows 上启动 `armari` 并完成向导设置：

1. 选择**离线（Offline）**（零外发请求）或**仅限标识符（Identifiers only）**（允许按 DOI/arXiv ID 补全元数据）。之后可在**设置 > 网络与隐私**中随时调整。
2. 保留默认附件目录 `~/armari`（避免放在 iCloud Drive 或 OneDrive 同步目录中，防止数据库冲突）。
3. 点击**创建文献库**。

如果在无界面 Linux 或纯终端环境中使用，先初始化默认库并运行自检：

```sh
armari library init
armari doctor
```

## 2. 导入第一篇 PDF

将 PDF 文件拖入 armari 窗口，或按 `Cmd+O`（Windows 为 `Ctrl+O`）从本地磁盘选取文件。

使用命令行导入：

```sh
armari import file --path /path/to/paper.pdf
```

armari 会将 PDF 复制到受管目录（`~/armari/papers/<shard>/<paper_id>/`），核对 SHA-256 校验值，将解析后的正文和目录结构写入 SQLite（`paper_docs`、FTS5 全文索引），并使用内置 `fast` 模型为每篇论文计算一条向量。

<img src="../../assets/screenshots/library-dark.png#gh-dark-mode-only" alt="armari 文献库界面">
<img src="../../assets/screenshots/library-light.png#gh-light-mode-only" alt="armari 文献库界面">

如果当前库处于 `identifiers_only` 或 `identifiers_and_title` 模式，armari 还会从 PDF 中识别 DOI 或 arXiv ID 并自动补全标题、作者、期刊/会议和年份。也可通过**快速粘贴**（`Cmd+Shift+P` / `Ctrl+Shift+P`）或命令行直接按标识符导入：

```sh
armari import identifier --identifier 2401.12345
```

## 3. 检索文献库

在搜索栏输入查询词或按 `Cmd+K`（`Ctrl+K`）打开命令面板。结果按关键词、全文与（可选）语义匹配度以论文为单位排序展示，每条附带最佳匹配章节摘录与页码；命令面板中会在**匹配段落（Matched Passages）**分组下显示这些摘录。

关键词可与结构化过滤条件组合使用：

```text
tag:ml year:>=2023 attention
```

对应的命令行用法：

```sh
armari paper search --query "attention mechanism" --filter "year:>=2022"
armari paper search --query "kv cache quantization" --mode forest
```

在默认 `offline` 模式下，FTS5 关键词索引与本地静态 `fast` 向量模型（`minishlab/potion-multilingual-128M`）均在本机进程内完成计算（模型文件就绪后即可启用混合检索），全程无需调用外部 API。

## 4. 阅读与批注

选中论文按 `Enter`（或点击右侧详情栏的**阅读**）打开内置 PDF 阅读器：

- 选中文本即可添加高亮或下划线，挑选语义颜色并附上批注。
- 使用区域框选工具截取论文中的图表或公式作为图片批注。
- 打开右侧**笔记**面板撰写关联该论文的 Markdown 笔记，输入暂停后自动保存。

<img src="../../assets/screenshots/reader-dark.png#gh-dark-mode-only" alt="armari PDF 阅读器">
<img src="../../assets/screenshots/reader-light.png#gh-light-mode-only" alt="armari PDF 阅读器">

通过命令行将指定 PDF 附件的批注导出为 Markdown：

```sh
armari annotation export --attachment-id <attachment-id>
```

## 5. 导出引用

在任意应用中按下 `Cmd+Shift+P`（`Ctrl+Shift+P`）唤出**快速粘贴**悬浮窗，检索目标文献后：

- 按 `Enter` 复制引用键（例如 `smith2024attention`）。
- 按 `Cmd+Enter`（`Ctrl+Enter`）复制 BibTeX 条目。
- 按 `Shift+Enter` 复制格式化后的参考文献条目。

在终端中使用内置 CSL 1.0.2 样式（`apa`、`gb-t-7714-2015`、`ieee`、`chicago-author-date`）排版或批量导出书目文件：

```sh
armari citation format --all --style gb-t-7714-2015
armari citation export --all --format bibtex > refs.bib
```

## 下一步

- [文献库与导入](../use/library.md)：使用文件夹、标签、智能筛选器与 Zotero 迁移。
- [检索](../use/search.md)：掌握完整查询语法与重排序配置。
- [MCP 集成](../integrate/mcp.md)：让 Claude Code、OpenAI Codex 或 Cursor 直接检索你的文献库。
