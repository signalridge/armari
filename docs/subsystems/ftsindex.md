# 全文索引

对应代码：[internal/domain/ftsindex/](../../internal/domain/ftsindex/doc.go)。

## 职责和边界

- 维护 SQLite FTS5 无内容虚表 `paper_fts` 和 `paper_body_fts` 的索引文本生成、事务内增删改原语，以及将布尔检索表达式编译为安全的 FTS5 `MATCH` 字符串或 SQL 集合查询谓词。
- 不管理源表（`papers`、`paper_docs`）自身的 CRUD 调度，也不负责 L1/L2 与向量检索的加权 RRF 融合排序。

## 数据的唯一来源

- **配置与表结构**：[`migrations/0002_paper_index.sql`](../../migrations/0002_paper_index.sql) 中的 `paper_fts`（`rowid = papers.seq`，含标题、作者、摘要、出处、标签、笔记与批注）与 `paper_body_fts`（`rowid = paper_docs.seq`，含 `headings` 与 `body`），均使用 `content='', contentless_delete=1, tokenize='unicode61 remove_diacritics 2'`。
- **原文与元数据源**：`paper_docs.text_z`（按 `\n` 块边界独立分词，避免跨块 CJK 假二元组）及 `papers` / `creators` / `tags` / `notes` / `annotations`；无内容表不存原文，摘录与高亮由上层基于解压后的块文本生成。

## 主要运行路径

1. **索引文本展开**：[`IndexText`](../../internal/domain/ftsindex/tokenize.go) 对输入执行 NFKC 归一化，保留拉丁字母与数字原样（变音符号由 SQLite `remove_diacritics 2` 归一化），将连续中日韩字符（Han、Hiragana、Katakana、Hangul 及 `ー々〆〇`）按顺序先展开为单字序列，再展开为相邻二元组序列（例如 `"对比学习"` → `"对 比 学 习 对比 比学 学习"`）。两个 CJK 字符之间的空白（PDF 换行与两端对齐常在词中留下空格，约占相邻字符对的 5–9%）在索引和带引号短语中被丢弃（`joinCJKGaps`），因此 `曲 面求交` 仍能生成 `曲面` 二元组；不带引号的查询词之间的空格仍是词分隔，不受影响。
2. **事务同步原语**：[`InsertPaperBody`](../../internal/domain/ftsindex/store.go)、[`ReplacePaperBody`](../../internal/domain/ftsindex/store.go)、[`DeletePaperBody`](../../internal/domain/ftsindex/store.go)、[`ClearPaperBodies`](../../internal/domain/ftsindex/store.go) 与对应的 `*Paper` 函数（使用 [`PaperDoc`](../../internal/domain/ftsindex/store.go) 与 [`PaperBodyDoc`](../../internal/domain/ftsindex/store.go)）全部接收调用方的 `*sql.Tx` 并调用 `IndexText`。
3. **短语与布尔编译**：
   - [`formatPositiveTerm`](../../internal/domain/ftsindex/tokenize.go) 将裸词拆为字面量引用的词/二元组；带引号短语由 [`formatPhraseTerm`](../../internal/domain/ftsindex/tokenize.go) 处理，对中英混合或分隔的多段短语保留顺序与邻接位置约束（起始 CJK 段用二元组接后续词、中间 CJK 段用单字+二元组序列、末尾 CJK 段用单字接前词并附加二元组短语约束）。
   - [`TryMatchExpr`](../../internal/domain/ftsindex/tokenize.go) / [`MatchExpr`](../../internal/domain/ftsindex/tokenize.go) / [`MatchQuery`](../../internal/domain/ftsindex/tokenize.go) 将所有字面量包进 `quoteFTS5` 转义引号，屏蔽 FTS5 关键字与运算符注入；可由单个 FTS5 `MATCH` 表达的表达式（含 `pos AND -neg`）返回单一 `MATCH` 字符串。
   - 对 FTS5 无法直接表示的布尔式（纯排除如 `-综述`、或带排除分支的析取如 `alpha OR -beta`），[`TryMatchExpr`](../../internal/domain/ftsindex/tokenize.go) 返回 [`ErrUnsupportedMatchExpr`](../../internal/domain/ftsindex/tokenize.go)，由 [`CompileSQL`](../../internal/domain/ftsindex/tokenize.go) 编译为基于 `rowid IN (SELECT rowid FROM ... MATCH ?)` 的 SQL 集合运算（`AND` / `OR` / `NOT`）。

## 重要约束

- 无内容表禁止执行 FTS5 自带的 `rebuild` 命令；全库重建须先调用 [`ClearPaperBodies`](../../internal/domain/ftsindex/store.go) / [`ClearPapers`](../../internal/domain/ftsindex/store.go)，再遍历源表重新调用 `Insert*`。
- 对 `paper_docs` 及影响 `paper_fts` 的 `papers`、作者、标签（含改名）、笔记、批注的增删改，必须在同一事务内调用对应的 `Replace*` / `Delete*` 原语。
- `MatchExpr` 不会静默丢弃 `OR` 里的排除分支；需要支持纯排除或 `OR` 排除的检索入口必须使用 [`CompileSQL`](../../internal/domain/ftsindex/tokenize.go)（或先尝试 `TryMatchExpr`，遇到 [`ErrUnsupportedMatchExpr`](../../internal/domain/ftsindex/tokenize.go) 时回退 `CompileSQL`）。

## 失败时的行为

- 传入 `nil` 事务时，[`internal/domain/ftsindex/store.go`](../../internal/domain/ftsindex/store.go) 中所有写操作返回错误而不执行 SQL。
- `CompileSQL` 会校验 `ftsTable` 和 `rowidCol` 是否为合法的 SQL 标识符，非法标识符返回错误。
- 仅包含标点或空白的无可索引字符表达式，`TryMatchExpr` 返回 `("", nil)`，`CompileSQL` 返回 `("", nil, nil)`。

## 验证命令

```sh
CGO_ENABLED=0 go test -count=1 ./internal/domain/ftsindex
```
