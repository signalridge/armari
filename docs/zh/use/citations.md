# 引用、CSL 排版与论文卡片

生成稳定的引用键、用内置 CSL 1.0.2 样式格式化参考文献、自动同步文件夹 `.bib` 文件，并提取结构化论文卡片。

## 引用键（Citation keys）

当文献状态达到 `ok` 且尚未设置 `citation_key` 时，armari 会按 `{author}{year}{title}` 模板自动生成引用键（跳过常见英文冠词/虚词，将变音符号与中文拼音转为小写 ASCII，遇到重名自动追加 `a`..`z` 后缀）。分配后的引用键在元数据刷新时保持稳定，除非手动重新生成：

```sh
armari citation regenerate --paper '{"id":"<id>"}'
```

可在**设置 > 存储**（或执行 `armari citation-template set --template "{author}_{year}"`）按文献库自定义引用键模板；模板中的 `_`、`-`、`:` 分隔符会被保留。

## 快速粘贴与书目导出

任意时刻按 `Cmd+Shift+P`（`Ctrl+Shift+P`）唤出**快速粘贴**：

- `Enter` 复制引用键（如 `smith2024attention`）。
- `Cmd+Enter`（`Ctrl+Enter`）复制 BibTeX 条目。
- `Shift+Enter` 复制按当前样式排版后的参考文献条目。

底部的选择框决定 `Enter` 复制引用键的写法：仅引用键、LaTeX 的 `\cite{key}`，或 Pandoc 与 Quarto 的 `[@key]`。

在命令行导出为 `bibtex`、`biblatex`、`ris` 或 `csl-json`：

```sh
armari citation export --collection <id> --recursive --format bibtex > refs.bib
```

草稿状态的文献在导出时会自动获得确定性的临时键，同时不会挤占正式引用键命名空间。

## CSL 1.0.2 格式化

armari 内置基于纯 Go `citeproc-go` 的排版引擎，二进制内直接打包了 4 种常用 CSL 1.0.2 样式与 63 套官方 CSL 区域规则：

| 样式 ID | 名称 |
|---|---|
| `apa` | APA 第 7 版 |
| `gb-t-7714-2015` | GB/T 7714-2015（顺序编码制） |
| `ieee` | IEEE |
| `chicago-author-date` | Chicago（著者-出版年制） |

在按顺序编号的格式下，建议显式传入 `--ids` 固定参考文献顺序：

```sh
armari citation format --ids id1,id2 --style gb-t-7714-2015 --locale zh-CN --mode bibliography
```

### 添加自己的 CSL 样式

可以添加任意 CSL 1.0.2 样式，例如从 [Zotero 样式库](https://www.zotero.org/styles)下载的文件。样式保存在本机，所有文献库都能用。桌面端可在导出对话框中点**添加样式…**，或执行：

```sh
armari citation-style add --path ~/Downloads/nature.csl
armari citation format --ids id1,id2 --style nature
armari citation-style remove --id nature
```

再次添加同一样式会替换旧的一份。只指向父样式的从属样式（dependent style）会被拒绝，请改为添加它的父样式。数据集和软件按各自的 CSL 类型排版。

## 文件夹 `.bib` 自动同步与文稿引用校验

将某个文献库文件夹绑定到本地 `.bib` 文件后，每次文件夹内容变化时 armari 会原子更新该 `.bib` 文件：

```sh
armari collection-bib set --collection-id <id> --target-path /path/to/paper/refs.bib
```

armari 会记录上次写入文件的哈希；若检测到你手动修改过 `.bib` 文件，会自动暂停写入以防覆盖改动。私密文献默认不写入同步 `.bib`，除非显式开启 `--include-private`。

也可对照本地文献库校验 LaTeX（`\cite{key}`、`\cite[p. 42]{key}`）或 Pandoc Markdown（`[@key]`）文稿，提前发现缺失引用键或字段不完整的条目：

```sh
armari citation check --text "$(cat draft.tex)"
```

## 结构化论文卡片（`extraction`）

在**设置 > 解析器与模型**（详见[AI 与解析服务](../configure/services.md)）配置 LLM 后，可从已解析论文正文中提取结构化 `paper_card`（涵盖 `tldr`、`paperType`、`method`、`results`、`code_url` 等字段）。

提取出的每条论断都会与论文正文文本核对，并标注证据可信等级：

- `no_quote`：未在论文正文中定位到引文片段。
- `quote_found`：已在论文正文中核对到引用原话。
- `value_in_quote`：`results` 中的数值、指标与数据集均在引文原话中出现。
- `confirmed`：经人工核验确认。

人工微调（`extraction-edit set|add|remove`）独立存储于机器抽取结果之外，重跑模型抽取或重建派生数据时不会丢失。支持导出跨论文对比表或 Markdown + BibTeX 交接资料包（自动排除私密文献）：

```sh
armari extraction run --paper '{"citationKey":"smith2024attention"}' --wait
armari comparison get --collection <id>
```
