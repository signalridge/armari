# 远程认证、OAuth 2.1 授权服务器与主人登录（`internal/transport/authn`、`internal/transport/oauth`）

为 Armari 远程监听提供单主人认证、个人访问令牌（PAT）与短期派生令牌、内置 OAuth 2.1 授权服务器、WebAuthn passkey 主人登录与会话、CSRF/Host/TLS/反代校验、审计日志以及基础限流。

## 职责和边界

- **负责**：
  - **PAT 与短期派生令牌（[`device.IssuePAT`](../../internal/platform/device/tokens.go)、[`device.IssueDerivedPAT`](../../internal/platform/device/tokens.go)、[`TokenManager`](../../internal/transport/authn/tokens.go)）**：生成 `armp_` 前缀 32 字节随机令牌，仅将 SHA-256 哈希存入 `device.db`；强制绑定带非空 `library_uuid` 的库（每次认证与刷新重新核验 `tokens.library_uuid == library_bindings.library_uuid`）、固定作用域集合与到期时间（默认 90 天、最长 1 年）；支持短期派生令牌与令牌级 MCP 工具白名单，每次认证重新套用整个祖先链边界，撤销通过 SQLite 递归 CTE 级联吊销所有子孙令牌并实时取消 `RevocationHub` 上下文；首版远程仅允许 `armari:read` 与 `armari:content`，永不发放 `admin`。
  - **内置 OAuth 2.1 授权服务器（[`oauth.Server`](../../internal/transport/oauth/server.go)）**：单主人、单资源发行不透明随机访问令牌（`armoa_`）与刷新令牌（`armr_`，仅在明确请求并同意 `offline_access` 时签发），仅存哈希；强制授权码 + PKCE S256（拒绝 `plain` 与缺失）、[`device.ValidateOAuthRedirectURI`](../../internal/platform/device/oauth.go) 校验与精确重定向 URI 匹配、强制按客户端已登记作用域过滤（授权页校验 `requested ⊆ registered`，授权码兑换与 [`device.RotateOAuthRefreshToken`](../../internal/platform/device/oauth.go) 刷新均与 `oauth_clients.scopes` 求交并在无交集时返回 `invalid_scope`）、一次性授权码（重放吊销整组 `family_id`）、同意页点击劫持（`X-Frame-Options: DENY` + `CSP frame-ancestors 'none'`）与表单隐藏域单次 CSRF 令牌；提供 RFC 8414（`/.well-known/oauth-authorization-server`，不暴露空 `jwks_uri`）、RFC 9728（`/.well-known/oauth-protected-resource[/*]`）、RFC 9207（`iss`）、RFC 8707 资源绑定校验（刷新受众不匹配返回 `invalid_target`）；机密客户端在 `/oauth/token`（含 `refresh_token`）与 `/oauth/revoke` 均先验凭据、失败才计入限流（拒绝同时混用 Basic 与表单凭据，撤销前先验客户端身份且不撤销 PAT）；刷新原子轮换并检测重放；CIMD 仅在主人登录之后拉取，且在 `no_upstream`/`offline` 下零外发，在线时经禁用环境代理（`Proxy=nil`）与单次 DNS 解析的 SSRF 防护 `DialContext` 阻断私有/回环/链路本地/CGNAT（Tailscale `100.64.0.0/10`）等非公网 IP，并对 `oauth_clients` 设上限（CIMD 256 / DCR 64），清理缓存绝不删除持有效令牌/授权码或已撤销（`revoked_at`）的 CIMD 记录；DCR（`/oauth/register`）默认关闭并限流；`[remote] allow_dynamic_registration = true`（设置页「远程访问」开关，`reload = restart`，远程监听器键含该值，改动即重启监听器）把它接到 `oauth.Config.EnableDCR`，打开后 DCR 客户端仍是未验证客户端（同意页 + 新鲜 passkey），配额与限流不变。同意页 CSP 为 `default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'`，样式来自同源 `/auth/auth.css`，无内联样式。
  - **Passkey 主人登录与会话（[`OwnerAuthService`](../../internal/transport/authn/passkey_service.go)）**：基于 `github.com/go-webauthn/webauthn` v0.18.2 实现注册与登录仪式（强制 `UserVerification=required`、`signCount` 克隆检测，注册与登录仪式表相互隔离且对 `login/begin` 按 IP 限流）；自带 `GET /auth/login` 与 `/auth/auth.js`（CSP `default-src 'self'; frame-ancestors 'none'`，校验相对路径 `next` 防开放重定向），不依赖可选 `/ui/`；支持本机签发的一次性引导链接（`device.IssueBootstrapLink` / 表单 `POST /auth/bootstrap`，并绑定 `owner_cred_hash`）；passkey 与引导链接均绑定主人凭据哈希（`owner_cred_hash`），在线或重启后更换主人凭据均即时使旧 passkey、会话与未使用引导链接失效；撤销单枚 passkey 同步撤销关联会话并取消活跃上下文；会话 cookie（`armari_session`）仅存随机 ID 哈希，标记 `HttpOnly`、`Secure`、`SameSite=Strict`，登录后轮换，仅在携带该 cookie 时用于同源 Web UI 访问非 `/mcp` 的 `/api/v1/*`，绝不可用于认证 `/mcp`。
  - **TLS、可信反代与 Host 白名单（[`ValidateRemoteListenConfig`](../../internal/transport/authn/tls.go)）**：非回环绑定必须提供 TLS 证书或显式 `TrustedProxies`；`PublicURL` 仅允许根路径部署（拒绝路径前缀）；忽略 `X-Forwarded-Host/Proto` 等转发头（仅 `X-Forwarded-For` 在直连对端属于窄 `TrustedProxies` 时用于限流与审计来源，见下文“限流来源”），由 `httpapi` 统一强制精确 `Host` 白名单（远程模式下为空则 fail closed）与 `TrustedProxies` peer IP 校验。
  - **限流与即时流断开（[`RateLimiter`](../../internal/transport/authn/ratelimit.go)、[`RevocationHub`](../../internal/transport/authn/ratelimit.go)）**：全部凭据入口（Bearer、`/oauth/token`、`/oauth/revoke`、`/auth/passkey/login/finish`、`/auth/bootstrap`）均先验凭据、仅在验证失败时消耗来源 IP 失败桶（避免反代/NAT 下无效流量误伤合法客户端）；按令牌限制并发请求数，超限返回 `429` + `Retry-After`；`RevocationHub` 记录完整派生祖先链（`AncestorIDs`）以及家族、passkey、库与会话绑定，撤销任意根或中间祖先令牌、OAuth 家族、passkey 或库切回 `offline` 均即时取消进行中流。
  - **审计日志与过期清理（[`RecordAudit`](../../internal/transport/authn/audit.go)、[`PruneExpiredAuthState`](../../internal/platform/device/audit.go)）**：写入 `device.db` 的 `audit_logs`，只记录时间、脱敏主体/令牌 ID、客户端 ID、操作名（含真实 `mcp.<tool>` 与 `attachment.pdf` 状态码）、结果码、耗时、`requestId`、库 ID 及认证失败时的来源地址；启动与周期性自动清理 90 天以上审计记录、7 天以上认证失败 `source_addr` 以及过期授权码/会话/引导链接。
  - **本机管理操作（[`RegisterAuth`](../../internal/app/ops/auth.go)）**：在操作注册表上登记 `token.create`、`token.issue`、`token.list`、`token.revoke`、`oauth-client.list`、`oauth-client.create`、`oauth-client.revoke`、`passkey.list`、`passkey.revoke`、`passkey.bootstrap`、`audit.list`，全部声明为本机专用（`MCP: Off(ReasonSecurity)`、`HTTP: LocalOnly()`），直接复用 `device` 规范实现；其中 `oauth-client.create` 走只插不覆盖的 `device.CreateOAuthClient`（遇到已有记录、已撤销记录或 CIMD 墓碑返回 `ErrAlreadyExists` 而不复活，并拒绝 `confidential=false` 与 `client_secret_*` 认证方式混用）、`oauth-client.revoke` 通过 `device.RevokeOAuthClientWithResult` 在单事务内级联吊销并返回全部受影响令牌/家族 ID 以触发 `RevocationHub`，且含 `dryRun` 存在性校验与绝不在幂等回执中保存明文凭据/客户端密钥的语义。
- **不负责**：
  - 不直接访问 `internal/domain/*` 或打开文献库 SQLite；业务可见性与私密/路径过滤通过构造的远程 `op.Caller` 交由 `op.Registry` 和领域处理器执行。
  - 不实现上游第三方 IdP（GitHub/Google 等）登录或无头服务器 CLI/systemd/容器部署（归 `w-headless`）。

## 数据的唯一来源

所有远程认证状态仅存放在本机 `device.db`（[`migrations/device/0001_init.sql`](../../migrations/device/0001_init.sql)、[`internal/platform/device`](../../internal/platform/device)），不进入库备份与同步：

- `tokens`：PAT、OAuth 访问令牌与刷新令牌的 SHA-256 哈希、库绑定、`resource`、`family_id`、`parent_id`、作用域、MCP 工具白名单、过期与撤销状态。
- `passkeys`、`owner_sessions`、`bootstrap_links`、`meta(owner_cred_hash)`：passkey 公钥凭据、主人会话哈希、一次性引导链接哈希与主人凭据哈希。
- `oauth_clients`、`oauth_auth_codes`：预注册/CIMD 缓存/DCR 客户端与一次性 PKCE S256 授权码哈希。
- `audit_logs`：脱敏审计记录与认证失败来源地址。

## 主要运行路径

1. **远程 `/mcp` 与 `/api/v1/*` 认证**：[`httpapi.NewRemoteServer`](../../internal/transport/httpapi/remote.go) / [`httpapi.RemoteConfig`](../../internal/transport/httpapi/remote.go)（构造期 fail-closed 校验 `Tokens`、`LibraryID` 与 `AllowedHosts`/`PublicURL`） → 校验精确 `Host` 与 `TrustedProxies` → [`TokenManager.AuthenticateBearer`](../../internal/transport/authn/tokens.go) 校验前缀隔离、SHA-256 哈希、目标 `LibraryID` 与 `library_uuid` 绑定、RFC 8707 资源匹配、库 `network_mode != offline`、令牌并发槽位 → 构造 `LocalityRemote` 的 `op.Caller` 并绑定 `RevocationHub` 上下文 → 经 `op.Registry.Invoke` 或 [`mcpserver.NewRemoteRegistryHTTPHandler`](../../internal/transport/mcp/registry_http.go) 执行；缺少 `armari:content` 等作用域时返回 `403` + `WWW-Authenticate: Bearer error="insufficient_scope", scope="...", resource_metadata="..."` 触发 MCP OAuth 升权。
2. **OAuth 2.1 授权与刷新**：客户端收到 `401` 质询 → 拉取 `/.well-known/oauth-protected-resource/mcp` 与 `/.well-known/oauth-authorization-server` → 主人通过 passkey 或一次性引导链接建立会话并在 `/oauth/authorize` 同意授权 → `POST /oauth/token` 校验 PKCE S256 与 RFC 8707 `resource` 后签发 `armoa_` + `armr_` → 刷新时原子轮换并检测重放 → `POST /oauth/revoke` 即时撤销家族并断开进行中流（未知令牌仍返回 200；存储失败返回 500 `server_error`，`/auth/logout` 同理，不再谎报成功）。

## 失败时的行为

- 无凭据、无效/过期/撤销令牌、跨入口混用（本机令牌用于远程或 PAT 用于本机）、RFC 8707 受众不匹配：返回 `401 unauthenticated` + `WWW-Authenticate`（带 `resource_metadata`）。
- 缺少所需作用域（如仅持 `armari:read` 访问笔记/正文/附件字节）：返回 `403 insufficientScope` + `WWW-Authenticate: Bearer error="insufficient_scope", scope="...", resource_metadata="..."`。
- 策略禁用（库处于 `offline`、工具被策略关闭、DCR 关闭、Origin/Host/CSRF 拒绝、远程调用本机专用操作）：返回 `403 policyDenied`，**绝不带 `WWW-Authenticate`**。
- 触发 IP 认证失败限流或单令牌并发上限：返回 `429 rateLimited` + `Retry-After`。
- 授权码或已轮换刷新令牌被重放：原子吊销整个 `family_id` 并断开活跃连接，返回 `400 invalid_grant`。

## OAuth 授权服务器加固（oauthfix）

- **同意页与跳转（H1/H2）**：同意页 CSP 保留 `form-action 'self'`；批准或拒绝后不再 302 到客户端地址，而是返回一页不含 `form-action` 的跳转页（`<meta http-equiv="refresh">` 加“继续”链接），避免 Chromium/WebKit 把表单提交后的重定向按 `form-action` 拦截。同意页使用 `Referrer-Policy: same-origin`（`no-referrer` 会让 Chromium 的表单 POST 带 `Origin: null`）。页面显示 client_id、客户端站点主机、完整 redirect_uri 和“未验证”提示，主机不一致时加醒目警告，客户端名称清除 bidi 控制字符。文案表在 `oauth/consent.go`（oauth 包不能引用 `locales`），覆盖 en、zh-Hans、zh-Hant、de、ja，按 `Accept-Language` 选择，缺省英文。
- **新鲜 passkey 断言（H2）**：非预注册（CIMD/DCR）客户端的批准需要同一会话 5 分钟内的 passkey 断言（`POST /auth/passkey/reauth/begin|finish`，要求 user verification）；不满足时 `403 access_denied` 且同意 nonce 保留，完成断言后可重试。预注册客户端不受影响。passkey 登录改为可发现凭据（`login/begin` 不返回 `allowCredentials`），注册要求 resident key。
- **撤销**：更换主人凭据或撤销 passkey 会撤销全部 OAuth 授权与会话，并断开活跃连接。
- **刷新族绝对寿命**：`Config.RefreshFamilyMaxAge`，默认 90 天；轮换时新刷新令牌的过期时间不超过族起点加上该寿命，超过后撤销整族并返回 `invalid_grant`。列 `tokens.family_started_at`。
- **回环重定向**：`127.0.0.1` 与 `[::1]` 的注册 redirect_uri 忽略端口（RFC 8252 §7.3），其余严格精确匹配；授权码仍绑定实际授权的 URI。`localhost` 仍按精确匹配，未改变。
- **限流来源**：限流与审计使用 `authn.ClientIP`：仅当直连对端属于 `TrustedProxies` 时才取 `X-Forwarded-For` 最右侧不可信一跳；IPv6 按 /64 分桶。`trusted_proxies` 允许宽网段用于明文监听的对端校验，但只有 /24（IPv4）或 /64（IPv6）及更窄的网段才会被信任 `X-Forwarded-For`；宽网段在 `serve` 启动时记录警告，配置校验与 `serve` 使用同一解析（`::ffff:` 映射地址会还原）。未认证登录仪式总量上限 1024，单来源（IPv6 按 /64，与限流一致）上限 8，超出时淘汰该来源最旧的仪式。
- **其他**：授权码兑换与令牌写入同一事务（`device.ExchangeOAuthAuthCode`，L1）；PRM 仅对 `""`、`mcp`、`api/v1` 返回，不再签发无端点接受的受众（L2）；会话 cookie 为 `__Host-armari_session`（L5，仅测试禁用 Secure 时回退 `armari_session`）；CIMD 拦截 NAT64、6to4、Teredo（L7）；客户端错误文案泛化（L8）。
- **升级须知（device.db 重置）**：`tokens` 表新增 `family_started_at`，按 1.0 前策略只改 `0001_init.sql`，旧的 `device.db` 会因结构指纹不符被 `serve` 拒绝打开（不会自动删除）。升级时需删除旧 `device.db`，这会丢失 passkey、PAT、OAuth 客户端和主人凭据，之后重新登记 passkey 即可（passkey 现在要求 resident key，反正都需要重新登记）。
- **只有引导会话的主人**：通过引导链接登录的会话可以在引导页走正常的 passkey 登记路径（`/auth/passkey/register/*`）。在登记 passkey 之前，不能批准 CIMD/DCR 客户端（预注册客户端不受影响）；同意页会提示先登记再重试。
- **其他收紧**：撤销 passkey 会清除所有会话的“新鲜”标记；更换主人凭据或撤销 passkey 时同时删除未使用的授权码；同意页以粗体突出显示客户端的可注册域名（eTLD+1），完整主机名过长时中间截断，主机不一致警告按可注册域名比较；`auth.js` 的状态文字读取同意页的 `data-msg-*` 本地化属性。
- **未做**：L3（根资源受众，测试固定现状）、L4（引导令牌在 URL 中）、L10（CIMD 端口限制）。
- **浏览器测试**：`go test -tags browser -run TestBrowser ./internal/transport/oauth`（本地，需要 `agent-browser` 与 Chrome），在真实 Chromium 里点“批准”并验证回调到达；只覆盖 Chromium。

## 验证命令

```sh
CGO_ENABLED=0 go test -v -count=1 ./internal/platform/device ./internal/transport/authn ./internal/transport/oauth ./internal/transport/httpapi ./internal/transport/mcp ./internal/app/ops
CGO_ENABLED=1 go test -race -count=1 ./internal/platform/device ./internal/transport/authn ./internal/transport/oauth ./internal/transport/httpapi ./internal/app/ops
```
