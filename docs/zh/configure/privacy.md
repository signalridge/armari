# 隐私与联网模式

armari 默认以 `offline` 模式运行，所有外发 HTTP 客户端在建立连接前都必须先通过统一的出站隐私闸门。

<img src="../../assets/diagrams/privacy-modes-dark.svg#gh-dark-mode-only" alt="armari 出站隐私闸门">
<img src="../../assets/diagrams/privacy-modes-light.svg#gh-light-mode-only" alt="armari 出站隐私闸门">

## 四级联网模式

| 模式 | 本机回环服务（`127.0.0.1` / `localhost`） | 公共学术接口（DOI、arXiv、OpenAlex、OA PDF） | 外部 AI / 云端解析 / 标题检索 |
|---|---|---|---|
| `offline` | 拦截（本地 `file://` Git 同步除外） | 拦截 | 拦截 |
| `no_upstream` | 允许 | 拦截 | 拦截 |
| `identifiers_only` | 允许 | 允许 DOI / arXiv ID 查询与开放获取 PDF 下载 | 拦截 |
| `identifiers_and_title` | 允许 | 允许全部元数据与标题关键词查询 | 当对应功能开关启用时允许 |

需要注意，`no_upstream` 仍放行访问 `127.0.0.1`、`::1` 或 `localhost` 的本地容器（如本机部署的 Ollama、GROBID、Docling、MinerU），而 `offline` 连本机回环网络也会一并拦截。

## 细粒度功能开关

在粗粒度联网模式之外，`config.toml` 的 `[privacy]` 段提供了 7 个布尔开关控制具体出站行为（默认均为 `true`，放开联网模式后只触发仍为开启的开关）：

- `scrape_identifier`：按 DOI 或 arXiv ID 查询元数据。
- `scrape_title`：按标题和作者检索 Crossref、DBLP、OpenAlex 等接口。
- `download_pdf`：仅为具备可靠 OA 凭证或 arXiv ID 的文献下载开放获取 PDF。
- `layout_parse`：将非私密 PDF 发送至已启用的外部版面解析器。
- `embedding`：将非私密文本发送至已启用的外部向量服务。
- `extract`：将非私密文本发送至已启用的外部 LLM 执行结构化抽取。
- `update_check`：向 `runtime.source_url` 检查应用更新。

如希望 Crossref 元数据请求携带礼貌池标识，可填写 `crossref_mailto`。

## 按文献库单独覆盖

你可以把敏感资料库锁定在 `offline`，同时允许常规阅读库按标识符拉取元数据：

```sh
# 全局默认模式
armari privacy set --default-network-mode no_upstream

# 为单个命名库单独放宽
armari -L lab-reading privacy set --library-network-mode identifiers_only
```

随时查看当前全局与分库隐私配置：

```sh
armari privacy get --json
```

## 私密条目与域名批准

无论当前文献库处于何种联网模式，标记为**私密（Private）**的文献始终受到严格隔离：

- 绝不向外部标题查询、标识符补全或引用图谱扩展接口发送该文献的任何标识或标题。
- 绝不发送给任何非本机回环的外部解析器、向量接口或 LLM。
- 同步时默认跳过（除非显式加 `--include-private`），对远程 MCP 会话完全隐藏（本地 MCP 会话需单独通过 `mcp-policy set --private-visible` 放开）。

涉及同步远端、在线探索数据源、RSS 订阅或自定义站点抓取时，还需要在 `device.db` 中记录明确的域名/URL 批准：

```sh
armari approval list
armari approval grant --purpose sync --target-url https://github.com/you/armari-library.git
armari approval revoke --approval-id <approval-id>
```

## 相关页面

- [AI 与解析服务](services.md)：区分本机回环容器与云端接口。
- [MCP 集成](../integrate/mcp.md)：控制单个文献库的 MCP 写入权限与私密条目可见性。
- [多设备同步](../use/sync.md)：私密条目排除与同步批准机制。
