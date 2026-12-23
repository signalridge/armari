<div align="center">

<p>
  <img src="docs/assets/brand/armari-wordmark-dark.svg#gh-dark-mode-only" width="384" height="96" alt="armari">
  <img src="docs/assets/brand/armari-wordmark-light.svg#gh-light-mode-only" width="384" height="96" alt="armari">
</p>

<p><strong>本地优先的文献管理与 PDF 阅读器。</strong></p>

<p>
  <a href="https://signalridge.github.io/armari/zh-cn/">官网</a> ·
  <a href="docs/README.md">文档</a> ·
  <a href="docs/zh/get-started/installation.md">安装</a> ·
  <a href="docs/zh/get-started/quickstart.md">快速上手</a> ·
  <a href="README.md">English</a> ·
  <strong>简体中文</strong> ·
  <a href="README.ja.md">日本語</a>
</p>

<p>
  <img src="docs/assets/screenshots/library-dark.png#gh-dark-mode-only" width="820" alt="armari 深色模式主界面，展示文件夹、标签、文献列表与元数据检查器">
  <img src="docs/assets/screenshots/library-light.png#gh-light-mode-only" width="820" alt="armari 浅色模式主界面，展示文件夹、标签、文献列表与元数据检查器">
  <br><sub>截图为网页版界面，桌面应用布局相同。</sub>
</p>

</div>

armari 把 PDF、元数据、笔记和全文索引保存在本地 SQLite 中。macOS 与 Windows 桌面应用以及无头 Linux 服务均由同一套纯 Go 代码构建，桌面端、CLI、HTTP 和 MCP 共用同一组操作。

## 特性

- **默认离线。** 新建文献库禁止所有出站请求，PDF 解析和全文索引都在本机完成，需要联网时再按来源手动放行。
- **论文级混合检索。** 内置 PDFium（可选本机 GROBID、Docling、MinerU 或 PaddleOCR）将论文解析为结构化文档树与正文，结合 FTS5 关键词与向量检索返回带章节上下文和页码的原文片段。
- **内置阅读器与标注。** 提供白纸和暖暗纸面切换、四色高亮、Markdown 笔记，以及 BibTeX、RIS 和 CSL 引文导出。
- **本地引用图谱。** 在已收录的论文之间查看引用关系、最短路径和引文上下文。
- **分权 MCP 接入。** 为 Claude Code、Codex 等客户端提供只读检索与论文阅读；写入、联网和私密条目默认关闭，按库单独授权。

## 快速开始

macOS 上可用 Homebrew 安装（包含 `armari.app` 与命令行工具 `armari`）：

```sh
brew tap signalridge/tap
brew trust signalridge/tap # 仅当你的 Homebrew 要求先信任第三方 tap
brew install --cask signalridge/tap/armari
```

也可以到 [GitHub Releases](https://github.com/signalridge/armari/releases) 下载对应架构的 `armari_<版本>_darwin_arm64.zip`、`armari_<版本>_darwin_amd64.zip` 或 Windows 安装包，配合 `SHA256SUMS` 校验。当前构建仅做 ad-hoc 签名而未公证，首次打开时请在“系统设置 → 隐私与安全性”点击“仍要打开”，或在终端运行 `xattr -dr com.apple.quarantine /Applications/armari.app`。桌面端要求 macOS 13 及以上（自带 WebKit 不低于 16.2）或 Windows 10 及以上。

Windows（`amd64` / `arm64`）上可用 [Scoop](https://scoop.sh) 安装：

```powershell
scoop bucket add signalridge https://github.com/signalridge/scoop-bucket
scoop install signalridge/armari-app  # 桌面应用（含开始菜单快捷方式）
scoop install signalridge/armari      # 控制台 CLI、服务端与 MCP
```

也可以直接从 [GitHub Releases](https://github.com/signalridge/armari/releases) 下载 `armari_<版本>_windows_<架构>_setup.exe`（NSIS 安装包）、`armari_<版本>_windows_<架构>.exe`（便携桌面版）或 `armari-cli_<版本>_windows_<架构>.exe`。当前 Windows 构建尚未签名，首次直接运行如遇 SmartScreen 提示，点击“更多信息 → 仍要运行”即可。

在 Linux 服务器或容器（`ghcr.io/signalridge/armari` 或 Release 中的 `.tar.gz`）中，先初始化库再启动无头服务：

```sh
armari library init && armari serve
```

## 界面预览

<table>
  <tr>
    <td align="center">
      <img src="docs/assets/screenshots/reader-dark.png#gh-dark-mode-only" width="400" alt="armari 深色模式 PDF 阅读器，显示白纸页面、批注侧栏与高亮">
      <img src="docs/assets/screenshots/reader-light.png#gh-light-mode-only" width="400" alt="armari 浅色模式 PDF 阅读器，显示白纸页面、批注侧栏与高亮">
      <br><sub>PDF 阅读器：目录大纲、批注与纸面明暗切换</sub>
    </td>
    <td align="center">
      <img src="docs/assets/screenshots/search-dark.png#gh-dark-mode-only" width="400" alt="armari 深色模式命令与混合检索面板">
      <img src="docs/assets/screenshots/search-light.png#gh-light-mode-only" width="400" alt="armari 浅色模式命令与混合检索面板">
      <br><sub>命令与混合检索：命中片段可直接跳转到对应页码</sub>
    </td>
  </tr>
</table>

<p align="center">
  <img src="docs/assets/screenshots/graph-dark.png#gh-dark-mode-only" width="820" alt="armari 深色模式引用图谱，展示一篇论文及其 40 个引用邻居">
  <img src="docs/assets/screenshots/graph-light.png#gh-light-mode-only" width="820" alt="armari 浅色模式引用图谱，展示一篇论文及其 40 个引用邻居">
  <br><sub>本地引用图谱：按发表年份着色，右侧可查看相邻文献与引用上下文</sub>
</p>

## 架构

所有入口统一经 `app` 层的操作注册表调度，依赖严格按 `transport` → `app` → `domain` → `platform` 单向向下，全程无 cgo。

<p align="center">
  <img src="docs/assets/diagrams/architecture-dark.svg#gh-dark-mode-only" width="820" alt="armari 四层架构：Desktop、CLI、HTTP 与 MCP 四个入口经 op.Registry 和 resident 宿主向下路由至领域包与 SQLite（深色）">
  <img src="docs/assets/diagrams/architecture-light.svg#gh-light-mode-only" width="820" alt="armari 四层架构：Desktop、CLI、HTTP 与 MCP 四个入口经 op.Registry 和 resident 宿主向下路由至领域包与 SQLite（浅色）">
</p>

## MCP

为 Claude Code 添加 stdio MCP 服务（会自动连接运行中的桌面端或拉起守护进程）：

```sh
claude mcp add --transport stdio armari -- armari mcp
```

或在 OpenAI Codex 的 `~/.codex/config.toml` 中加入：

```toml
[mcp_servers.armari]
command = "armari"
args = ["mcp"]
```

## 文档

| 文档 | 内容说明 |
| --- | --- |
| [文档索引](docs/README.md) | 简体中文、English、日本語全部分类文档导航 |
| [安装指南](docs/zh/get-started/installation.md) & [快速上手](docs/zh/get-started/quickstart.md) | 安装方式、创建文献库、导入 PDF 与检索 |
| [操作与工具参考](docs/zh/reference/operations.md) | 自动生成的 CLI 子命令、MCP 工具与退出码参考 |
| [架构说明](docs/architecture.md) & [子系统](docs/subsystems/README.md) | 四层架构、包边界与子系统实现细节 |
| [贡献指南](CONTRIBUTING.md) | 从源码构建、测试校验、代码约定与文档生成 |
| [安全策略](SECURITY.md) | 安全漏洞上报方式与受支持版本策略 |
| [变更日志](CHANGELOG.md) | 各版本发布说明与变更历史 |

## 致谢

armari 的设计与实现借鉴并得益于生态中的多个项目与基础组件：

- **文献管理与阅读工作流：** paperlib、Zotero、Lattice。
- **记忆与检索：** gbrain、hindsight。
- **视觉设计：** Tolaria。**常驻进程与 CLI：** magpie。
- **核心运行时与渲染依赖：** [mygo](https://github.com/egoist/mygo)、PDFium / `@embedpdf`、[citeproc-go](https://github.com/signalridge/citeproc-go) 与 [River](https://github.com/riverqueue/river)。

## 许可证

采用 [AGPL-3.0-or-later](LICENSE) 许可协议。第三方依赖与归属声明见 [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)。
