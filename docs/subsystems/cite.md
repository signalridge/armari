# 引用与导出

对应代码：[internal/domain/cite/](../../internal/domain/cite/doc.go)、[internal/domain/cite/csl_format.go](../../internal/domain/cite/csl_format.go)、[internal/domain/cite/styles/](../../internal/domain/cite/styles/apa.csl)、[internal/app/ops/cite.go](../../internal/app/ops/cite.go)。

## 职责和边界

- 负责文献记录（[`Entry`](../../internal/domain/cite/entry.go)）的引用键生成与冲突去重（[`key.go`](../../internal/domain/cite/key.go)）、BibTeX / BibLaTeX / RIS / CSL-JSON 四种格式的导出与解析导入，以及 EndNote（`.enw`，[`refer.go`](../../internal/domain/cite/refer.go)）的解析导入（[`bibtex.go`](../../internal/domain/cite/bibtex.go)、[`ris.go`](../../internal/domain/cite/ris.go)、[`csl.go`](../../internal/domain/cite/csl.go)）、LaTeX 特殊字符转义与还原（[`latex.go`](../../internal/domain/cite/latex.go)）、通过 [`CSLEngine`](../../internal/domain/cite/csl_format.go) 接口封装纯 Go CSL 1.0.2 格式化引擎 [`github.com/signalridge/citeproc-go`](https: / github.com/signalridge/citeproc-go)（MIT OR Apache-2.0，见 [THIRD_PARTY_NOTICES.md](../../THIRD_PARTY_NOTICES.md)），以及文件夹自动 `.bib` 的原子写入与基于 SHA-256 的外部修改检测（[`autobib.go`](../../internal/domain/cite/autobib.go)）。
- 文件夹自动 `.bib` 绑定路径与哈希状态由本机 `device.db`（[`collection_bib.go`](../../internal/platform/device/collection_bib.go)）保存，操作层通过 `collection-bib.{list,get,set,delete,sync}`（[`collection_bib.go`](../../internal/app/ops/collection_bib.go)）限定 `.bib` 扩展名并先核对目标路径唯一性、首次绑定已存在文件时返回 `collectionBibOverwriteWarning`（`locales/*.json`）要求确认、检测到外部修改时暂停且不覆盖，按绑定加锁串行化写入并在 [`StartAutoBibWatcher`](../../internal/app/wire/site_gate.go) 与 `collection.{add,remove,delete}`（含子树级联解绑）中同步清理；不随备份恢复生效。
- 操作层通过 [`citation.format`](../../internal/app/ops/cite.go)（支持 `scope`、`style`、`locale`、`mode`、`smartFilterId`、`onlyDeleted` 及逐条 `locators`）、[`citation.export`](../../internal/app/ops/cite.go) 与 [`citation-style.list`](../../internal/app/ops/cite.go) 将 CSL 格式化与导出暴露到全部四个入口（Desktop、CLI、HTTP、MCP），确保桌面与无头输出完全一致，并在调用方显式指定 `scope.ids` 时严格保持其传入顺序（保证 IEEE、GB/T 7714-2015 等顺序编码制编号 `[1]`、`[2]` 顺序正确），不引入 CPAL/AGPL 许可的 `citeproc-js`。

## 数据的唯一来源

- **输入模型**：[`Entry`](../../internal/domain/cite/entry.go) 与 [`Creator`](../../internal/domain/cite/entry.go)（对应 `papers` 与 `creators` 表字段），支持 `EntryType` 涵盖库内全部 8 种类型及仅导出/导入使用的 `webpage`。
- **正式引用键**：来自调用方传入的 `Entry.CitationKey`；导出函数绝不回写修改传入的 `[]Entry`。
- **样式与区域资产**：
  - 4 套官方 CSL 1.0.2 样式 XML 内嵌于 [`internal/domain/cite/styles/`](../../internal/domain/cite/styles/apa.csl)（`apa`、`gb-t-7714-2015`、`ieee`、`chicago-author-date`，CC BY-SA 3.0，`citeproc-go` 不内嵌样式文件）。
  - 用户添加的样式存于 `<dataDir>/styles/<id>.csl`，由 [`UserStyles`](../../internal/domain/cite/csl_user.go) 校验、保存和解析（`citation-style.add` / `citation-style.remove`）；内置样式的 ID 不可覆盖，从属样式被拒绝。
  - 官方 CSL 区域文件（`locales-*.xml`，共 63 套，包含 `en-US`、`zh-CN`、`zh-TW`、`de-DE`、`ar` 等）直接由 `github.com/signalridge/citeproc-go/locales`（以 `locales.tar.gz` 压缩归档形式内嵌，约 161 KB）提供，armari 不重复保留副本。

## 主要运行路径

1. **引用键生成与去重**：
   - [`GenerateKey`](../../internal/domain/cite/key.go) 使用默认模板 `{author}{year}{title}`（[`DefaultKeyTemplate`](../../internal/domain/cite/key.go)），跳过英文前置停用词，将德语变音字母（`ä/ö/ü/ß` 等）、拉丁附加符号及中文姓名/标题拼音转写为纯小写 ASCII 字母数字；无作者回退 `anon`，无有效结果回退 `untitled`。
   - [`Unique`](../../internal/domain/cite/key.go) 在冲突时按 `a`..`z`、`aa`.. 追加字母后缀。
2. **导出键预留（[`resolveExportKeys`](../../internal/domain/cite/entry.go)）**：
   - **第一遍**：先扫描所有条目，预留全部非空正式 `CitationKey`（若输入中存在重复正式键，对后续重复项追加字母后缀）。
   - **第二遍**：仅为 `CitationKey` 为空的草稿生成临时键，并避开已预留的全部正式键及先分配的临时键，保证草稿绝不抢占已有正式键。
   - [`ExportBibTeX`](../../internal/domain/cite/bibtex.go)、[`ExportBibLaTeX`](../../internal/domain/cite/bibtex.go)、[`ExportRIS`](../../internal/domain/cite/ris.go)、[`ExportCSLJSON`](../../internal/domain/cite/csl.go) 共用该键分配结果。
3. **导入解析**：
   - [`ParseBibTeX`](../../internal/domain/cite/bibtex.go) / [`ParseRIS`](../../internal/domain/cite/ris.go) / [`ParseCSLJSON`](../../internal/domain/cite/csl.go) 返回 [`ImportResult`](../../internal/domain/cite/entry.go)，分别收集有效条目与单条非致命 [`ImportError`](../../internal/domain/cite/entry.go)（含记录索引、行号和键），同时对 DOI 和 arXiv 编号执行归一化。类型未知的 RIS 记录保留为 `other`；BibTeX `file` 字段解析为 `Entry.Files`（[`bibfiles.go`](../../internal/domain/cite/bibfiles.go)）；数据集与软件由 `EntryTypeForPaper` 从 `other` 的子类型还原。
4. **CSL 1.0.2 格式化引用（[`csl_format.go`](../../internal/domain/cite/csl_format.go)）**：
   - [`DefaultCSLEngine`](../../internal/domain/cite/csl_format.go) 返回由 `github.com/signalridge/citeproc-go` 实现的 [`CSLEngine`](../../internal/domain/cite/csl_format.go)；操作层 `CiteDeps.CSL` 仅依赖该接口。
   - 启动时通过 `sync.Once` 预解析 4 套内嵌样式与 `citeproc-go/locales` 全量 63 套区域（均并发安全、不可变）；每次格式化创建独立的 `citeproc.Processor` 实例，通过 `citeproc.WithCollator` 注入基于 `golang.org/x/text/collate`、按区域标签以 `sync.Pool` 缓存的排序器（`zh-*` 统一按 CLDR `zh` 默认拼音排序，其余区域按各自 CLDR 规则排序），并显式传入 `citeproc.WithCJKFullShortName(true)`（上游 `citeproc-go` 对齐 `citeproc-js` 默认在 `form="short"` 下仅输出中文姓氏如 `"张 等"`，armari 按中文学术引用惯例保留中文全名如 `"张伟 等"`），加载 `ExportCSLJSON` 生成的条目后按 `bibliography` 或 `citation`（`CiteCluster` + 逐条 `Locator` / `Prefix` / `Suffix` / `SuppressAuthor` / `AuthorOnly`）渲染，输出纯文本、安全转义 HTML 与逐条结构。
   - 官方 CSL 测试套件（`citation-style-language/test-suite` 845 项棘轮）与跨引擎黄金语料回归测试由上游 `github.com/signalridge/citeproc-go` 仓库维护；本仓库保留端到端集成与金样测试（[`csl_golden_test.go`](../../internal/domain/cite/csl_golden_test.go)、[`cite_test.go`](../../internal/app/ops/cite_test.go)）。
   - CSL-JSON 桥接（[`csl.go`](../../internal/domain/cite/csl.go)）支持 `accessed`、姓名介词与后缀（`non-dropping-particle` / `dropping-particle` / `suffix` / `comma-suffix`）、`title-short`、`event-title`、`event-place`、`status` 与 `number` 的导出与导入往返。

## 重要约束

- `github.com/signalridge/citeproc-go` 为公开仓库，经 `proxy.golang.org` 与 `sum.golang.org` 正常拉取，本地、CI 与 Docker 构建都不需要 `GOPRIVATE` 或部署密钥。
- 不设单二进制体积上限；`citeproc-go/locales` v0.2.0 通过压缩归档内嵌全量 63 套官方 CSL 区域文件，无头剥离后体积仅比替换前增加约 365 KiB。
- 正式 `CitationKey` 在导出时必须保持稳定：无论条目顺序如何，草稿临时键不得把已有正式键挤成带后缀的键。
- BibTeX 导出必须对 TitleCase / 专有名词大括号保护、`& % # _ ~ ^ \ $` 转义以及中文作者名格式保持黄金文件一致。
- CSL 格式化须保持 [`testdata/csl/*.golden`](../../internal/domain/cite/csl_golden_test.go) 集成金样一致，覆盖中英文姓名、编者、译者、机构作者与中英文标点；`citation.format` 与 `citation.export` 均通过操作层可见性过滤（远程只读调用方不可见私密条目）。

## 失败时的行为

- 导入单条记录格式错误时，记录到 `ImportResult.Errors` 并继续解析后续记录（流读取或顶层 JSON 语法致命错误通过函数 `error` 返回）。
- RIS/BibTeX 键为空或全部为非 ASCII 符号时，退化为 `anon` / `untitled`，不返回空引用键。
- `citation.format` 收到空范围、未知样式、未知区域或未知输出模式时返回 `invalidArgument`。

## 引用键模板里的分隔符

`GenerateKeyWithTemplate` 展开占位符后保留模板里写的 `_`、`-`、`:`（BibTeX 引用键可用），其他字符仍被去掉；首尾分隔符会被修剪。作者与标题词各自仍按纯字母数字处理，所以 `{author}_{year}` 得到 `devlin_2018`，默认模板不变。

## 验证命令

```sh
CGO_ENABLED=0 go test -count=1 ./internal/domain/cite/... ./internal/app/ops ./internal/transport/parity ./internal/archtest
```
- **BibTeX 标题大括号约定**：`protectTitleCase`（[latex.go](../../internal/domain/cite/latex.go)）只保护缩写、混合大小写名称和句首之外的专有名词（句式大小写标题），与 Better BibTeX 一致；Title Case 标题不整体加括号。由 `title_protect_test.go` 固定。

`citation.check` 的键提取使用领域解析器 [`search.ExtractCiteKeys`](../../internal/domain/search/citecheck_parse.go)（支持 `\cite[p. 42]{key}`，邮箱、URL 句柄与 `\@` 不会被当作 Pandoc 引用）；ops 层不保留自己的正则副本。原先未接线的 `Searcher.CheckCitations`（上下文句与段落检索）已删除，需要时可从 git 历史恢复。
