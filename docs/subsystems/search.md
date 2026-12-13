# 检索子系统（`internal/domain/search`）

## 职责和边界

`internal/domain/search` 负责论文级检索（`SearchPapers`）、段落级检索（`SearchPassages`）以及库内相似论文查找（`FindRelated`）。

边界：
- **输入**：用户查询字符串（查询语法）、可选附加过滤条件、可选论文 ID 集合、`max_tokens` / `limit` / `offset`、`ExcludePrivate` 标志。
- **输出**：[internal/domain/model/search.go](../../internal/domain/model/search.go) 定义的 `model.PassageHit`、包内 [types.go](../../internal/domain/search/types.go) 定义的 `PaperHit`、`Snippet`、`RelatedPaper` 和降级状态（`SemanticAvailable`、`DegradedReason`）。
- **依赖**：通过 `database/sql` 读取 SQLite；通过 `internal/domain/library/query` 解析与编译过滤条件；通过 `internal/domain/ftsindex` 构造 FTS5 `MATCH` 表达式；通过 `embed.Embedder` 和 `vindex.VectorIndex` 执行语义检索；通过小接口 `FileRefResolver` 委托附件绝对路径解析（由 `internal/domain/files` 实现，缺省使用 `DirFileRefResolver`）。
- **不负责**：写入索引（由 `internal/domain/ftsindex`、`internal/domain/vindex` 与流水线维护）、附件文件落盘与状态巡检（`internal/domain/files`）、MCP 协议封装（`internal/transport/mcp`）。

## 数据的唯一来源

- 条目与附件元数据：`papers`、`creators`、`paper_creators`、`attachments`、`parsed_docs`、`refs`。
- 派生正文与索引：`chunks`、`paper_fts`、`chunk_fts`、`embeddings`、`embedding_changes`、`embedding_models`。
- 内存派生缓存：`Searcher` 内部维护 `chunkPaperCache`（`papers.seq -> []chunk_id`）及 `vindex.Flat` 内存向量索引。两者均可在任何时刻由 SQLite 重新加载。

## 主要运行路径

1. **查询解析与过滤拆分**（[query.go](../../internal/domain/search/query.go)）：
   - 调用 `query.Parse` 与 `query.Split` 分离 `Filter` 和 `Text`；`SearchPassages` 若传入独立 `Filter`，校验其仅包含字段谓词后合并。
   - 构建 SQL 过滤条件时强制附加 `papers.deleted_at IS NULL`；当 `ExcludePrivate = true` 时强制附加 `papers.private = 0`（即使查询中显式包含 `is:private` 也无法绕过）。
   - 若显式传入空切片 `paperIDs`（`paperIDs != nil && len(paperIDs) == 0`），直接构造 `1 = 0` / 空候选集返回 0 条结果；仅当 `paperIDs == nil` 时表示不按论文 ID 限制。
   - 若过滤结果为 0 篇论文，立即返回空结果，不触发 FTS、向量索引或 `EmbedQuery`。
   - 仅含过滤条件时（`Text.Empty()`），直接按 `added_at DESC, id ASC` 分页返回，不产生摘录。

2. **混合检索与 RRF 融合**（[searcher.go](../../internal/domain/search/searcher.go)）：
   - **段落级**（`retrievePassages`）：
     - 关键词路：`chunk_fts` 按 `bm25(chunk_fts)` 取前 200 个候选分块（有过滤条件时先通过内存 `chunkPaperCache` 构建 `vindex.Bitmap` 过滤）。
     - 语义路：提取正向检索词调用 `EmbedQuery`，量化为 `int8` 后同步并检索 `vindex.VectorIndex` 前 200 个分块（传入同一 `allow` 位图）。
     - RRF 融合：分块得分 `= Σ 1/(60 + rank)`，排序为 `score DESC, added_at DESC, ordinal ASC, chunk_id ASC`。
     - 可选精排（`applyRerank`，[`fts.go`](../../internal/domain/search/fts.go)）：当启用 `Reranker`（`services.embedding.rerank_enabled = true`，如进程内 `BAAI/bge-reranker-base`）且存在语义查询词与多条候选时，截取融合前 `k` 条（`DefaultRerankTopK = 10`、`MaxRerankTopK = 30` 硬上限）送交 [`Reranker.Rerank`](../../internal/domain/search/types.go) 重排（其余候选保留其后）；任何非 `ctx.Err()` 错误均 fail-open 回退 RRF 原序。
   - **标注文本**：标注的引文（`annotations.text`）和批注（`annotations.comment`）由 `chunk.ReplaceAttachmentAnnotationsTx` 作为 `kind = 'annotation'` 的分块写入 `chunks` 与 `chunk_fts`，与标注的创建、更新、删除在同一事务内整体替换；因此它们和笔记一样走段落级检索，不进 `paper_fts`。命中带 `Locator`（页、矩形、引文），界面徽标显示“标注 · 页码”，点击经 `openReader` 打开阅读器并定位到该处。远程/MCP 调用方受 `papers.private = 0` 过滤，看不到私密论文的标注。一致性由 `internal/app/ops/annotation_fts_test.go` 覆盖创建、更新、删除、合并、回收站/恢复和清除。中日韩文本的关键词召回依赖 `ftsindex` 的单字加二元组展开（笔记、标注、标签同样适用，见 [ftsindex.md](ftsindex.md)）；原生中日文评测下关键词路论文 R@10 为中文 0.727、日文 0.875。高亮与摘录始终基于原文：PDF 版面在词中插入的空格（如 `曲 面求交`）不会阻止命中，也不会让高亮缺失（`snippet.go` 的 `cjkGapKeep`）。
   - **论文级**（`SearchPapers`）：
     - 元数据路：`paper_fts` 按 `bm25(paper_fts)` 取前 200 篇。
     - 正文路：将上述段落级融合结果按 `paper_id` 分组，取每篇最高分分块得分排名，同时保留得分最高的至多 3 个分块作为摘录。
     - 论文总分 `= 元数据路 RRF + 正文路 RRF`，排序为 `score DESC, added_at DESC, paper_id ASC`。

3. **摘录、高亮、定位与文件引用**（[snippet.go](../../internal/domain/search/snippet.go)、[types.go](../../internal/domain/search/types.go)）：
   - `BuildSnippet` 基于原始文本 rune 切片和 NFKC+NFD 大小写/变音符号折叠映射计算窗口（默认 240 runes，优先覆盖最多不同检索词），返回 rune 偏移区间 `Highlights`。
   - `buildChunkLocator` 从 `chunks.page_start`、`chunks.rects` JSON 和 `COALESCE(parsed_docs.attachment_sha256, attachments.sha256)` 构造 `model.Locator`；摘要/笔记等无 `attachment_id` 的分块不附带定位（`Locator = nil`）。
   - `FileRefResolver.ResolveFileRef` 计算绝对路径；无 PDF 的条目 `File = nil`，`state` 为 `missing` / `changed` / `remote` 的附件照常返回并保留其状态字段。

4. **Token 预算装填、游标分页与相似论文**（[searcher.go](../../internal/domain/search/searcher.go)、[ops/search.go](../../internal/app/ops/search.go)）：
   - `SearchPassages` 按得分降序从 `Offset` 起逐块累加 `chunks.token_count`（若为空或 <=0 则按 rune 数估算），允许单块本身超过 `MaxTokens` 时至少装入当前块保证分页向前推进，再在即将超出 `MaxTokens` 时截断并置 `Truncated = true`。
   - `handlePassageSearch` 在 `len(hits) > limit`、`res.Truncated == true` 或 `budget.maxBytes` 截断任一成立时均签发基于 `offset + len(packed)` 的 `nextCursor`；空作用域同样检查 `budget.maxBytes` 最小信封。
   - `paper.search`、`passage.search` 与 `fulltext.get` 的分页游标指纹绑定 `caller.LibraryID`、`!caller.CanSeePrivate()`、`caller.CanExposePaths()`、`caller.PolicyRevision`（`paper.search` 另含 `caller.CanSeeContent()`）；`paper.search` 与 `passage.search` 同时绑定索引世代（`meta.paper_fts_gen`、`meta.chunk_fts_gen`、`meta.embeddings_gen` 及当前活跃 `embedding_models.id`），并在 `RebuildPaperFTSTx`、`runRebuildIndexStage`（`AllDerived` 时同时递增 `embeddings_gen`）、`activateEmbeddingModelTx`（模型/内置档位切换）与 `runSchedEmbedStage`（活跃模型增量重算）提交时同步递增对应世代键，上述任一变化时续页立即返回 `errs.CodeStaleCursor`。
   - `FindRelated` 读取源论文在当前活跃模型下的分块向量计算 L2 归一化质心向量，通过 `vindex` 求最大分块余弦相似度，并叠加 `refs.matched_paper_id`（`cites` / `cited_by` / `both`）库内引用关系排序返回。

## 结果信封与警告

`paper.search`、`passage.search`、`paper.related`（以及 `discover.search`、`job.list`、`feed.list`、`comparison.get`）与 `paper.list` 等共用 `{data, nextCursor, total?, warnings}` 信封；没有 `items`、`hasMore`、`truncated`、`semanticAvailable`、`degradedReason`，是否还有下一页看 `nextCursor`。域层的 `SemanticAvailable` / `DegradedReason` 只留在 `internal/domain/search`，由 [ops/search.go](../../internal/app/ops/search.go) 的 `SearchDeps.searchWarnings` 转成警告：

- `indexBuilding`（`details.percent`）：`SearchDeps.IndexBuilding`（wire 里是 `Container.embeddingIndexBuilding`，即新模型正在后台重算向量，含升级后的回退）为真且语义不可用。
- `semanticUnavailable`（`details.reason`）：其余语义回退，或语义可用但重排被跳过（`DegradedReason` 非空）。
- `truncatedByBudget`：`budget.maxBytes` 或 `maxTokens` 截断了本页。
- `discover.search` 另有 `partialResults`（`details.sources` 逐源列出失败或限流的来源，禁用的来源不算），`comparison.get` 另有 `notProcessed`（`details.papers` 为范围内尚无抽取结果的论文数）。

前端 `libraryStore.searchWarnings` 存最近一页的警告，`formatSearchWarnings` 生成资料库搜索栏里的那条温和提示。

## 状态转换

`Searcher` 的语义可用性在每次检索中根据运行时条件判定：
- `Embedder == nil` 或 `DisableSemantic == true`：`SemanticAvailable = false`，只走关键词检索并填充 `DegradedReason`（若设置了 `SemanticStatusFunc` 且新模型正在后台重算，则提示 `"正在为新模型建立索引，已完成 x%"`）。
- `EmbedQuery` 或 `vindex.Sync` / `Search` 返回非取消错误：自动退化为关键词检索，`SemanticAvailable = false` 并记录错误原因（若新模型重算中同样返回重算进度提示）。
- `FindRelated` 在 `Embedder` 已配置且有 `ModelID()` 时优先使用 `Embedder.ModelID()`，确保与动态解析的 Ollama digest 一致。
- `chunkPaperCache` 在检测到 `PRAGMA data_version`、`MAX(chunks.id)` 或活跃论文数变化时自动失效并在下次过滤检索时重载；同连接删除单条分块时可调用 `InvalidateCache()` 主动失效。

## 重要约束

- 全程纯 Go，不依赖 `github.com/egoist/mygo`。
- `ExcludePrivate = true` 在候选 SQL 与关联查询层面强制执行，不可被查询语句中的 `is:private` 覆盖。
- 除 `ctx.Err()`（调用方取消或超时）外，embedding 服务或可选 `Reranker` 不可用不得中断检索，必须降级为关键词/RRF 结果返回。
- 评测套件位于 [eval/search](../../eval/search/)、[eval/datasets/bilingual_arxiv](../../eval/datasets/bilingual_arxiv/manifest.json) 与 [internal/app/eval/searcheval](../../internal/app/eval/searcheval/)：默认使用确定性离线合成库（`NewSynthEmbedder`）与可导入的外部 JSON / 目录数据集（包括 74 篇真实 arXiv 论文、100 条 EN/ZH/JA 双语查询的 `bilingual_arxiv`），不访问网络或真实用户目录；同时支持 `--builtin-profile`（`fast`/`quality`/`max`，配合 `--vault-root` / `--download-models`）、`--rerank`（内置 `BAAI/bge-reranker-base`）、`--compare` 多档位对比（输出 Recall@1/5/10、MRR、分语言指标与索引耗时 `EmbedMS` / `IndexingMS`）、`--query-limit` / `--query-ids` 子集筛选，以及在 `--dataset` 质量评测或 `--mode perf` 时通过 `--ollama-url` / `--embed-url` 注入真实 `embed.OllamaEmbedder` / `embed.OpenAIEmbedder` 计算向量与查询延迟。`--reuse-db` 会核对库内活跃 `embedding_models` 记录并拒绝 0 向量索引；`OllamaEndToEnd` 在模型 ID 不同时保留已预加载的向量索引并校验维度一致；评测期间一旦语义检索退化（`!SemanticAvailable`）或重排降级立即报错返回，且报告（`FullReport`/`QualityReport`）记录 `embedder`、`reranker` 与 `synthetic` provenance 并在合成模式下打印 `SYNTHETIC` 警示横幅。
- 大语料评测：`eval/search -distractors eval/datasets/bilingual_arxiv/distractors.json -distractor-chunks <缓存目录>` 在 84 篇金标论文旁加入最多 1106 篇无标注的真实 arXiv 干扰论文（元数据清单已提交，PDF 用 `fetch_pdfs.py` 下载、`parse_pdfs.go` 解析成块缓存，均不入库）。评测资产（离线模型库、PDF 语料）的根目录由 [`internal/app/eval/evalpaths`](../../internal/app/eval/evalpaths/evalpaths.go) 统一解析：环境变量 `ARMARI_EVAL_MODELS` / `ARMARI_EVAL_PDFS` 优先，默认 `<os.UserCacheDir()>/armari-eval/{models,pdfs-1k}`。`evalsearch` 的 `--vault-root` / `ARMARI_MODELS_DIR` 仍优先；缺模型时 `wire` 的 potion 模型测试 `t.Skip`。详见 [eval/datasets/bilingual_arxiv/README.md](../../eval/datasets/bilingual_arxiv/README.md)。

- **匹配任一词（`matchAny`）。** 默认语义不变：多个词是 AND。只有“普通多词关键词查询”（无引号短语、无显式 `OR`/`-`、无字段过滤；[`MatchAnyQuery`](../../internal/domain/search/query.go) 判定）在第一页零结果时，`paper.search` / `passage.search` 且改写后的 OR 查询确实有命中（服务端用关键词路单条探测一次），才在输出里给出 `matchAnyTerms`，界面据此提供一个可点的“匹配任一词”。调用方传 `matchAny: true` 时服务端把查询改写为 `a OR b OR c`，并在每个结果上返回 `matchedTerms`（论文按词在已显示的命中范围内逐词查关键词索引；段落按文本包含）。`matchAnyTerms` 在装箱前计算并计入 `budget.maxBytes`。其他查询原样执行。MCP 工具复用同一输入输出结构，未做专门改动。评测在 `RunQualityEval` 里多一行 `keyword+any`（关键词模式加这个回退），`keyword` 行即默认行为。

- **融合实验。** 四个融合想法（前三名加分、原查询列表加权、重排位置感知混合、强信号跳过向量路）在 141 条评测上都没有通过采纳规则，相应代码已删除。后来又评估了“默认把放宽（match-any）后的关键词查询作为额外一路做 RRF”（`hybrid+any3`）：1183 篇语料上召回提升，但无答案查询的 top-1 噪声增加 30 个百分点、10k 库 p95 增加约 26 ms，按采纳规则拒绝，`RelaxedQuery` 请求字段与相关代码一并删除，match-any 仍只由用户显式开启。

## 失败时的行为

- 查询语法错误或 `SearchPassages` 的 `Filter` 包含非字段检索词：直接返回 `*query.SyntaxError` 或 `ErrInvalidFilter`。
- `FindRelated` 目标论文不存在、已软删除或被 `ExcludePrivate` 屏蔽：返回 `ErrPaperNotFound`。
- `chunks.rects` JSON 非法：返回包装后的解析错误，不静默丢弃。
- `EmbedQuery` 失败（服务未启动/超时）且 `ctx.Err() == nil`：退化为关键词检索，设置 `SemanticAvailable = false` 和 `DegradedReason`。

- zh/ja 跨语言查询（英文论文）在 `fast` 下原本偏弱（1183 篇混合检索论文 R@10 zh 0.647、ja 0.267）：原因是静态嵌入的语言聚类，不是分词；`quality`/`max` 在 CPU 上建索引过慢（约 13 h/1k 篇），不作默认。
- **语言居中。** `fast` 对日文（含假名）和中文文本在 L2 归一化后减去 0.75 × 固化的语言偏移（该语言与拉丁文本向量均值之差，常量在 [`langcenter_potion.go`](../../internal/domain/embed/langcenter_potion.go)），再归一化；检索器、向量索引不变。结果：ja 0.267 → 0.667，zh 0.647 → 0.706，en 与中日原文切片的论文 R@10 不降；代价是仅语义检索时中日原文切片的 R@10 下降（混合检索由关键词路兜住）。检索层的“语言感知重打分”（对 CJK 论文的向量分减罚分）只把 ja 提到 0.333，已否决。纯汉字的日语查询（如“強化学習”）按中文判定，使用 zh 偏移。
- **单个中日文术语的英文扩展。** 整条查询恰好是 [`cjkterms.tsv`](../../internal/domain/search/cjkterms.tsv) 里的一个术语（NFKC 后精确匹配；多个词、引号、运算符、字段过滤都不改写）时，`parseAndSplitQuery` 在解析前把它改写成 `术语 OR "english" …`：关键词路同时匹配英文，语义文本变成“术语 english …”。词表约 250 个中日文形式、手写、带出处说明，上限 300 由测试强制。原因：单术语只有 2–4 个 token，静态向量落在不相干的 CJK 文本附近，而改变查询向量的缩放或去掉 `▁` 占位 token 都没有收益。词表之外的查询不变。
- **多词中日文查询的英文扩展。** 查询是空格分隔的普通词（无引号、括号、`:`、前导 `-`、大写 `OR`）且**每个词都是**词表术语时，每个词改写成 `(术语 OR "english" …)`，彼此 AND（`強化学習 エージェント` → `(強化学習 OR "reinforcement learning") (エージェント OR "agent" OR "agents")`）；语义文本由高亮词拼成，因此带上英文。含任何非词表词的混合查询（`拡散モデル 動画生成`）不改写。取舍：对混合查询也逐词扩展（b）在 60 条多词查询上混合 R@10 0.229 → 0.486，但 held-out 121 条 3 胜 5 负（丢失的都含 `データセット`、`事前学習`、`多言語`、`言語モデル` 这类泛词）；严格版（b-strict，只处理全词表查询）多词集 0.229 → 0.411（14 胜 0 负），held-out 0 胜 0 负，故采用严格版。已知限制：混合查询不受益，词表要靠追加覆盖。

## 验证命令

```sh
CGO_ENABLED=0 go test -v ./internal/domain/search ./internal/app/eval/searcheval ./eval/search
CGO_ENABLED=1 go test -race -count=1 ./internal/domain/search
CGO_ENABLED=0 go run ./eval/search -papers=10000 -fulltext=5000 -chunks-per-paper=80 --dim=256 -iters=40
./eval/search/bench_9_5.sh
make check
```
