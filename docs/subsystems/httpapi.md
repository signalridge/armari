# 本机与远程 HTTP API 与 SSE（`internal/transport/httpapi`）

运行在常驻守护进程内的 HTTP/SSE 传输层，面向本地工具、浏览器、Web UI 及远程客户端暴露操作调用、契约目录、附件内容 Range 与基于 `platform/event.Bus` 的 SSE 事件流。

## 职责和边界

- **负责**：
  - 提供 [`NewHandler`](../../internal/transport/httpapi/server.go)、本机回环监听 [`NewServer`](../../internal/transport/httpapi/server.go)（默认仅绑定 `127.0.0.1`）以及远程监听 [`NewRemoteServer`](../../internal/transport/httpapi/remote.go)（强制 TLS 证书或显式 `TrustedProxies`、根路径 `PublicURL` 与精确 `AllowedHosts` 白名单）。
  - 路由（仅 `/api/v1` 规范前缀）：
    - `POST /api/v1/ops/{name}`：读取 JSON 请求体（对包含 `requestId` schema 字段的操作支持 `Idempotency-Key` / `X-Idempotency-Key` 注入并校验与正文 `requestId` 一致性），先经共享 `op.EffectiveScopes` 与远程策略校验（策略禁用作用域如 `armari:write`/`armari:online` 返回 `403 policyDenied` 且绝不带 `WWW-Authenticate`），调用 `op.Registry.Invoke`，短等待完成返回 `200 OK`、返回 `JobRef`（`Accepted=true`）时返回 `202 Accepted`，超响应上限返回 `429` + `Retry-After`，错误响应使用 camelCase `{"error": ...}` 并严格按 `errs.HTTPStatus` 设置状态码与 `WWW-Authenticate`（仅 `401` 与 `403 insufficientScope` 带质询及 `resource_metadata`，`403 policyDenied` 绝不带质询）。
    - `GET /api/v1/ops`：列出当前调用者可用（经 `Surfaces.HTTP`、本地/远程与作用域过滤）的操作元数据（含 `destructive`）及其 JSON Schema。
    - `GET/HEAD /api/v1/attachments/{id}/pdf` 与 `GET/HEAD /api/v1/attachments/{id}/download`：统一规范的附件端点，强制要求 `armari:content` 作用域并校验未入回收站与 `private` 权限，设置 `X-Content-Type-Options: nosniff` 与 `Content-Security-Policy: default-src 'none'; sandbox` 并按实际 HTTP 状态码写入审计；两者共用单范围 `Range` 处理（RFC 9110 §14.2：未知单位、非法语法或多范围回退为 `200` 完整响应，仅不可满足范围返回 `416`）；`/download` 仅允许 `managed` 附件，由 [`internal/app/pdfserve/download.go`](../../internal/app/pdfserve/download.go) 在文件库根目录内核验 `state='ok'`、非远程、文件大小及 `GET` 时的 SHA-256 摘要（`HEAD` 仅校验包含路径与大小而不重算整文件哈希），非 PDF 强制降级为 `application/octet-stream` 并返回 `Content-Disposition: attachment`、`Cache-Control: no-store` 与 `ETag`。
    - `GET/HEAD /api/v1/fonts/{path...}`：经 `FontHandler`（默认 `sysfonts.NewHandler`）向本地与远程阅读器暴露系统字体清单与字体字节。
    - `GET /ui` 与 `GET/HEAD /ui/*`：仅在远程监听器开启 `WebUIEnabled` 时暴露（当 `WebUIFS` 缺失时返回 `503 CodeUnavailable`，挂载后返回 `--base=/ui/` 嵌入前端资源与严格 CSP 并剔除 `reader-dev.html`）。
    - `GET /api/v1/events`：基于 `platform/event.Bus` 输出 SSE，支持 `Last-Event-ID`（`<epoch>:<seq>`）与 `?afterEpoch=&afterSeq=` 断点补发及 `event: resync` 缺口通知；对远程调用者剥离实体 `ids`，丢弃标记为 `Private` 的信封（：事件总线在发布时、ID 还在手上时判定——私密论文、私密工作的作业、轮询发现的数据库变更以及无法解析的 ID 都算私密；桌面与本机调用者照常收到），同步（`sync.run` 导入、附件/集合下载、冲突解决）发出的论文事件不再是无 ID 的公开事件：导入（`wire.publishSyncImported`）按本次实际写入的论文 ID 发布，由总线按论文是否私密分类：私密论文的事件只留在本机，公开论文的更新则带 ID 到达远程视图（导入的更新可能带着较旧的 `updated_at`，仅靠轮询水位会漏掉）；拿不到 ID 时只发本机事件；下载与冲突解决同样带上所属论文 ID，查不到则只发本机事件；并在公开论文变为私密、被清除或在 `paper.merge` 后幸存者为私密（而合并涉及公开论文）时额外发一条无 ID 的公开 `paper` 刷新提示（该论文自身的事件事后分类为私密，远程视图否则不会刷新；私密论文的普通编辑不发提示），作业进度批次带上作业/论文主体（`PublishAbout`）以便识别私密工作，并为远程流单独计 `epoch`/`seq`/`generation`（每条远程连接一个随机非零 `epoch`、从 0 起连续的 `seq` 与只数实际送出事件的 `generation`，因此总线全局序号里的缺口不会泄露被隐藏事件（私密、其他库、轮询提示）的数量；快照帧为 `{epoch, seq:0}`）。远程调用者**不能**用 `Last-Event-ID` 或 `afterEpoch`/`afterSeq` 续传：这些游标只在原连接内有意义，服务器对远程流根本不解析它们（乱码也不报错），每次连接都以带新 `epoch` 的 `snapshot` 开始，生成的客户端把 epoch 变化视为 `onResync`（整页重载，不丢更新）；被隐藏的信封若带溢出 `Resync` 标记，会转成一个不带序号的 `event: resync`。本机与桌面调用者仍用总线全局游标与续传。；常驻进程进入 drain（`CloseSSE()`）或远程令牌/passkey 撤销（`AuthResult.Context` 取消）时立即断开活跃流。
    - `GET /healthz` 与 `GET /readyz`：健康与就绪探针；`/readyz` 仅在所有已绑定库均打开、后端可用且常驻进程未排水时返回 `200 OK`，否则 `503`；除两项探针外其余全部路由均在外层接入 `Admit` 准入与超时上下文取消。
    - 可选挂载 `PublicMux`（用于远程 `/.well-known/*`、`/oauth/*`、`/auth/*`）与 `MCPHandler` 到 `/mcp`；远程 `/mcp` 经 `wrapRemoteMCP` 使用 `encoding/json/v2` 严格解析 JSON-RPC 正文（含批量数组，拒绝非法语法与任意嵌套层级的重复键并返回 `400 invalidArgument`，绝不向后透传），通过与 `mcp.RegistryServer` 共享的 `op.CheckMCPToolPolicy` 与 `op.EffectiveScopes` 执行 `tools/call` 前置作用域/策略门控（缺作用域返回 HTTP `403` + `WWW-Authenticate: Bearer error="insufficient_scope"`，策略禁用返回 `403 policyDenied` 且不带 `WWW-Authenticate`），响应经缓冲上限控制（超限返回 `429` + `Retry-After`，不返回截断的 `200`）并记录真实 `mcp.<tool>` 审计；本机 `mcp.http_token`（`MCPTokenProvider`）仅授权 `/mcp`，对 `/api/v1/*` 拒绝并返回 `403 forbidden`。
  - 鉴权、跨入口隔离与跨源防护：本机模式使用 [`NewConfigTokenProvider`](../../internal/transport/httpapi/server.go) 实时通过 `config.Manager` + `config.SecretResolver` 解析 `mcp.http_token`（未显式设置时回退默认密钥槽 `secret.SlotMCPHTTPToken`），使用恒定时间比对并拒绝携带远程前缀（`armp_` / `armoa_` / `armr_`）的令牌；远程模式通过统一 [`RemoteConfig`](../../internal/transport/httpapi/remote.go) 在 `NewHandler` 构造期 fail-closed 校验 `Tokens`、`LibraryID`/`MultiLibrary` 与 `AllowedHosts`/`PublicURL`，调用 `Tokens.AuthenticateBearer` / `AuthenticateAnyBoundBearer`（校验非空 `library_uuid` 唯一绑定、RFC 8707 资源受众与 `offline` 库拒绝，拒绝远程请求通过 `?library=` / `X-Armari-Library` 越权），仅在请求携带 `armari_session` cookie 且配置了 `RemoteConfig.OwnerAuth` 时允许同源 Web UI 凭 cookie + CSRF 访问非 `/mcp` 的 `/api/v1/*`（在 `MultiLibrary` 模式下接受经在线库绑定校验的 `?library=` / `X-Armari-Library` 选库，同时继续拒绝所有 PAT/OAuth 令牌的跨库覆盖；未携带 cookie 的允许跨源请求返回 `401` + `WWW-Authenticate`，`/mcp` 绝不接受 cookie）；远程默认开启 `DefaultMaxRequestBytes`/`DefaultMaxResponseBytes`，自动从 `PublicURL` 推导同源 `Origin` 与默认 `AllowedHosts`，强制精确 `Host` 白名单、`TrustedProxies`、`Origin` 白名单（拒绝 `null`）及 `Sec-Fetch-Site`（拒绝 `same-site`）。
- **不负责**：
  - 不直接访问 `internal/domain/*` 或打开 SQLite；OAuth 授权服务器与 WebAuthn 仪式逻辑位于 [auth.md](auth.md)。

## 验证命令

```sh
CGO_ENABLED=0 go test -count=1 ./internal/transport/httpapi ./internal/transport/parity
CGO_ENABLED=1 go test -race -count=1 ./internal/transport/httpapi ./internal/transport/parity
```
