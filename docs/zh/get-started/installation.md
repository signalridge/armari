# 安装指南

armari 支持在 macOS、Linux 上运行，或通过容器镜像启动无头服务。桌面端与无头版本来自同一套代码；预构建发布包涵盖 macOS 桌面端（`arm64`、`amd64`）以及无头 Linux（`amd64`、`arm64`）。

## 系统要求

- **macOS 桌面应用**：macOS 12 Monterey 或更高版本；WebView 界面依赖 Safari/WebKit 16.2+（需要 `:has`、`@container` 与 `color-mix` 支持）。
- **Linux 无头二进制**：`amd64` 或 `arm64`（纯 Go `CGO_ENABLED=0` 构建，无需 C 编译器即可运行）。
- **本地文件系统**：SQLite 数据目录必须放在本地磁盘。默认拒绝 NFS、SMB、CIFS、9p、sshfs 等网络挂载目录，以免并发加锁损坏数据库。

## macOS

### Homebrew cask

```sh
brew tap signalridge/tap
brew trust signalridge/tap
brew install --cask signalridge/tap/armari
```

如本机 Homebrew 配置了第三方 tap 信任校验，请先执行 `brew trust`。该 cask 会将 `armari.app` 安装到 `/Applications`，把内含的 `armari` CLI 软链入 `PATH`，并在安装后自动清除隔离属性（quarantine）。

### 手动下载

1. 从 [GitHub Releases](https://github.com/signalridge/armari/releases) 下载 `armari_<version>_darwin_arm64.zip`（Apple Silicon）或 `armari_<version>_darwin_amd64.zip`（Intel）以及 `SHA256SUMS`。
2. 校验校验和：

```sh
shasum -a 256 -c SHA256SUMS --ignore-missing
```

3. 解压并将 `armari.app` 拖入 `/Applications`。

预构建包采用临时签名（ad-hoc），未经过 Apple Developer 公证，首次打开时 Gatekeeper 会拦截。可通过以下任一方式放行：

- 打开**系统设置 > 隐私与安全性**，在 armari 提示旁点击**仍要打开**。
- 或在终端中执行：

```sh
xattr -dr com.apple.quarantine /Applications/armari.app
```

手动安装后如需使用命令行，请将 `/Applications/armari.app/Contents/MacOS` 加入 `PATH`，或把其中的 `armari` 软链接到 `~/.local/bin`。

## Linux 无头二进制

1. 从 [GitHub Releases](https://github.com/signalridge/armari/releases) 下载 `armari_<version>_linux_amd64.tar.gz` 或 `armari_<version>_linux_arm64.tar.gz` 及 `SHA256SUMS`。
2. 校验并安装：

```sh
sha256sum -c SHA256SUMS --ignore-missing
tar xzf armari_<version>_linux_amd64.tar.gz
install -m 755 armari_<version>_linux_amd64/armari /usr/local/bin/armari
armari --version
```

Linux 单文件即包含 CLI、无头服务（`armari serve`）、MCP 服务（`armari mcp`）以及内嵌 Web UI。

## 容器镜像（GHCR）

GitHub Container Registry 提供多架构（`linux/amd64`、`linux/arm64`）非 root 容器镜像（UID/GID `65532:65532`）：

```sh
docker pull ghcr.io/signalridge/armari:latest
```

镜像将持久化数据放在 `/var/lib/armari`，默认设定 `ARMARI_DATA_DIR=/var/lib/armari/data` 和 `ARMARI_LIBRARY_DIR=/var/lib/armari/library`。关于初始化与 systemd/Compose 部署，请参阅[无头服务端](../integrate/server.md)。

## 从源码构建

准备环境：

- Go 1.27 或更高版本（全程 `CGO_ENABLED=0`，无需 C 工具链）。
- [Bun](https://bun.sh)（用于前端依赖、类型检查及 `mygo-cli` 桌面端打包）。

```sh
git clone https://github.com/signalridge/armari
cd armari
bun install --frozen-lockfile
```

编译 macOS 桌面应用（`build/darwin-<arch>/armari.app`，例如 `build/darwin-arm64/armari.app`）或无头二进制（`build/armari`）：

```sh
make build            # 构建桌面应用
make build-headless   # 构建内嵌 Web UI 的无头二进制
```

## 首次初始化

在桌面端首次启动 `armari.app` 会弹出初始化向导，引导设置默认联网模式、库名称与附件目录（默认 `~/armari`）。

在无头 Linux 或纯命令行环境下，启动 `armari serve` 前请先初始化库并自检：

```sh
armari library init
armari doctor
```

如需终端命令补全，可按当前 Shell 导出补全脚本：

```sh
armari completion zsh > ~/.zfunc/_armari
armari completion bash > ~/.local/share/bash-completion/completions/armari
armari completion fish > ~/.config/fish/completions/armari.fish
```

接下来请阅读[快速上手](quickstart.md)导入第一篇论文。
