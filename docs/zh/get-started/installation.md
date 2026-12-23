# 安装指南

armari 支持在 macOS、Windows 和 Linux 上运行，或通过容器镜像启动无头服务。桌面端与无头版本来自同一套代码；预构建发布包涵盖 macOS 桌面端（`arm64`、`amd64`）、Windows 桌面端与控制台 CLI（`amd64`、`arm64`）以及无头 Linux（`amd64`、`arm64`）。

## 系统要求

- **macOS 桌面应用**：macOS 13 Ventura 或更高版本；WebView 界面依赖 Safari/WebKit 16.2+（需要 `:has`、`@container` 与 `color-mix` 支持）。
- **Windows 桌面与 CLI**：Windows 10/11（`amd64` 或 `arm64`），桌面端需要 Microsoft Edge WebView2 运行时（Windows 11 默认预装）。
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

## Windows

### Scoop

```powershell
scoop bucket add signalridge https://github.com/signalridge/scoop-bucket
scoop install signalridge/armari-app  # 桌面应用（含开始菜单快捷方式）
scoop install signalridge/armari      # 控制台 CLI、服务端与 MCP（自动加入 PATH）
```

通过 Scoop 安装可直接使用 `scoop update *` 升级，且不会带浏览器 MOTW 标记，通常不会触发 SmartScreen 拦截。

### 安装包与单文件下载

从 [GitHub Releases](https://github.com/signalridge/armari/releases) 下载对应架构（`amd64` 或 `arm64`）的文件及 `SHA256SUMS`：

- `armari_<version>_windows_<arch>_setup.exe`：用户级 NSIS 安装包，含开始菜单快捷方式与卸载入口。
- `armari_<version>_windows_<arch>.exe`：便携单文件桌面应用（GUI 子系统，无黑框）。
- `armari-cli_<version>_windows_<arch>.exe`：控制台二进制，供终端 CLI、`armari serve` 与 `armari mcp` 使用。

在 PowerShell 中校验 SHA-256：

```powershell
Get-FileHash armari_<version>_windows_amd64_setup.exe -Algorithm SHA256
```

当前 Windows 构建尚未进行 Authenticode 代码签名，直接运行浏览器下载的 `.exe` 可能弹出 SmartScreen 提示；核对 `SHA256SUMS` 或 `gh attestation verify` 后，点击**更多信息 > 仍要运行**即可。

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

## 验证下载产物

每个发布版本都会提供 `SHA256SUMS` 与 GitHub OIDC 构建来源证明（`gh attestation verify`）：

```sh
# 校验和（macOS 请使用 shasum -a 256）
sha256sum -c SHA256SUMS --ignore-missing

# 构建来源证明（压缩包、安装包或 OCI 镜像）
gh attestation verify armari_<version>_linux_amd64.tar.gz --repo signalridge/armari
gh attestation verify armari_<version>_darwin_arm64.zip --repo signalridge/armari
gh attestation verify oci://ghcr.io/signalridge/armari:<version> --repo signalridge/armari
```

## 升级

数据库结构变更会通过带编号的前向迁移自动完成，并在升级前于 `armari.db` 同目录自动写出备份（`armari.db.pre-v<N>-to-v<M>.bak`）。

备份是整个数据库的副本，请至少预留与数据库同样大小的磁盘空间。文献库较大时，更新后第一次启动会慢一些：默认文献库在窗口打开前升级，其他文献库在后台升级，完成前显示“升级中…”。确认文献库无误后，可以删除 `.bak` 文件。

```sh
# macOS (Homebrew)
brew upgrade --cask armari

# Windows (Scoop)
scoop update armari-app armari

# 容器镜像
docker pull ghcr.io/signalridge/armari:latest
```

升级前请先退出正在运行的桌面应用（或执行 `armari daemon stop`）。

## 卸载

通过对应的包管理器移除应用或二进制（`brew uninstall --cask armari`、`scoop uninstall armari-app armari`，或删除 `/usr/local/bin/armari`）。文献库、数据库和配置文件不会被删除；如需彻底清理本地数据，请按[文件布局](../reference/files.md)删除 `config.toml`、`dataDir` 与 `libraryDir`。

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
