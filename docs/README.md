# armari documentation

Documentation is organized by audience and available in English, Simplified Chinese, and Japanese.

| Language | Start here | Reference |
|---|---|---|
| English | [Overview](en/get-started/overview.md) · [Quickstart](en/get-started/quickstart.md) | [CLI](en/reference/cli.md) · [Operations](en/reference/operations.md) · [Environment](en/reference/environment.md) · [Files](en/reference/files.md) |
| 简体中文 | [概览](zh/get-started/overview.md) · [快速上手](zh/get-started/quickstart.md) | [命令行](zh/reference/cli.md) · [操作与 CLI 参考](zh/reference/operations.md) · [环境变量](zh/reference/environment.md) · [文件布局](zh/reference/files.md) |
| 日本語 | [概要](ja/get-started/overview.md) · [クイックスタート](ja/get-started/quickstart.md) | [CLI](ja/reference/cli.md) · [操作・CLI リファレンス](ja/reference/operations.md) · [環境変数](ja/reference/environment.md) · [ファイル構成](ja/reference/files.md) |

## For users

| Topic | English | 简体中文 | 日本語 |
|---|---|---|---|
| Install & setup | [Installation](en/get-started/installation.md) | [安装](zh/get-started/installation.md) | [インストール](ja/get-started/installation.md) |
| Quickstart & troubleshooting | [Quickstart](en/get-started/quickstart.md) · [Troubleshooting](en/get-started/troubleshooting.md) | [快速上手](zh/get-started/quickstart.md) · [故障排查](zh/get-started/troubleshooting.md) | [クイックスタート](ja/get-started/quickstart.md) · [トラブルシューティング](ja/get-started/troubleshooting.md) |
| Library & import | [Library](en/use/library.md) | [文献库与导入](zh/use/library.md) | [ライブラリとインポート](ja/use/library.md) |
| PDF reader & annotations | [Reader](en/use/reader.md) | [阅读与标注](zh/use/reader.md) | [リーダーと注釈](ja/use/reader.md) |
| Keyword & semantic search | [Search](en/use/search.md) | [检索](zh/use/search.md) | [検索](ja/use/search.md) |
| Citations, CSL & paper cards | [Citations](en/use/citations.md) | [引用与导出](zh/use/citations.md) | [引用とエクスポート](ja/use/citations.md) |
| Citation graph | [Citation graph](en/use/graph.md) | [引用图谱](zh/use/graph.md) | [引用グラフ](ja/use/graph.md) |
| Discovery & subscriptions | [Discover & subscriptions](en/use/discover-and-subscriptions.md) | [在线发现与订阅](zh/use/discover-and-subscriptions.md) | [文献検索と購読](ja/use/discover-and-subscriptions.md) |
| Multi-device sync | [Sync](en/use/sync.md) | [多设备同步](zh/use/sync.md) | [マルチデバイス同期](ja/use/sync.md) |
| Settings & shortcuts | [Settings](en/configure/settings.md) | [设置与快捷键](zh/configure/settings.md) | [設定とショートカット](ja/configure/settings.md) |
| Storage & credentials | [Storage & secrets](en/configure/storage-and-secrets.md) | [存储与凭据](zh/configure/storage-and-secrets.md) | [ストレージと認証情報](ja/configure/storage-and-secrets.md) |
| Parsers, embeddings & LLMs | [External services](en/configure/services.md) | [解析器与模型服务](zh/configure/services.md) | [パーサーとモデル設定](ja/configure/services.md) |
| Privacy & network modes | [Privacy](en/configure/privacy.md) | [隐私与离线模式](zh/configure/privacy.md) | [プライバシーとオフライン設定](ja/configure/privacy.md) |

## For integrators

| Topic | English | 简体中文 | 日本語 |
|---|---|---|---|
| Model Context Protocol | [MCP](en/integrate/mcp.md) | [MCP 接入](zh/integrate/mcp.md) | [MCP 連携](ja/integrate/mcp.md) |
| Command-line automation | [CLI guide](en/integrate/cli.md) | [CLI 使用指南](zh/integrate/cli.md) | [CLI ガイド](ja/integrate/cli.md) |
| Headless server & remote access | [Server mode](en/integrate/server.md) | [无界面服务器与远程访问](zh/integrate/server.md) | [ヘッドレスサーバーとリモートアクセス](ja/integrate/server.md) |
| CLI command reference | [CLI reference](en/reference/cli.md) · [Operations](en/reference/operations.md) | [命令行参考](zh/reference/cli.md) · [操作参考](zh/reference/operations.md) | [CLI リファレンス](ja/reference/cli.md) · [操作一覧](ja/reference/operations.md) |
| Environment & disk layout | [Environment](en/reference/environment.md) · [Files](en/reference/files.md) | [环境变量](zh/reference/environment.md) · [文件布局](zh/reference/files.md) | [環境変数](ja/reference/environment.md) · [ファイル構成](ja/reference/files.md) |

## For contributors

- [Contributor guide](../AGENTS.md) & [Contributing](../CONTRIBUTING.md): build commands, dependency rules, and generated files.
- [Security policy](../SECURITY.md): vulnerability reporting and supported versions.
- [Architecture](architecture.md): directory layout, package boundaries, and where new code goes.
- [Code standards](code-standards.md): review checklist, testing rules, and repository hygiene checks.
- [Subsystem references](subsystems/README.md): per-package design notes and invariants.
- [Release process](release.md): release workflow, artifact verification, and Homebrew tap updates.
- [Local acceptance tests](acceptance.md): end-to-end verification in isolated local environments.
