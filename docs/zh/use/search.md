# 检索

使用全文关键词检索、本地语义向量检索或两者融合的结果，在标题、作者、摘要、笔记、批注及 PDF 正文中快速定位内容。

<img src="../../assets/screenshots/search-dark.png#gh-dark-mode-only" alt="armari 检索结果">
<img src="../../assets/screenshots/search-light.png#gh-light-mode-only" alt="armari 检索结果">

## 按文献检索与按段落检索

在搜索栏左侧开关或通过命令行子命令切换分组维度：

- **按文献（`paper search`）**：通过倒数排名融合（RRF）合并元数据 FTS5（`paper_fts`）与高分正文段落，按论文聚合展示，每篇附带最多三段高亮上下文。
- **按段落（`passage search`）**：检索切分后的 PDF 正文、摘要、笔记以及批注引文与评论（`chunk_fts` + `embeddings` RRF 融合）。每条结果都携带包含附件 SHA-256、页码与矩形框坐标的 `Locator`，点击即可在阅读器中精准跳转高亮。

```sh
armari paper search --query "retrieval augmented generation" --limit 20
armari passage search --query "kv cache eviction" --max-tokens 2000
```

## 查询语法

搜索框、智能筛选器和 CLI `--filter` / `--query` 共享同一套查询解析器。运算符优先级从高到低为：括号 `(...)`、前缀排除 `-`、大写 `OR`、空格分隔的隐式 `AND`。

| 字段 | 示例 | 说明 |
|---|---|---|
| `tag` | `tag:ml`、`-tag:survey` | 标签名称 |
| `year` | `year:2024`、`year:>=2022` | 支持 `=`、`>`、`>=`、`<`、`<=` |
| `author` | `author:vaswani`、`author:"Y. Bengio"` | 作者姓名子串 |
| `venue` | `venue:neurips` | 期刊/会议全称或简称 |
| `rating` | `rating:>=4` | `0` 到 `5` 星 |
| `is` | `is:unread`、`is:private`、`is:retracted` | `unread`、`reading`、`read`、`flagged`、`private`、`draft`、`needs_review`、`ok`、`retracted`、`concern` |
| `has` | `has:pdf`、`has:note`、`has:doi` | `pdf`、`attachment`、`note`、`notes`、`abstract`、`doi`、`arxiv` |
| `type` | `type:conference` | `article`、`conference`、`preprint`、`book`、`chapter`、`thesis`、`report`、`other` |
| `collection` | `collection:reading-list` | 文件夹名称或 ID |
| `origin` | `origin:mcp` | 导入来源前缀 |
| `sha256` | `sha256:a1b2c3d4` | 附件 SHA-256 前缀（8 至 64 位十六进制） |

组合括号、排除条件与精确短语示例：

```text
(tag:nlp OR tag:llm) year:>=2023 "speculative decoding" -survey
```

注意不要把元数据字段条件与正文关键词放进同一个 `OR` 表达式中（例如 `tag:ml OR attention` 会报语法错误），字段过滤条件应留在外部隐式 `AND` 链中。

## 任意词匹配与中日韩分词

- **任意词匹配**：多词检索默认使用 `AND`。当首页无结果且改写为 `OR` 可命中时，界面会提示一键切换**匹配任意词**（CLI 对应 `--match-any`）。
- **中日韩分词（CJK）**：SQLite FTS5 对标题、笔记、批注与正文中的中文、日文、韩文自动建立一元与二元索引，并结合内置双语专业术语表，将常见中文/英文技术词自动互相扩展以提升跨语言召回率。

## 本地向量与重排序

混合检索取前 200 条关键词候选与前 200 条 int8 向量候选做 RRF 融合。在默认 `services.embedding.provider = "builtin"`（`fast` 档位使用 `minishlab/potion-multilingual-128M`，256 维）配置下，所有建库与检索向量计算全部在本地进程内完成。

<img src="../../assets/diagrams/hybrid-search-dark.svg#gh-dark-mode-only" alt="armari 混合检索流水线：查询解析分流至 FTS5 与 int8 向量检索、RRF 融合、可选重排及段落页码定位">
<img src="../../assets/diagrams/hybrid-search-light.svg#gh-light-mode-only" alt="armari 混合检索流水线：查询解析分流至 FTS5 与 int8 向量检索、RRF 融合、可选重排及段落页码定位">

若语义检索暂不可用（如模型尚未下载，或切换模型后正在后台重建索引），系统会自动回退到关键词检索并显示状态提示（`semanticUnavailable` 或 `indexBuilding`）。

如需进一步提高前列结果准确度，可开启交叉编码器重排序（默认取前 10 条候选，最高 30 条）：支持纯本地 `BAAI/bge-reranker-base` 模型或外部重排序接口（`cohere`、`jina`、`voyage`、`siliconflow`、`rerank-compatible`）。涉及私密（Private）文献的候选会自动跳过外部重排序接口。

## 查找相关论文

根据当前论文正文的平均向量与本地共同引用关系发现库内相似论文：

```sh
armari paper related --paper '{"citationKey":"vaswani2017attention"}' --limit 10
```
