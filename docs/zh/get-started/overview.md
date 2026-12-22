# 概览

armari 是一款本地优先的文献管理工具，以单一可执行文件提供 macOS 与 Windows 桌面应用、命令行工具、MCP 服务以及无头 Linux 服务端。

PDF 文件、批注、笔记和全文索引均保存在本地 SQLite 数据库与受管附件目录中。新建文献库默认处于 `offline`（离线）模式，在用户显式启用元数据抓取、在线检索或外部服务前，不会发起任何外发网络请求。

<img src="../../assets/diagrams/ingest-pipeline-dark.svg#gh-dark-mode-only" alt="armari 入库与检索流水线">
<img src="../../assets/diagrams/ingest-pipeline-light.svg#gh-light-mode-only" alt="armari 入库与检索流水线">

## 核心能力

- 导入 PDF、DOI、arXiv ID、PMID、BibTeX、RIS、EndNote、CSL-JSON 以及 Zotero 7 文献库。
- 默认通过内置 PDFium WebAssembly 工作线程在本地解析 PDF，也可按需转发至 GROBID、Docling、MinerU 或 PaddleOCR。
- 将摘要、笔记、批注和正文解析写入 SQLite FTS5 与论文级 int8 向量索引，支持关键词、语义及混合检索。
- 内置基于 WASM 的 PDF 阅读器，支持高亮、下划线、区域截图、便签笔记及系统 CJK 回退字体渲染。
- 自动生成稳定的引用键，基于 CSL 1.0.2（`apa`、`gb-t-7714-2015`、`ieee`、`chicago-author-date`）格式化参考文献，并支持 BibTeX、BibLaTeX、RIS 与 CSL-JSON 导出，也可添加自己的 CSL 样式。
- 从解析出的参考文献构建本地引用图谱，并在用户批准后通过 OpenAlex 或 Semantic Scholar 进行一跳联网扩展。

## 单一二进制，四种使用方式

所有入口共享同一个常驻宿主进程与操作注册表。

| 形态 | 入口 | 用途 |
|---|---|---|
| 桌面端 | `armari`（macOS、Windows） | 原生 WebView 工作区、快速粘贴（Quick Paste）悬浮窗、菜单栏托盘 |
| CLI | `armari <noun> <verb>` | 基于本地 Unix Socket 的轻量客户端；需要时自动拉起无窗口守护进程 |
| MCP 服务 | `armari mcp` 或 `/mcp` | 面向 Claude Code、Claude Desktop、OpenAI Codex、Cursor 的 Stdio 与 Streamable HTTP 工具 |
| 无头服务端 | `armari serve` | 常驻服务，提供 `/api/v1/*` HTTP 接口、内嵌 Web UI、OAuth 2.1 与 WebAuthn 通行密钥 |

## 隐私边界

每一次外发 HTTP 请求都会先经过默认关闭（fail-closed）的隐私闸门：

<img src="../../assets/diagrams/privacy-modes-dark.svg#gh-dark-mode-only" alt="armari 出站隐私闸门">
<img src="../../assets/diagrams/privacy-modes-light.svg#gh-light-mode-only" alt="armari 出站隐私闸门">

- 新建文献库默认模式为 `offline`。
- 标记为“私密”（Private）的文献绝不会出现在外发元数据查询、引用图谱扩展、非本机回环解析器或远程 MCP 响应中。
- 密钥存放在操作系统钥匙串、环境变量、systemd 凭据或仅所有者可读写的 `0600` 密钥文件中，不写入 SQLite 或 `config.toml`。

## 当前状态

armari 目前处于 1.0 之前的开发阶段，采用 `AGPL-3.0-or-later` 协议开源。后续版本的数据库结构变更采用带自动备份的前向增量迁移，启动或恢复旧版备份时会自动完成升级。

## 下一步

- [安装指南](installation.md)：在 macOS、Linux、Docker 上安装或从源码编译。
- [快速上手](quickstart.md)：完成首次 PDF 导入、检索、批注与引用导出。
- [隐私设置](../configure/privacy.md)：了解四种联网模式与域名批准机制。
- [MCP 集成](../integrate/mcp.md)：将文献库接入 Claude Code、Codex 或 Cursor。
