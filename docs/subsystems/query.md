# 查询语法

对应代码：[internal/domain/library/query/](../../internal/domain/library/query/ast.go)。

## 职责和边界

- 负责搜索框和智能过滤器共用查询字符串的词法扫描、语法解析（[`Parse`](../../internal/domain/library/query/parser.go)）、过滤条件与全文检索词拆分（[`Split`](../../internal/domain/library/query/split.go)），以及过滤条件到参数化 SQL `WHERE` 子句的编译（[`CompileFilter`](../../internal/domain/library/query/compile.go)）。
- 不直接依赖 `internal/domain/ftsindex`，也不执行 SQLite 查询或 RRF 排序；全文侧 AST 节点（`TermExpr`、`AndExpr`、`OrExpr`、`NotExpr`）由上层检索模块桥接给 `ftsindex`。

## 数据的唯一来源

- **支持字段与枚举**：与 [`migrations/0001_init.sql`](../../migrations/0001_init.sql) 中 `papers`、`creators`、`tags`、`collections`、`attachments`、`notes` 表结构对齐，在 [`ast.go`](../../internal/domain/library/query/ast.go) 与 [`parser.go`](../../internal/domain/library/query/parser.go) 中显式枚举。
- **位置错误**：[`SyntaxError`](../../internal/domain/library/query/ast.go) 记录 1-based rune 偏移量 `Pos` 与中文错误消息。

## 主要运行路径

1. **词法与语法解析（[`Parse`](../../internal/domain/library/query/parser.go)）**：
   - 空串或纯空白返回 `(nil, nil)`。
   - 运算符优先级：括号 `(...)` > 前缀 `-` > `OR`（全大写）> 空格分隔的隐式 `AND`。
   - 支持双引号短语（含 `\"`、`\\` 转义）及嵌套括号分组 `(...)`（如 `(tag:ml OR tag:nlp) year:>=2023`、`(attention OR transformer) -survey`、`-(a OR b)`）；最大括号深度限制 64，不匹配括号、空括号 `()`、`tag:(...)` 等均返回带 1-based 位置的 `SyntaxError`。
   - 支持字段：`tag`、`year`（支持 `=`/`>`/`>=`/`<`/`<=`）、`added`（本地日历的年/月/日，支持比较运算符；或 `7d`/`2w`/`3m`/`1y` 时间段，见 [`added.go`](../../internal/domain/library/query/added.go)）、`title`（子串）、`key`（引用键，不分大小写）、`author`、`venue`、`rating`（0–5，支持比较运算符）、`is`（`unread`/`reading`/`read`/`flagged`/`private`/`draft`/`needs_review`/`ok`/`retracted`/`concern`/`unfiled`；`retracted` 与 `concern` 读取 `extra.retraction.status`）、`has`（`pdf`/`attachment`/`note`/`notes`/`abstract`/`doi`/`arxiv`/`annotation`/`tag`）、`type`（`article`/`conference`/`preprint`/`book`/`chapter`/`thesis`/`report`/`other`）、`collection`、`origin`（精确匹配或按 `<prefix>:%` 前缀匹配，如 `origin:mcp` 匹配 `'mcp'` 及 `'mcp:*'`）、`sha256`（8–64 位十六进制前缀）。
2. **拆分（[`Split`](../../internal/domain/library/query/split.go)）**：
   - 将顶层隐式 `AND` 链拆分为纯元数据 [`Filter`](../../internal/domain/library/query/ast.go) 与纯全文 [`Text`](../../internal/domain/library/query/ast.go)。
   - 遇到 `OR` 或其他复合表达式两侧混用过滤条件与检索词时，返回带位置的 [`SyntaxError`](../../internal/domain/library/query/ast.go)。
   - 允许纯排除全文查询（如 `-综述`、`tag:表格 -综述`）、否定分组（如 `-(alpha OR beta)`）及全文 `OR` 排除（如 `alpha OR -beta`）进入 `Text`；上层检索优先经 [`ftsindex.TryMatchExpr`](../../internal/domain/ftsindex/tokenize.go) 编译为单条 FTS5 `MATCH` 表达式，无法直接用单条 `MATCH` 表达的否定布尔结构自动回退至 [`ftsindex.CompileSQL`](../../internal/domain/ftsindex/tokenize.go) 集合运算求值。
3. **过滤编译（[`CompileFilter`](../../internal/domain/library/query/compile.go)）**：
   - 全部用户输入均以 `?` 占位符参数化，绝不拼接 SQL 字面量。
   - `year` 比较以 `COALESCE(papers.year <op> ?, 0)` 包裹，使 `-year:>=2022` 等否定条件正确包含 `year IS NULL` 的草稿条目。
   - `sha256` 前缀不足 64 位时编译为半开区间 `[prefix, prefix+"g")` 范围查询以利用 `attachments_sha` 索引。

## 重要约束

- 未知字段（如 `abstract:...`、`doi:...`）、非法枚举值、越界数值、不成对引号、空引号、不成对括号、空括号 `()`、超出最大嵌套深度、连续 `--`、悬挂 `-` 或首尾 `OR` 均必须在 `Parse` 阶段报错并给出准确的字符位置。
- `CompileFilter` 仅接受纯过滤 AST；若传入包含 `TermExpr` 的节点或非法字段参数，直接返回错误。

## 失败时的行为

- 语法或字段校验失败：返回 `*SyntaxError`，包含 1-based `Pos` 及面向用户的中文提示。
- 过滤编译收到非法 AST 节点或超范围参数：返回错误，不产出 SQL 片段。

## 验证命令

```sh
CGO_ENABLED=0 go test -count=1 ./internal/domain/library/query
```
