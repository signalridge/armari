# 检索

使用全文关键词检索、本地语义向量检索或两者融合的结果，在标题、作者、摘要、笔记、批注及 PDF 正文中快速定位内容。

<img src="../../assets/screenshots/search-dark.png#gh-dark-mode-only" alt="armari 检索结果">
<img src="../../assets/screenshots/search-light.png#gh-light-mode-only" alt="armari 检索结果">

## 检索排序机制

检索结果始终以论文为单位排序，每篇文献附带最匹配的章节、笔记或批注片段及页码定位。在桌面端，`Cmd+K`（`Ctrl+K`）命令面板会在**匹配段落（Matched Passages）**分组下列出这些片段。

1. **第一阶段（L1 宽召回，每路 Top-200）**：四路并行召回——`meta`（基于 `paper_fts` 检索标题、作者、摘要、期刊会议、标签、笔记与批注）、`body-AND` 与 `body-NEAR`（基于 `paper_body_fts`）以及可选的 `vec`（基于 `paper_embeddings` 的单篇论文向量）。
2. **第二阶段（L2 篇内 BM25 + 加权 RRF）**：对候选论文内部段落打分，并通过加权倒数排名融合汇总各路得分（`meta` `1.0`、`body` `0.5`、`vec` `0.7`、`L2` `1.0`）。

传入 `--mode forest` 可按论文分组返回跨文献的匹配目录子树（最多 30 个节点及祖先路径），也可配合 `outline`、`get-content`、`grep`、`render` 精读单篇论文：

```sh
armari paper search --query "retrieval augmented generation" --limit 20
armari paper search --query "kv cache eviction" --mode forest
armari paper outline --id <paper-id>
armari paper get-content --id <paper-id> --node s0001
armari paper grep --ids <paper-id> --pattern "kv cache"
armari paper render --id <paper-id> --page 3 --out p3.png
```

## 查询语法

搜索框、智能筛选器和 CLI `--filter` / `--query` 共享同一套查询解析器。运算符优先级从高到低为：括号 `(...)`、前缀排除 `-`、大写 `OR`、空格分隔的隐式 `AND`。

| 字段 | 示例 | 说明 |
|---|---|---|
| `tag` | `tag:ml`、`-tag:survey` | 标签名称 |
| `year` | `year:2024`、`year:>=2022` | 支持 `=`、`>`、`>=`、`<`、`<=` |
| `added` | `added:7d`、`added:2026-12`、`added:>=2026-01-01` | 年、月或日，支持 `=`、`>`、`>=`、`<`、`<=`；或截至现在的一段时间（`7d`、`2w`、`3m`、`1y`），不带运算符 |
| `title` | `title:attention` | 标题子串 |
| `author` | `author:vaswani`、`author:"Y. Bengio"` | 作者姓名子串 |
| `venue` | `venue:neurips` | 期刊/会议全称或简称 |
| `key` | `key:vaswani2017attention` | 引用键精确匹配，不分大小写，可带 `@` |
| `rating` | `rating:>=4` | `0` 到 `5` 星 |
| `is` | `is:unread`、`is:private`、`is:retracted` | `unread`、`reading`、`read`、`flagged`、`private`、`draft`、`needs_review`、`ok`、`retracted`、`concern`、`unfiled`（不在任何文件夹中） |
| `has` | `has:pdf`、`has:note`、`has:doi` | `pdf`、`attachment`、`note`、`notes`、`abstract`、`doi`、`arxiv`、`annotation`、`tag` |
| `type` | `type:conference` | `article`、`conference`、`preprint`、`book`、`chapter`、`thesis`、`report`、`other` |
| `collection` | `collection:reading-list` | 文件夹名称或 ID |
| `origin` | `origin:mcp` | 导入来源前缀 |
| `sha256` | `sha256:a1b2c3d4` | 附件 SHA-256 前缀（8 至 64 位十六进制） |

组合括号、排除条件与精确短语示例：

```text
(tag:nlp OR tag:llm) year:>=2023 "speculative decoding" -survey
```

任何条件前加 `-` 即取反：`-added:7d` 查找一周以前添加的文献，`-has:tag` 查找没有标签的文献。

注意不要把元数据字段条件与正文关键词放进同一个 `OR` 表达式中（例如 `tag:ml OR attention` 会报语法错误），字段过滤条件应留在外部隐式 `AND` 链中。

## 任意词匹配与中日韩分词

- **任意词匹配**：多词检索默认使用 `AND`。当首页无结果且改写为 `OR` 可命中时，界面会提示一键切换**匹配任意词**（CLI 对应 `--match-any`）。
- **中日韩分词（CJK）**：SQLite FTS5 对标题、笔记、批注与论文正文中的中文、日文、韩文自动建立一元与二元索引，并结合内置双语专业术语表，将常见中文/英文技术词自动互相扩展以提升跨语言召回率。

## 本地向量与重排序

混合检索将词法路（`paper_fts` 与 `paper_body_fts`，各取前 200）、论文级 int8 语义向量（`paper_embeddings`，前 200）以及篇内 BM25 通过加权 RRF 融合排序。在默认 `services.embedding.provider = "builtin"`（`fast` 档位使用 `minishlab/potion-multilingual-128M`，256 维）配置下，所有建库与检索向量计算全部在本地进程内完成。

<img src="../../assets/diagrams/hybrid-search-dark.svg#gh-dark-mode-only" alt="armari 论文级混合检索流水线：L1 元数据、正文与论文向量路经篇内 BM25 与加权 RRF 融合、可选重排，输出排序论文或目录子林">
<img src="../../assets/diagrams/hybrid-search-light.svg#gh-light-mode-only" alt="armari 论文级混合检索流水线：L1 元数据、正文与论文向量路经篇内 BM25 与加权 RRF 融合、可选重排，输出排序论文或目录子林">

若语义检索暂不可用（如模型尚未下载，或切换模型后正在后台重建索引），系统会自动回退到关键词检索并显示状态提示（`semanticUnavailable` 或 `indexBuilding`）。

如需为指定文献库关闭语义索引（同时不再显示 `semanticUnavailable` 提示）：

```sh
armari library-setting set --key indexing.semantic_enabled --value false
```

如需进一步提高前列结果准确度，可开启交叉编码器重排序（默认取前 10 条候选，最高 30 条）：支持纯本地 `BAAI/bge-reranker-base` 模型或外部重排序接口（`cohere`、`jina`、`voyage`、`siliconflow`、`rerank-compatible`）。涉及私密（Private）文献的候选会自动跳过外部重排序接口。

## 离线重建索引

针对大型文献库或版本升级后，可先停止守护进程，再使用离线多线程并行重建全文与论文向量索引：

```sh
armari daemon stop
armari index rebuild --offline --workers 4
```

常用附加参数包括 `--drop-derived`、`--retry-failed`、`--exclude-venue` 与 `--semantic=false`。

## 查找相关论文

根据当前论文的单个论文级向量（由标题、摘要与一级章节标题计算）以及本地引用关系，在库内查找相似文献：

```sh
armari paper related --paper '{"citationKey":"vaswani2017attention"}' --limit 10
```
