# 在线探索与订阅

直接从 armari 并发检索多个学术数据源，将常用检索词或 RSS/Atom 订阅源保存为定期任务，并在收件箱中筛选入库。

## 在线探索（`discover`）

在侧栏打开**在线探索**（或运行 `armari discover search`），可同时向最多十个外部数据源发起查询、自动跨源去重，并立即标注哪些文献已经在库。

| 数据源 ID | 来源 | 默认开启 | 说明 |
|---|---|---|---|
| `arxiv` | arXiv Atom API | 是 | 预印本与开放获取 PDF |
| `openalex` | OpenAlex `/works` | 是 | 可选配置 `openalex_api_key` 密钥槽 |
| `crossref` | Crossref `/works` | 是 | 可选配置礼貌池邮箱 `crossref_mailto` |
| `openreview` | OpenReview API v2 | 是 | 会议投稿与公开评审 PDF |
| `semanticscholar` | Semantic Scholar Graph API | 配密钥后开启 | 配置 `semanticscholar_api_key` 后自动启用 |
| `europepmc` | Europe PMC | 否 | 生物医学与生命科学文献 |
| `pubmed` | NCBI PubMed E-utilities | 否 | 可选 `pubmed_api_key` 密钥槽（限速 3 req/s） |
| `dblp` | DBLP 计算机科学书目 | 否 | 因上游人机验证限制默认关闭 |
| `lacuna` | Lacuna Research（远程 MCP） | 否 | 只读 MCP 工具 `search_lacuna` |
| `alphaxiv` | alphaXiv（远程 MCP） | 否 | 需绑定个人 alphaXiv 账户（OAuth 或 `alphaxiv_api_key`） |

桌面端会随着各数据源返回逐步流式展示结果，点击**停止**可取消尚未返回的并发请求。结果按 DOI、arXiv ID 或规范化标题+年份合并去重，并标记与本地文献库重合的条目（已在库或疑似标题重复）。

```sh
armari discover search --keywords "speculative decoding" --year-from 2023 --sources arxiv,openalex
```

### 在线探索的隐私条件

- `offline` 与 `no_upstream` 模式拦截全部探索请求。
- `identifiers_only` 仅允许精确 DOI 或 arXiv ID 查询（`privacy.scrape_identifier`），不允许关键词、标题或作者检索。
- `identifiers_and_title` 允许关键词、作者和年份检索；且每个外部源域名仍需在当前库中批准外发访问（`purpose = "discover"`）。

### 连接 alphaXiv

检索 `alphaxiv` 前，请在**在线探索**页面通过浏览器 OAuth 登录或填入 API 密钥完成绑定，也可通过命令行登录：

```sh
armari discover-auth begin --source alphaxiv
armari discover-auth wait --flow-id <flow-id>
```

每次 alphaXiv 查询都会消耗个人账户的助手额度，因此 `alphaxiv` 不能用于无人值守订阅任务。

## 订阅与动态筛选收件箱

可在**在线探索**界面点击**保存为订阅**，或直接订阅任意 RSS 2.0 / Atom 1.0 地址（例如 arXiv 分类订阅或期刊目录）：

```sh
armari subscription create --kind rss --name "cs.CL" --feed-url "https://rss.arxiv.org/rss/cs.CL" --interval-minutes 1440
armari subscription create --kind query --name "KV cache" --query "kv cache" --sources arxiv,openalex
```

- RSS 订阅使用条件 HTTP GET（`ETag` 与 `Last-Modified`），并需批准 `purpose = "feed"` 外发权限。
- 拉取到的新条目会暂存到收件箱（`armari feed list`），避免打乱主文献库，确认需要后点击**加入文献库**（`armari feed add --entry-id <entry-id>`）即可入库。
- 条目打开满两秒后标为已读。即使只显示未读条目，正在阅读的那条也会留在列表里。
- 后台调度按 `interval_minutes`（默认 `1440`，即每日一次）触发抓取，遇上游错误时记录 `last_attempted_at` 并自动退避重试。
