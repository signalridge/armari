# MCP 集成

通过标准输入输出（`stdio`）或 Streamable HTTP 将 AI 编程助手和桌面代理连接到你的 armari 文献库。

<img src="../../assets/diagrams/mcp-sequence-dark.svg#gh-dark-mode-only" alt="armari MCP stdio 调用时序：客户端经 armari mcp 与本地常驻守护进程通过 Unix Socket 连接并由 op.Registry 调度">
<img src="../../assets/diagrams/mcp-sequence-light.svg#gh-light-mode-only" alt="armari MCP stdio 调用时序：客户端经 armari mcp 与本地常驻守护进程通过 Unix Socket 连接并由 op.Registry 调度">

## Stdio 与 Streamable HTTP 对比

- **Stdio（`armari mcp`）**：由客户端拉起 `armari mcp` 子进程，经本地 Unix Socket 连接到正在运行的 armari 宿主（必要时自动拉起无窗口守护进程）。无需配置 HTTP 端口或 Bearer Token；如需查看日志请传 `--log-file`，因为 stdout 专门用于 MCP 协议传输。
- **Streamable HTTP（`http://127.0.0.1:43115/mcp`）**：适合需要通过 HTTP 连接本地常驻服务的工具。监听绑定回环地址（`127.0.0.1` 或 `::1`），并校验存放在 `mcp_http_token` 密钥槽（或 `ARMARI_SECRET_MCP_HTTP_TOKEN`）中的 `Authorization: Bearer` 令牌。

开启本地 HTTP MCP 并设置访问令牌：

```sh
armari config set mcp.http_enabled=true
armari secret set --slot mcp_http_token --value "<your-token>"
armari daemon restart
```

推荐在客户端配置文件中引用环境变量 `ARMARI_MCP_TOKEN`，不要把明文令牌直接写进项目仓库的 JSON 文件。

## 常见客户端配置

### Claude Code

从终端添加 stdio MCP：

```sh
claude mcp add --transport stdio armari -- armari mcp
```

如需指定命名文献库：

```sh
claude mcp add --transport stdio armari -- armari mcp -L my-library
```

使用 Streamable HTTP 时，在项目根目录添加 `.mcp.json`：

```json
{
  "mcpServers": {
    "armari": {
      "type": "streamable-http",
      "url": "http://127.0.0.1:43115/mcp",
      "headers": {
        "Authorization": "Bearer ${ARMARI_MCP_TOKEN}"
      }
    }
  }
}
```

### Claude Desktop

在 macOS 的 `~/Library/Application Support/Claude/claude_desktop_config.json` 或 Windows 的 `%APPDATA%\Claude\claude_desktop_config.json` 中添加：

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

### OpenAI Codex

在 `~/.codex/config.toml` 中任选以下一种接入方式：

```toml
# Stdio（本地工作站推荐）
[mcp_servers.armari]
command = "armari"
args = ["mcp"]
```

```toml
# Streamable HTTP
[mcp_servers.armari]
url = "http://127.0.0.1:43115/mcp"
bearer_token_env_var = "ARMARI_MCP_TOKEN"
```

### Cursor

在 `~/.cursor/mcp.json`（或仓库内 `.cursor/mcp.json`）中添加：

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

若在 Cursor 中改用 Streamable HTTP，请配置 `"url": "http://127.0.0.1:43115/mcp"` 与 `"Authorization": "Bearer ${env:ARMARI_MCP_TOKEN}"`。

## 工具权限与安全边界

36 个只读文献库工具默认全部开启，覆盖检索（`search_papers`、`search_passages`）、读取元数据与全文（`get_paper`、`get_fulltext`、`list_notes`、`list_annotations`）、引用排版与核对（`format_citations`、`export_citations`、`check_citations`）以及引用图谱查询（`get_graph`、`find_graph_paths`、`list_references`）。

所有写入、导入与外发网络工具默认处于关闭状态。要为本地 MCP 客户端授权写入某个文献库，需开启两道开关：

1. 在该文献库的本地 MCP 策略中启用写入权限（可同时放行本地导入目录或私密条目可见性）：

```sh
armari mcp-policy get
armari mcp-policy set --write-enabled --add-import-dirs ~/Downloads/papers
```

2. 在 `config.toml` 的 `[mcp.tools]` 中显式启用对应工具：

```toml
[mcp.tools]
import_file = true
create_note = true
apply_tags = true
```

涉及本地文件系统的工具（`import_file`、`import_zotero`、`export_pdf_annotations`、`import_pdf_annotations`）以及 `add_to_collection`、`remove_from_collection`、`create_note`、`apply_tags` 仅允许本机连接调用。经由无头服务 `/mcp` 接入的远程 MCP 会话无法调用这些本机限定（`localOnly`）工具，也看不到私密文献。

## 常见连接问题

- **客户端提示找不到 `armari`**：GUI 应用通常不会继承终端 Shell 的自定义 `PATH`，请将 `command` 改为绝对路径（如 `/opt/homebrew/bin/armari` 或 `~/.local/bin/armari`）。
- **`43115` 端口拒绝连接**：检查 `config.toml` 中是否已设 `mcp.http_enabled = true`，重启守护进程（`armari daemon restart`），再运行 `armari daemon status --json` 确认监听状态。
- **写入工具返回 `policyDenied`**：确认同时满足目标库已执行 `armari mcp-policy set --write-enabled` 且 `[mcp.tools]` 中对应工具为 `true`。

## 相关页面

- [CLI 自动化](cli.md)：直接在脚本中调用同等操作与 JSON 输出。
- [无头服务端](server.md)：通过 OAuth 2.1 或带作用域令牌将 `/mcp` 暴露到远程网络。
- [隐私设置](../configure/privacy.md)：控制 MCP 工具及远程会话可读取的数据范围。
