# 子系统说明

每页描述一个子系统当前的职责、运行路径、状态和约定。改动某个子系统前先读它的页面，并对照链接的源码确认。设计说明由维护者另行保管；这里写的是**实现了什么、怎么实现的**，以及与设计的出入。

| 子系统 | 页面 | 代码 |
|---|---|---|
| 错误、事件与操作内核、契约快照、archtest 与 testkit | [kernel.md](kernel.md) | `internal/platform/errs`、`internal/platform/event`、`internal/app/op`、`internal/app/ops`、`internal/archtest`、`internal/testkit` |
| 配置 schema、校验与热监听 | [config.md](config.md) | `internal/platform/config` |
| 设备本地状态（库绑定、令牌、Passkey、审计） | [device.md](device.md) | `internal/platform/device` |
| 数据库、迁移、进程锁、备份与恢复 | [store.md](store.md) | `internal/platform/store` |
| 本机守护进程 UDS 控制面与发现 | [daemon.md](daemon.md) | `internal/app/daemon` |
| 密钥凭据存储后端（Keychain / env / 文件） | [secret.md](secret.md) | `internal/platform/secret` |
| 条目、作者、标签、文件夹、去重与合并、回收站 | [library.md](library.md) | `internal/domain/library` |
| 查询语法 | [query.md](query.md) | `internal/domain/library/query` |
| 附件存放、命名、状态检查、文件引用 | [files.md](files.md) | `internal/domain/files` |
| 导入 | [importer.md](importer.md) | `internal/domain/importer` |
| River 后台任务调度器 | [sched.md](sched.md) | `internal/platform/sched` |
| 流水线阶段、作业种类与负载 | [pipeline.md](pipeline.md) | `internal/app/pipeline`、`internal/app/wire`（装配与嵌入模型状态） |
| 嵌入器/重排器生命周期（租约、退役、排空、隐私包装） | [embedlife.md](embedlife.md) | `internal/app/embedlife`、`internal/app/wire`（`embed_*.go`） |
| 隐私判定与元数据补全 | [scrape.md](scrape.md) | `internal/domain/privacy`、`internal/domain/scrape`、`internal/domain/scrape/sites` |
| 多源在线文献发现与聚合 | [discover.md](discover.md) | `internal/domain/discover` |
| 外部版面解析器（GROBID、Docling、MinerU、PaddleOCR） | [parse-external.md](parse-external.md) | `internal/domain/parse`（外部适配器） |
| 各解析引擎的字段矩阵与共同核心 | [parse-fields.md](parse-fields.md) | `internal/domain/parse`（适配器与 `capabilities.go`） |
| 解析、DocJSON 与 `paperdoc` 索引 | [parse.md](parse.md) | `internal/domain/parse`、`internal/domain/docjson`、`internal/domain/paperdoc` |
| 全文索引 | [ftsindex.md](ftsindex.md) | `internal/domain/ftsindex` |
| 向量索引与 embedding | [vectors.md](vectors.md) | `internal/domain/vindex`、`internal/domain/embed` |
| 检索 | [search.md](search.md) | `internal/domain/search` |
| 订阅与阅读源 | [subscription.md](subscription.md) | `internal/domain/subscription` |
| 本地引用图谱 | [graph.md](graph.md) | `internal/domain/graph`、`internal/app/ops/graph.go`、`internal/app/wire/graph.go` |
| 结构化抽取 | [extract.md](extract.md) | `internal/domain/llm`、`internal/domain/extract` |
| 引用与导出 | [cite.md](cite.md) | `internal/domain/cite` |
| CLI 轻量客户端 | [cli.md](cli.md) | `internal/transport/cli`、`main.go` |
| 本机与远程 HTTP API 与 SSE | [httpapi.md](httpapi.md) | `internal/transport/httpapi` |
| 远程认证、OAuth 2.1 与主人登录 | [auth.md](auth.md) | `internal/transport/authn`、`internal/transport/oauth`、`internal/app/ops/auth.go` |
| 无头部署、远程监听与 Web UI | [headless.md](headless.md) | `internal/transport/serve`、`internal/app/resident`、`internal/transport/httpapi/webui`、`deploy/` |
| MCP 服务 | [mcp.md](mcp.md) | `internal/transport/mcp` |
| 桌面外壳、绑定服务、事件 | [app-shell.md](app-shell.md) | `internal/app/shell`、`internal/transport/desktop` |
| PDF 协议与阅读器 | [reader.md](reader.md) | `internal/app/shell/pdfproto.go`、`src/features/reader` |
| 前端 | [frontend.md](frontend.md) | `src/` |
| 国际化与本地化 | [i18n.md](i18n.md) | `locales/`、`internal/app/ops/locale.go`、`internal/app/shell/locale.go`、`src/locales.ts` |
| 远程同步 | [sync.md](sync.md) | `internal/domain/sync`（引擎）、`internal/domain/sync/gitremote`、`internal/domain/sync/webdav`、`internal/domain/sync/synctest`（测试夹具） |
| UI 自动化布局与样式审计 | [ui-lint.md](ui-lint.md) | `internal/tools/ui-lint` |
| 第三方声明与许可证审计 | [gen-notices.md](gen-notices.md) | `internal/tools/gen-notices` |

## 写一页说明

包括：职责和边界、数据的唯一来源、主要运行路径、状态转换、重要约束、失败时的行为、验证命令。链接源文件和具名符号，不复制会变的实现细节。描述当前行为，不写提议。

## 改动时

改动改变了一页里写的职责、接口、状态转换、运行路径或失败行为时，在同一个提交里更新那一页。只改内部实现、不改约定的重构不需要改文档。
