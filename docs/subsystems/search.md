# 检索子系统（`internal/domain/search`）

## 职责和边界

`internal/domain/search` 负责论文级混合检索与 RIT-RAG 子林检索（`SearchPapers`，支持 `mode="papers" | "forest"` 与多子查询 `searches[]`）、目录结构读取（`Outline`）、正文/章节/页码/表格按需精读（`GetContent`）、跨论文确定性正则与字面检索（`Grep`）以及库内相似论文查找（`FindRelated`）。

边界：
- **输入**：查询字符串（查询语法）或多子查询数组 `Searches`（至多 4 路 `lex`/`vec`）、可选附加过滤条件、可选论文 ID 集合、`mode` / `limit` / `offset` / `maxTokens` / `known` 哈希列表、`ExcludePrivate` 标志。
- **输出**：包内 [types.go](../../internal/domain/search/types.go) 定义的 `PaperSearchResult`（`PaperHit` / `ForestPaper` / `Snippet`）、`OutlineResult`、`ContentResult`、`GrepResult`、`RelatedPaper` 和降级状态（`SemanticAvailable`、`DegradedReason`）。
- **依赖**：通过 `database/sql` 读取主库与专用正文只读连接池 `BodyReadDB`；通过 `internal/domain/library/query` 解析与编译过滤条件；通过 `internal/domain/ftsindex` 构造 FTS5 `MATCH` / `NEAR` / `OR` 表达式；通过 `internal/domain/paperdoc` 与 `internal/domain/docjson` 解压 `text_z`/`layout_z` 与解析 `outline_json`；通过 `embed.Embedder` 和 `vindex.VectorIndex` 执行论文级语义检索；通过小接口 `FileRefResolver` 委托附件绝对路径解析（缺省使用 `DirFileRefResolver`）。
- **不负责**：写入索引（由 `internal/domain/paperdoc`、`internal/domain/ftsindex`、`internal/domain/vindex` 与流水线维护）、附件文件落盘与状态巡检（`internal/domain/files`）、PDF 页渲染（由 `internal/domain/pdftext` 与 `ops/render.go` 负责）、传输层封装（`internal/transport/{mcp,httpapi,cli,desktop}`）。

## 数据的唯一来源

- 条目与附件元数据：`papers`、`creators`、`paper_creators`、`attachments`、`notes`、`annotations`、`refs`。
- 派生正文与索引（一附件一行，`migrations/0002_paper_index.sql`）：
  - `paper_docs`：按附件保存解析状态、目录树 `outline_json`、zstd 压缩正文 `text_z`（块间以 `\n` 分隔）及分离存储的版面坐标 `layout_z`。
  - `paper_fts`：论文元数据 FTS5（标题、作者、摘要、期刊会议、标签、笔记与批注）。
  - `paper_body_fts`：正文 FTS5（`headings` + `body`，无内容表 + `AFTER DELETE` 触发器级联清理；按 `\n` 块边界独立分词避免跨块 CJK 假二元组）。
  - `paper_embeddings`：论文级可选向量（一篇一向量，输入为标题 + 摘要 + 一级章节标题），内存由 `vindex.Flat` 按需加载。

## 主要运行路径

1. **查询解析与过滤拆分**（[query.go](../../internal/domain/search/query.go)）：
   - 调用 `query.Parse` 与 `query.Split` 分离 `Filter` 和 `Text`。
   - 仅当存在显式过滤条件或 `paperIDs` 范围时才物化候选集合；无过滤时走 `AllPapers` 流式路径，在 SQL 与向量过采样中直接强制执行 `papers.deleted_at IS NULL` 和 `ExcludePrivate`（`papers.private = 0`），不会被查询中的 `is:private` 绕过。
   - 若显式传入空切片 `paperIDs`（`paperIDs != nil && len(paperIDs) == 0`），立即返回空结果；仅含过滤条件时（`Text.Empty()`），按 `added_at DESC, id ASC` 分页返回，不产生摘录。

2. **L1 四路并行宽召回 + L2 并行篇内打分 + 加权 RRF 融合**（[fts.go](../../internal/domain/search/fts.go)、[l2.go](../../internal/domain/search/l2.go)、[fusion.go](../../internal/domain/search/fusion.go)、[searcher.go](../../internal/domain/search/searcher.go)）：
   - **L1 召回**（四路并行，每路取 Top-200）：
     - `meta`：精确/前缀标识符查询（`citation_key` / `doi` / `arxiv_id`，精确命中直接置顶）+ 加权 `paper_fts`（`bm25(8,4,5,2,3,3)`）。
     - `body-AND`：在 `BodyReadDB` 上查询 `paper_body_fts`，始终通过 `MATERIALIZED` CTE 与 `paper_docs`、`papers` 连接过滤软删除和私密论文（内层过采样翻倍 + 有界回退）。
     - `body-NEAR`：正向词数 ≥ 2 时在 `BodyReadDB` 并行执行 `NEAR(..., 150)`；与 `body-AND` 通过 `mergeBodyRankHits` 按最佳名次合并为单一 `body` 路，避免双计整篇正文先验。
     - `vec`：当 `indexing.semantic_enabled` 启用且存在可用 `Embedder` 时，对 `paper_embeddings`（`vindex.Flat`）做内存精确内积检索，按可见性过采样过滤。
   - **L2 并行篇内打分**（[l2.go](../../internal/domain/search/l2.go)）：
     - 对 L1 合并候选池（单查询约 400 篇；多子查询按初步 L1 RRF 截断至 Top-400）以 8 goroutine 并行仅解压 `text_z`（不读 `layout_z`），按 `\n` 块计算候选池级 BM25（`k1=1.2, b=0.75`，跳过 `References` 字节区间、对真实章节标题应用 `0.5` 折扣、短语匹配加权，并为全部候选计算标题 `1.5×` 与摘要伪块），取 `P(p) = max_b s(b)`。
     - 同一套打分器亦用于扫描展示页内论文的笔记与批注，以 `kind="note" | "annotation"` 返回精确摘录与批注定位。
   - **四路加权 RRF 融合**：
     - `score(p) = Σ_l w_l / (60 + rank_l(p))`，权重为 `meta=1.0`、`body=0.5`、`vec=0.7`、`L2=1.0`（无人工头部加分）。
     - 当 `DisableKeyword=true` 或全部 L1 关键词路（`meta`/`body-AND`/`body-NEAR`）均零命中时，L2 仅保留文本用于摘录提取而不参与 RRF 排序，避免纯语义查询被随机单字/停用词命中盖过。
   - **可选交叉编码器精排**（[searcher.go](../../internal/domain/search/searcher.go)）：
     - 当配置 `Reranker` 且存在语义文本与多条非置顶候选时，截取前 `k` 篇（默认 10、硬上限 30）的标题 + ±1 行上下文窗口（按 rune 安全截断）送交 `Reranker.Rerank` 按纯交叉编码器序重排，保留原 RRF 分数；远程重排器遇到私密或元数据缺失的候选直接跳过；非 `ctx.Err()` 错误 fail-open 回退。

3. **RIT-RAG 跨论文子林模式（`mode="forest"`）**（[forest.go](../../internal/domain/search/forest.go)）：
   - 直接复用 L2 块分数，按 `s(v) = max_{b∈v} s(b)` 映射到最内层非参考文献目录节点，跨候选池取全局 Top-30 节点并沿 `Parent` 补齐祖先闭包，按论文分组返回并为前 10 篇最高分节点懒加载 `layout_z` 构造定位与摘录。
   - 纯语义模式（`DisableKeyword=true`）跳过词法块打分循环，直接按论文 RRF 分数选取导引正文节点（标记 `DirectHit=false`）并计算精确行号与 UTF-8 安全摘录。

4. **按需阅读、定位、Grep 与相似论文**（[reader.go](../../internal/domain/search/reader.go)、[snippet.go](../../internal/domain/search/snippet.go)）：
   - `Outline` 返回论文所有已索引附件的目录树、表格清单、印刷页码标签与乱码页标记，节点携带 8 位内容哈希 `hash`。
   - `GetContent` 支持按 `node`、`pages`（1 基范围）、`table`（Markdown 或 CSV）或全文分页读取，支持无状态 `known:[hash]` 去重；分页游标跨页时按实际首行从 `layout_z` 对齐 `Locator.PageIndex`、`PageLabel` 与 `Rects`。
   - `Grep` 在 1–20 篇论文内执行线性时间 Go RE2 正则或字面匹配，仅对命中的附件懒加载 `layout_z`。
   - `FindRelated` 读取源论文单向量（`vindex.DecodeInt8`）做过采样向量检索并叠加 `refs.matched_paper_id` 引用关系排序。

## 结果信封与警告

`paper.search`、`paper.related` 与 `paper.list` 等共用 `{data, nextCursor, total?, warnings}` 信封（`paper.search` 的 `forest` 模式使用 `forest` 字段）；`paper.outline`、`paper.get-content`、`paper.grep`、`paper.render` 同走统一 op 注册中心，四端（MCP / HTTP / CLI / Desktop）共享契约与预算装填（`paper.render` 在 Desktop 关闭，在 MCP 返回 `ImageContent`、HTTP 支持 `Accept` 质量权重协商 PNG/JSON、CLI 支持 `--out` / `--json`）。

- `indexBuilding`（`details.percent`）：新模型正在后台重算论文向量且语义不可用。
- `semanticUnavailable`（`details.reason`）：语义回退或重排降级（当 `indexing.semantic_enabled=false` 时不发射降级警告）。
- `truncatedByBudget`：`budget.maxBytes` 或 `maxTokens` 截断本页（截断后同步重算 `tokens`）。

## 重要约束与特性

- 全程纯 Go，不依赖 `github.com/egoist/mygo`。
- `ExcludePrivate = true` 在候选 SQL、正文 FTS、向量过采样、笔记/批注与远程重排全链路强制执行。
- 除 `ctx.Err()` 外，embedding 服务或可选 `Reranker` 不可用必须 fail-open 降级返回。
- **匹配任一词（`matchAny`）**：仅对普通多词关键词查询在首页零结果且 OR 探测有命中时返回 `matchAnyTerms`；用户显式传 `matchAny: true` 时改写为 OR 并标注 `matchedTerms`。
- **语言居中与中日文术语扩展**：`fast` 档位对中日文向量做语言居中（[`langcenter_potion.go`](../../internal/domain/embed/langcenter_potion.go)）；[`cjkterms.tsv`](../../internal/domain/search/cjkterms.tsv) 覆盖约 250 条中日文科研术语的精确单术语与全词表多术语英文扩展。
- **评测套件**：位于 [eval/search](../../eval/search/) 与 [internal/app/eval/searcheval](../../internal/app/eval/searcheval/)，覆盖 7 类 63 条合成检索评测、300 句长文针式与 CJK NEAR 评测、外部双语数据集（`bilingual_arxiv`）以及可选大语料规模压力测试（`large_corpus_gate_test.go`）。

## 验证命令

```sh
CGO_ENABLED=0 go test -v ./internal/domain/search ./internal/app/eval/searcheval ./eval/search
CGO_ENABLED=1 go test -race -count=1 ./internal/domain/search
CGO_ENABLED=0 go run ./eval/search -papers=10000 -fulltext=5000 -chunks-per-paper=80 --dim=256 -iters=40
make check
```
