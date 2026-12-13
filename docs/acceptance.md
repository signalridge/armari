# 本地真实环境验收（`make acceptance`）

在把东西交给真实设备做最终验收之前，先在本机模拟真实环境：每个场景启动**真实的 `armari` 二进制**（子进程），只监听 `127.0.0.1`，数据目录、库目录、HOME 全是临时目录，自签证书每次运行现生成，密钥存放用 `ARMARI_SECRET_STORE=memory`，不碰钥匙串、浏览器、`~/.ssh` 或任何用户级配置。测试代码在 [`internal/e2e/acceptance_*_test.go`](../internal/e2e)，带构建标签 `acceptance`，**不进 `make check`**。

## 怎么跑

```sh
make acceptance # 全部场景，日志在 build/acceptance/
ARMARI_ACCEPTANCE_DOCKER=1 make acceptance # 另外构建镜像并跑容器冒烟（需要 Docker 守护进程和网络）
go test -tags acceptance -run '^TestAcceptanceRemote' -count=1 -v ./internal/e2e/ # 只跑远程 MCP/PAT
```

- 同步场景会从 arxiv.org 取 3 篇公开 PDF（`curl`；e2e 测试二进制导入了 `testkit`，Go 默认传输只允许环回），这是唯一的外网访问；Docker 场景构建镜像时还要拉基础镜像和依赖。
- 每个场景是一个 `TestAcceptance*` 测试，步骤是子测试；`go test -v` 的每步耗时就是计时。`ARMARI_ACCEPTANCE_LOG_DIR`（`make` 默认 `build/acceptance`）里留有每台设备的 `serve` 日志。

## 场景与断言

| # | 测试 | 做什么 |
|---|---|---|
| 1 | `TestAcceptanceRemoteMCPOAuth` | `armari serve` + 自签 HTTPS 远程监听。未带令牌 `/mcp` 返回 401 + `resource_metadata`；RFC 9728 / 8414 发现文档（PKCE 只有 S256、`iss` 参数、默认不广告 DCR，`/oauth/register` 拒绝）；用一次性引导链接登录、经真实 WebAuthn 注册与登录仪式（软件 passkey）拿到主人会话；`oauth-client create` 预登记客户端；**官方 MCP Go SDK 的 `AuthorizationCodeHandler`** 从 401 开始自动完成发现 → PKCE → 同意页 → 令牌；`tools/list`、读取工具、按名字调用写工具被拒、私密论文不可见；刷新轮换与重放检测（重放烧毁整个家族）；`/oauth/revoke`；主人侧 `token revoke --family-id` 立即让在线会话失效。 |
| 2 | `TestAcceptanceRemotePAT` | CLI `token create`；PAT 访问 `/mcp` 与 `/api/v1`；只读 PAT 不能调写入或本机专用操作；不能签发 `armari:admin`；`?library=` 与 `X-Armari-Library` 覆盖被拒；不存在的库不能签发；工具白名单同时作用于 `tools/list` 与调用；`token revoke` 后下一次请求立即 401；无效令牌 401。 |
| 3 | `TestAcceptanceSync/git_local_bare` | 两台设备 A、B（各自数据目录与 `serve`），本地 bare 仓库（`file://`）。A 导入 3 篇真实 arXiv PDF，加标签、笔记、批注，另有一篇私密论文（含 PDF 与笔记）和一篇待删除论文；A 推、B 拉后逐篇比较标题、标签、笔记、批注、附件字节的 SHA-256；双方各自离线并发修改（标签、笔记、批注、同一篇标题冲突、B 删除论文）后按 A、B、A、B 同步，两侧状态必须逐项相同，且双方新增都保留；标题冲突被记录；回收站的删除与还原都能传播；再同步一次不改变任何状态。**私密论文不出 A**：B 看不到，远端仓库的所有历史树里没有它的标题、笔记、ID、PDF 哈希。 |
| 4 | `TestAcceptanceSync/webdav_loopback` | 同上，远端换成进程内 `golang.org/x/net/webdav`（环回、基本认证）。WebDAV 经 http 走网络，需要 `identifiers_only` 级别的库网络模式和 `approval grant --purpose sync`。 |
| 4b | `TestAcceptanceSyncWebDAVSelfSignedTLS` | 自签证书的 WebDAV 必须被拒绝，且零字节发出。 |
| 1b | `TestAcceptanceRemoteDCR` | 配置 `allow_dynamic_registration = true`：元数据广告 `/oauth/register`；只会 DCR 的官方 SDK 客户端自行注册，经同意页（未验证客户端）拿到令牌并调用工具。 |
| 5 | `TestAcceptanceDockerHeadless` | 构建 `Dockerfile`，在新卷里 `library init`，容器内 `serve`，容器自带 `healthcheck`、经发布端口访问 `/healthz`、`/readyz`、PAT 调 `app.get`。默认跳过。 |

## 发现的真实行为（给签收的人看）

- **远程监听器只有在库的网络模式不是 `offline` 时才打开**，新建的库默认 `offline`，必须 `privacy set --library-network-mode no_upstream`。
- **`no_upstream` 对出站的效果等同 `offline`**：file:// Git 远端不受影响；WebDAV 或 https Git 远端必须把库设为 `identifiers_only` 或更高，并 `approval grant --purpose sync --target-url <远端>`。
- **DCR 默认关闭，可在 `[remote]` 里显式打开**：`allow_dynamic_registration = true`（设置页「远程访问」里有开关，改动后远程监听器会重启）。关闭时元数据没有 `registration_endpoint`，`/oauth/register` 返回 403。打开后任何能访问服务的人都能注册客户端，但每次授权仍需要主人在同意页确认，DCR 客户端是未验证客户端，还需要 5 分钟内的新 passkey 断言；既有的 DCR 客户端上限（64）与按 IP 限流不变。`TestAcceptanceRemoteDCR` 覆盖这条路径。CIMD 仍需要公网 https 的客户端元数据文档（环回地址、`offline`/`no_upstream` 下不会抓取）。
- **WebDAV 的基础集合必须预先存在**（如 Nextcloud 的 `files/<user>/`）。基础集合缺失时 `MKCOL` 得到 409，armari 立即以永久错误失败，并在任务信息里写出缺失的文件夹路径（五种语言），不再重试。
- **WebDAV 清单的 `retained` 集合会列出本机全部托管附件的 SHA-256，含私密论文的附件**（文档化的 GC 保护设计）。只暴露哈希，不暴露标题、ID、笔记或字节；Git 远端不含该哈希。
- 自签证书的 WebDAV 被拒绝，也没有信任私有 CA 的选项；自建 WebDAV 需要系统信任的证书。
- 离线时 `retraction_check` / `preprint_recheck` 任务一直排队（延后的周期复查），不改变库状态；验收的“等待空闲”忽略这两类。
- 同一个 `paper update` 用 `--selector-id`，其它命令用 `--id`（命令行不一致，不影响功能）。

## 必须由人完成的部分

本机模拟不能替代下面三件事。每项都给出完整步骤和通过标准。

### A. 真实浏览器里的 passkey 登录（约 10 分钟）

模拟只用了软件 passkey，没有测到浏览器的 WebAuthn UI、平台认证器（Touch ID / 安全密钥）和同意页的实际渲染。

1. 准备一台有 HTTPS 的主机（反向代理或 `[remote] tls_cert/tls_key`），`config.toml` 里 `remote.enabled = true`、`listen`、`public_url`（与浏览器访问的地址完全一致）。
2. `armari library init`，`armari serve`，`armari privacy set --library-network-mode no_upstream`，等远程端口打开。
3. `armari passkey bootstrap`，把输出的 `path` 拼到 `public_url` 后，在真实浏览器里打开（链接 15 分钟内有效、只能用一次）。
4. 点击登记 passkey，用 Touch ID / 安全密钥完成；`armari passkey list` 应出现一条。
5. 退出登录，访问 `<public_url>/auth/login`，用 passkey 登录，应进入会话；同一个引导链接再次打开应失败。
6. 通过：登记、登录都不需要输入任何密码；浏览器地址栏是有效证书；`audit list` 里有对应的登录审计。

### B. 第二台真实设备同步

1. 两台设备都装同一版本，各自 `armari library init`，用环境变量 `ARMARI_FEATURE_REMOTE_SYNC=1` 启动 `serve`（同步默认关闭）。
2. 建一个**私有** Git 仓库（或自有 WebDAV）。两台设备都：`privacy set --library-network-mode identifiers_only`，`approval grant --purpose sync --target-url <远端 URL>`，`sync-remote create --kind git --url <URL> --token <令牌>`（令牌只写入平台密钥库）。
3. 设备 1 导入几篇 PDF，加笔记和批注，`sync run --wait`；设备 2 `sync run --wait`，核对论文、PDF、批注一致。
4. 两台设备断网各改一些东西（同一篇改标题、各加标签与笔记），恢复网络后各 `sync run --wait` 两轮，两边应完全一致，`sync-conflict list` 能看到标题冲突。
5. 在设备 1 把一篇论文标成私密，设备 2 不应出现它，远端仓库里也不应有它的标题。
6. 通过：双向一致、无丢失、私密不外泄、第二轮同步无变化。

### C. 真实客户端上的远程令牌

1. 同 A 的步骤 1、2 起好远程监听，`armari token create --label real-client --scopes armari:read --ttl-days 7` 得到 `armp_…`（只显示一次）。
2. 在真实 MCP 客户端里添加远程服务器 `<public_url>/mcp`，请求头 `Authorization: Bearer armp_…`（例如 Claude Code：`claude mcp add --transport http armari <public_url>/mcp --header "Authorization: Bearer armp_…"`）。
3. 客户端应能列出工具并调用只读工具；写入类工具不应出现；私密论文不应出现。
4. OAuth 路径：`armari oauth-client create --name <客户端名> --redirect-uris <客户端的回调地址>` 登记后，在客户端里按其 OAuth 配置（客户端 ID、授权服务器自动发现）发起连接，浏览器里完成同意页。客户端若只支持 DCR 则连不上（见上文），请记录该客户端的行为。
5. 撤销：`armari token list`，`armari token revoke --token-id <id> --yes`（OAuth 授权用 `--family-id`），客户端下一次调用应立即得到 401。
6. 通过：令牌可用、范围受限、撤销立即生效。
