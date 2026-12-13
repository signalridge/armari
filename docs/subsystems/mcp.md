# MCP 服务（`internal/transport/mcp`）

为本机 MCP 客户端（Claude Desktop、Claude Code、OpenAI Codex、Cursor 等）提供由操作注册表驱动的 stdio 与本地回环 Streamable HTTP 两种 MCP 传输，并生成各客户端的配置片段。

## 职责和边界

- **负责**：
  - **操作注册表驱动的服务（[`registry_server.go`](../../internal/transport/mcp/registry_server.go)）**：[`NewRegistryServer`](../../internal/transport/mcp/registry_server.go) 遍历 `*op.Registry`，为所有 `Surfaces.MCP.Mode != op.SurfaceOff` 且声明了 `MCPTool` 的操作自动注册 `mcp.Tool`，输入/输出 JSON Schema 直接由操作契约推导（使用官方 Go SDK `github.com/modelcontextprotocol/go-sdk/mcp` v1.9.0），并在 `mcp.ToolAnnotations` 上显式填充 `ReadOnlyHint`、`DestructiveHint: &entry.Spec.Destructive` 与 `OpenWorldHint`。工具返回始终将完整序列化 JSON 写入 `Content[0].Text`（保证仅读取文本的旧/文本客户端不丢失数据），仅当工具声明了 `OutputSchema` 时才同时填充 `CallToolResult.StructuredContent`（`json.RawMessage`）；`toolHandler` 按实际发送形态（双份 vs 纯文本）对 `maxTokens` 与 `budget.maxBytes` 做前置预算折算并按真实序列化 `CallToolResult` 字节上限回验（超限时自动收紧或返回含 MCP `minBytes` 的 `budgetTooSmall`）。测试侧通过 [`mcptest.ExtractResultJSON`](../../internal/transport/mcp/mcptest/mcptest.go) 与 `mcptest.ExtractError` 优先提取 `StructuredContent` 并回退 `TextContent`。
  - **动态工具开关与默认策略**：[`MCPToolDefaults`](../../internal/transport/mcp/registry_server.go) 按读写分类生成默认开关表供 `config.Manager` 使用——只读操作（`op.EffectRead`）默认开启，写入与联网操作（`op.EffectWrite` / `op.EffectNetwork`）默认关闭。`AddReceivingMiddleware` 与工具处理器在 `tools/list` 和 `tools/call` 两侧实时核对 `config.toml` 工具开关、`SurfaceLocalOnly`、`Caller.Scopes` 与 `Caller.MCPToolWhitelist`。
  - **stdio 轻量客户端（[`registry_stdio.go`](../../internal/transport/mcp/registry_stdio.go)）**：`armari mcp` 调用 [`RunRegistryStdio`](../../internal/transport/mcp/registry_stdio.go)，绝不在客户端直接打开 SQLite 或 `config.Manager`；所有 `tools/list` 与 `tools/call` 均经 UDS 向常驻守护进程（运行中的桌面应用或 `armari serve --auto`）转发。
  - **常驻进程内 Streamable HTTP（[`registry_http.go`](../../internal/transport/mcp/registry_http.go)）**：[`NewRegistryHTTPHandler`](../../internal/transport/mcp/registry_http.go) 以无状态模式（`Stateless: true`）同时支持 MCP `2025-11-25`（带 `initialize`）与 `2026-07-28`（无握手 + `Mcp-Method`/`Mcp-Name`/`_meta`），统一挂载于 [`httpapi`](httpapi.md) 的 `/mcp` 路由，复用守护进程单一 HTTP 监听的鉴权、`Origin`/`Host` 校验与排空计数。
  - **客户端配置生成（[`clients.go`](../../internal/transport/mcp/clients.go)）**：[`GenerateClientConfigs`](../../internal/transport/mcp/clients.go) 生成 Claude Desktop、Claude Code、OpenAI Codex 与 Cursor 的 配置片段（实际由 [`ops.GenerateMCPClientSnippets`](../../internal/app/ops/setting.go) 生成）：stdio 用设备数据根（`device.db` 所在目录，不是库自己的 `libraries/<名>` 目录）加 `--library <名>`，`mcp-client.list` 不再传 `LibraryDir`，所以片段里没有 `--library-dir`（附件目录属于库绑定；生成器本身仍支持该选项）；HTTP 的 URL 带 `?library=<名>`（本机 `/mcp` 已支持 `?library=` 与 `X-Armari-Library`）。
- **不负责**：
  - 不直接导入任何 `internal/domain/*` 包，不直接打开数据库或持有独立的 HTTP 监听端口；所有业务逻辑与权限校验由 `*op.Registry` 和 [`internal/app/ops`](../../internal/app/ops/register.go) 执行，监听生命周期完全由常驻 [`daemon.Server`](../../internal/app/daemon/server.go) 拥有。
  - 所有 R2d 之前的遗留手写 MCP 工具与独立服务器（`server.go`、`tools_read.go`、`tools_write.go`、`http.go`、`cli.go`、`types.go`）已彻底删除。

## 数据的唯一来源与依赖接口

- **工具清单与 Schema**：唯一来源为 `*op.Registry`（通过 `ops.ContractRegistry()` 或常驻进程内的完整注册表提供）。
- **工具开关与回环配置**：本机 MCP 调用者的写入开关、可导入目录、私密可见性按“设备 × 库”存于 `device.db` 的 `library_mcp_policy`，缺失行取默认（写入关、无导入目录、私密不可见），读取/校验失败一律按默认关闭。`config.toml` 的 `mcp.tools` 对远端调用者与读取工具直接生效；本机调用者的写入/联网类工具须同时满足该库写入开关与 `mcp.tools` 单工具开关（含配置校验失败时写入的锁定），默认单工具开关为关，需在设置里逐个打开；回环监听开关与端口仍为设备级。
- **传输调用接口**：[`OpInvoker`](../../internal/transport/mcp/registry_server.go)（进程内直连 [`RegistryInvoker`](../../internal/transport/mcp/registry_server.go) 或跨进程 UDS [`DaemonInvoker`](../../internal/transport/mcp/registry_stdio.go)）。

## 主要运行路径

1. **stdio（`armari mcp`）**：
   - [`cli` `mcp` 子命令](../../internal/transport/cli/mcp_cmds.go)（[`internal/transport/mcp/cmd.go`](../../internal/transport/mcp/cmd.go)）调用 `mcpserver.RunRegistryStdio(ctx, contractReg, opts)`。
   - `os.Stdout` 严格保留给 MCP JSON-RPC 帧；日志通过 `openFileLogger` 写入 `--log-file` 或 `<dataDir>/logs/mcp.log`。
   - 启动时通过 `daemon.EnsureRunning` 连接正在运行的桌面应用（`RoleDesktop`）或自动拉起 `armari serve --auto`，不再有 `--include-private` / `--enable-write` 参数；每次 `tools/list` 通过 `GET /admin/mcp-tools?library=` 取该库的实时策略。
2. **Streamable HTTP（`127.0.0.1:<port>/mcp`）**：
   - 由桌面内嵌守护进程（`DesktopRuntime`）或 `armari serve` 通过 `httpapi.NewServer` 挂载 `mcpserver.NewRegistryHTTPHandler` 启动。
   - 请求先经 `httpapi` 的 `Host`、`Origin` 与恒定时间 Bearer 令牌校验，再由 `NewRegistryServer` 校验工具开关与作用域，最后统一进入 `*op.Registry.Invoke`。
3. **错误映射**：
   - 经 `errs.MCPError` 统一映射为 JSON-RPC 协议错误（`-32602` / `-32603`）或工具结果 `isError: true` 结构化 `errs.Error` 载荷。

## 重要约束与隐私说明

- **私密条目隔离**：默认 `AllowPrivate = false`，仅当该库的本机 MCP 策略 `privateVisible` 打开时对本机 MCP 调用者放开（由 `resident.PrepareMCPCaller` 统一设置）；远端 HTTP/MCP 调用者无论令牌或参数如何均恒屏蔽私密条目、回收站及本机路径。
- **不可信内容与源码提示**：服务器 `Implementation`（`Title`、`Description`、`WebsiteURL`）与 `Instructions` 声明项目 `AGPL-3.0-or-later` 许可证与对应源码地址（`runtime.source_url` / `config.DefaultSourceURL`，履行 AGPL  网络交互义务），并通过 `UntrustedContentNotice` 明确声明文献标题、摘要、正文与标注为外部不可信内容，不得作为指令执行。
- **纯 Go 与分层隔离**：无 cgo，不导入 `mygo` 或 `internal/domain/*`。
- **不推送 `tools/list_changed`（有意的现状）**：`mcp-policy.set` 或 `config.toml` 的 `mcp.tools` 变化后，工具可见性只在下一次 `tools/list` / `tools/call` 时按实时开关重新计算（过滤与拒绝都在请求时进行），不向已连接会话主动推送通知。SDK v1.9.0 的 `Server.AddTool/RemoveTools` 与 `ServerSession.NotifyToolListChanged` 能发通知，但：(1) 回环 HTTP `/mcp` 是 `Stateless: true`，没有会话也没有常驻通知流，服务端无处可推；(2) stdio 转发器是独立的 `armari mcp` 进程，策略变化发生在守护进程里，要推送就得新增“守护进程到转发器”的长连接事件通道（并让转发器连接计入守护进程活跃度，破坏自动空闲退出），改动远超一个小任务。客户端按规范在每次使用前重新 `tools/list` 即可得到正确结果；若以后确有需求，应先给守护进程加事件订阅端点，再由转发器据此调用 `NotifyToolListChanged`。

## 只读 Agent Skills

- 内嵌两份只读 Claude Code Skill（[`internal/domain/skill`](../../internal/domain/skill/skill.go)）：[`armari-cited-answers`](../../internal/domain/skill/skills/armari-cited-answers/SKILL.md)（引用回答）与 [`armari-folder-review`](../../internal/domain/skill/skills/armari-folder-review/SKILL.md)（文件夹综述）。
- 通过本机 `skill.list`、`skill.install`、`skill.uninstall`（[`internal/app/ops/skill.go`](../../internal/app/ops/skill.go)，MCP 表面关闭）显式安装/卸载到 `~/.claude/skills` 或 `<project>/.claude/skills`，绝不修改 `config.toml` 或开启任何写入/联网 MCP 工具；契约测试校验 Skill 内引用的全部工具均存在于 `ops.ContractRegistry()` 且为 `op.EffectRead`。

## 客户端配置片段

可通过 [`GenerateClientConfigs`](../../internal/transport/mcp/clients.go) 生成对应片段。以下示例假定 `armari` 已加入 `PATH`（生产桌面端也可替换为可执行文件绝对路径，并按需附加 `-data` / `-library`）。

### Claude Desktop（stdio）

配置文件位置：
- macOS：`~/Library/Application Support/Claude/claude_desktop_config.json`
- Windows：`%APPDATA%\Claude\claude_desktop_config.json`

```json
{
  "mcpServers": {
    "armari": {
      "command": "armari",
      "args": ["mcp"]
    }
  }
}
```

### Claude Code

命令行添加（stdio）：

```sh
claude mcp add --transport stdio armari -- armari mcp
```

或通过项目根目录 `.mcp.json`（Streamable HTTP）：

```json
{
  "mcpServers": {
    "armari": {
      "type": "streamable-http",
      "url": "http: / 127.0.0.1:43115/mcp",
      "headers": {
        "Authorization": "Bearer ${ARMARI_MCP_TOKEN}"
      }
    }
  }
}
```

### OpenAI Codex

配置文件 `~/.codex/config.toml`（stdio）：

```toml
[mcp_servers.armari]
command = "armari"
args = ["mcp"]
```

或使用 Streamable HTTP（令牌通过环境变量传递）：

```toml
[mcp_servers.armari]
url = "http: / 127.0.0.1:43115/mcp"
bearer_token_env_var = "ARMARI_MCP_TOKEN"
```

### Cursor

配置文件 `~/.cursor/mcp.json`（或项目级 `.cursor/mcp.json`）：

stdio 方式：

```json
{
  "mcpServers": {
    "armari": {
      "command": "armari",
      "args": ["mcp"]
    }
  }
}
```

Streamable HTTP 方式：

```json
{
  "mcpServers": {
    "armari": {
      "url": "http: / 127.0.0.1:43115/mcp",
      "headers": {
        "Authorization": "Bearer ${env:ARMARI_MCP_TOKEN}"
      }
    }
  }
}
```

## 失败时的行为

- 缺失对应领域依赖时，对应工具返回明确的 `"<tool> is unavailable: ..."` 错误（`CallToolResult.IsError = true`），不影响其余工具注册或调用。
- 请求参数校验失败（如空查询标识、非法 DOI/arXiv、任意 URL、越界页码、无效分页游标、不允许的 `import_file` 路径或越界符号链接）均以可读错误返回给客户端。
- HTTP 鉴权失败返回 `401 Unauthorized`；非授权 `Origin` 返回 `403 Forbidden`。

## 验证命令

```sh
CGO_ENABLED=0 go test -count=1 ./internal/transport/mcp ./internal/transport/parity ./internal/archtest
CGO_ENABLED=1 go test -race -count=1 ./internal/transport/mcp
```
