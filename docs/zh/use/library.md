# 文献库与导入

导入 PDF、学术标识符、书目文件与 Zotero 文献库，并通过文件夹、标签、智能过滤器和多文献库进行整理。

<img src="../../assets/screenshots/library-dark.png#gh-dark-mode-only" alt="armari 文献库界面">
<img src="../../assets/screenshots/library-light.png#gh-light-mode-only" alt="armari 文献库界面">

## 导入文献

### PDF 文件与文件夹

将 PDF 文件或整个目录拖入主窗口，或按 `Cmd+O`（`Ctrl+O`）选择文件、`Cmd+Shift+O`（`Ctrl+Shift+O`）选择目录。armari 会校验文件头 `%PDF-`（不只看扩展名），计算 SHA-256 哈希以阻止重复导入，并在后台运行本地文本解析。

在默认的受管模式（`managed`）下，PDF 会按文件名模板（默认 `{author}{year}-{title}`）复制到 `<libraryDir>/papers/<shard>/<paper_id>/`。若使用链接模式（`linked`），仅记录原始路径而不复制文件。

命令行示例：

```sh
armari import file --path /path/to/paper.pdf
armari import file --path /path/to/folder --link-mode linked --tags ml,2025
```

若要在入库且 SHA-256 回读校验通过后删除源文件，在 `managed` 模式下可传入 `--move-source`。

### DOI、arXiv ID、PMID 与书目文件

按 `Cmd+I`（`Ctrl+I`）打开导入面板，粘贴 DOI、arXiv ID、PMID 或网址（每行一个），也可以粘贴 BibTeX、RIS、EndNote、CSL-JSON 文本。粘贴到**快速粘贴**（`Cmd+Shift+P`）中的 DOI 或 arXiv ID 也能直接导入。

```sh
armari import identifier --identifier 10.1145/3442188.3445922
armari import identifier --identifier "PMID: 20729678"
armari import bibliography --path refs.bib --preserve-citation-keys
```

支持的文件扩展名包括 `.bib`、`.bibtex`、`.ris`、`.enw`（EndNote）、`.csl.json`、`.json` 和 `.csl`。

BibTeX 条目带有 `file` 字段时（JabRef、Better BibTeX、Zotero、Mendeley 都会写入），armari 会一并添加其中的 PDF。相对路径从 `.bib` 文件所在目录算起。传入 `--link-mode linked` 可让 PDF 留在原位，不复制。

### 从 Zotero 7 迁移

桌面端菜单选择**文件 > 从 Zotero 导入...**（或执行 `armari import zotero`），可直接读取 Zotero 7 的 `zotero.sqlite` 数据库或 Zotero / Paperlib 导出的 CSV：

1. 先以 `--dry-run` 预览导入规模、缺失附件数以及重复处理策略（`skip` 跳过或 `keep_both` 保留两份）。
2. 使用返回的 `--plan-token` 正式写入；过程全程以只读方式访问 `zotero.sqlite`，一并迁移嵌套文件夹、彩色标签、Markdown 化笔记以及 Zotero 7 原生 PDF 批注：

```sh
armari import zotero --path ~/Zotero/zotero.sqlite --dry-run
armari import zotero --path ~/Zotero/zotero.sqlite --plan-token <token> --wait
```

## 元数据补全与字段锁定

当文献库联网模式设为 `identifiers_only` 或 `identifiers_and_title` 时，armari 会自动向上游学术数据源拉取元数据并补全草稿。任何经过人工手动修改的字段都会在 `field_sources` 中锁定为 `"user"`，后续自动刷新绝不会覆盖人工编辑过的内容。

## 整理与去重

- **状态与阅读标记**：每篇文献依次经过 `draft`、`needs_review`（会在“待确认”列表与 macOS Dock 角标中计数）和 `ok`。另可记录阅读状态（`unread`、`reading`、`read`）、0 到 5 星评分及标旗状态。
- **文件夹（collections）**：支持多层嵌套与成环防护，同一篇文献可归入多个文件夹。
- **标签与智能过滤器**：区分手动标签（`source = 'user'`）与自动补全标签（`source = 'auto'`）。智能过滤器可将检索式保存为动态视图（子级筛选器自动与父级筛选条件取交集）。标签名不分大小写，`ML` 与 `ml` 是同一个标签。要合并两个标签，把其中一个改成另一个的名字：编辑对话框会提供**合并标签**，命令行则用 `armari tag update --merge`。
- **查重与合并**：基于规范化 DOI、arXiv ID 或同标题±1 年份识别疑似重复项，可通过 `paper merge` 或合并弹窗将两者的附件、笔记、标签、文件夹和批注无损合二为一。
- **回收站**：删除后的文献默认保留在回收站 30 天，到期或手动彻底清理后才会删除磁盘上的受管 PDF。

### 文献列表快捷键

| 按键 | 操作 |
|---|---|
| `J` / `K` 或 `Down` / `Up` | 下一篇或上一篇 |
| `Shift+J` / `Shift+K` 或 `Shift+Down` / `Shift+Up` | 扩展选择范围 |
| `Cmd+A`（`Ctrl+A`） | 选中全部已加载的文献 |
| `Enter` | 在阅读器中打开 |
| `F` | 标旗或取消标旗 |
| `E` | 编辑元数据 |
| `Delete` 或 `Backspace` | 移入回收站 |

`F` 与 `Delete` 作用于所有选中的文献。

## 多文献库、备份与恢复

使用 `armari library init -L <name>` 创建额外文献库，并在桌面端状态栏或通过 CLI `-L <name>` 参数切换。可通过桌面端切换菜单或 `armari library rename` / `armari library delete` 重命名或删除文献库（参见[命令行参考](../reference/cli.md)）。

使用在线备份打包数据库与受管附件（传入 `--include-linked` 可同时打包链接附件的副本）：

```sh
armari backup /path/to/backup-dir
armari restore /path/to/backup-dir /path/to/new-data-dir
```

备份会自动略过可重建的派生数据（已解析正文 `paper_docs`、全文索引 `paper_fts`/`paper_body_fts`、`paper_embeddings`、图谱表与任务队列）以减小体积；恢复时自动标记索引重建标志，下次启动即重新生成检索索引。
