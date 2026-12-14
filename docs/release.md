# 发布流程

发布产物：Linux `amd64` / `arm64` 无头 tar 包、macOS `arm64` / `amd64` 桌面应用 zip（**未签名、未公证**，见下文“桌面包签名策略”）、Windows `amd64` / `arm64` 桌面单文件 `.exe` / NSIS 安装包 `_setup.exe` / 控制台 CLI `armari-cli_*.exe`（**未签名**）、`SHA256SUMS`、源码 SPDX SBOM，多架构非 root 容器镜像（GHCR），Homebrew cask（`signalridge/homebrew-tap`），Scoop bucket（`signalridge/scoop-bucket`），以及 WinGet 清单。由 [`.github/workflows/release.yml`](../.github/workflows/release.yml) 与 [`.github/workflows/winget.yml`](../.github/workflows/winget.yml) 构建与同步。

## 发一个版本

支持两种发版方式：

### 方式 A：Release Please 自动发版（推荐，与 `mare` 一致）

1. 合并带 Conventional Commits 标题的提交（如 `feat: ...`、`fix: ...`）到 `main`（PR 会由 [`.github/workflows/pr-title.yml`](../.github/workflows/pr-title.yml) 给出非阻断提示）。
2. [`.github/workflows/release-please.yml`](../.github/workflows/release-please.yml) 自动维护一个 `chore: release X.Y.Z` PR，更新 `CHANGELOG.md`、`.release-please-manifest.json` 和 `mygo.config.ts` 中的版本号。
3. 审核并合并该 PR 后，`release-please` 自动创建 `vX.Y.Z` 标签与草稿 Release；配置了 `GH_PAT` 后会自动触发 `Release` 工作流，上传全部构建产物并发布该 Release，同时自动更新 `homebrew-tap` 和 `scoop-bucket`。

### 方式 B：手动打 tag 或 `workflow_dispatch`

1. 确认 `main` 的 CI 全绿。
2. 在 `main` 上打带注释的 `v*` 标签并推送（版本号为语义化版本，预发布加后缀，如 `v0.2.0-rc.1`）：

   ```sh
   git tag -a v0.2.0 -m "armari v0.2.0"
   git push origin v0.2.0
   ```

   也可以在 GitHub Actions 的 `Release` 工作流点击 `Run workflow`：不填 `tag` 为演练（仅构建校验，不发布）；填入已有 `v*` 标签（如 `v0.1.4`）则会重新构建并发布该标签。

3. 工作流按顺序执行：
   - `verify`：`make release-check`（`make check` + 开源许可证审计），标签必须是合法语义化版本。
   - `tarballs`：`scripts/release-tarballs.sh`（`CGO_ENABLED=0`、`-trimpath`、`-buildvcs=false`，`-X main.appVersion=<版本>`；GNU tar 固定排序/时间戳/属主，`gzip -n`），生成 `armari_<版本>_linux_{amd64,arm64}.tar.gz`、`SHA256SUMS`、SPDX SBOM，并为 tar 包生成构建来源证明。
   - `desktop-macos`（`macos-latest`，`arm64` 与 `amd64` 两个矩阵项；mygo 纯 Go 交叉编译，不需要 Intel 机器）：通过 `MYGO_LDFLAGS="-X main.appVersion=<版本>"` 与 `bun run build -- -platform darwin/<arch> -skip-dmg -version <版本>` 得到 ad-hoc 签名的 `armari.app`，在宿主机架构上校验 `armari --version` 等于目标版本，再由 `scripts/release/package-macos.sh` 用 `ditto -c -k` 打成 `armari_<版本>_darwin_{arm64,amd64}.zip` 并写出校验和片段 `SHA256SUMS.darwin_<arch>`，同样生成构建来源证明。只发 zip，不发 `.dmg`：CI 与本机都出现过 `hdiutil` “Device not configured”，不稳定。
   - `desktop-windows`（`ubuntu-latest`，`amd64` 与 `arm64` 两个矩阵项；纯 Go + NSIS 交叉编译）：通过 `bun run build -- -platform windows/<arch> -version <版本>` 产出桌面 GUI 单文件 `armari.exe`（`-H=windowsgui`，含图标与 DPI manifest）和 NSIS 安装包，再另编一份控制台二进制 `armari-cli.exe`（保留标准输出与内嵌 Web UI，供 PowerShell/MCP/守护进程使用）；由 `scripts/release/package-windows.sh` 规范命名为 `armari_<版本>_windows_<arch>.exe`、`armari_<版本>_windows_<arch>_setup.exe`、`armari-cli_<版本>_windows_<arch>.exe` 并写出 `SHA256SUMS.windows_<arch>` 与构建来源证明。
   - `windows-check`（`windows-latest` + `windows-11-arm`）：发布前在真实 Windows x64 与 ARM64 Runner 上校验三个文件的 SHA256 与 PE 头，并运行 `armari-cli --version`、`library init`、`doctor` 冒烟验证。
   - `image`：`docker buildx` 构建 `linux/amd64,linux/arm64`，推送到 `ghcr.io/<owner>/armari`，带 OCI 标签、BuildKit provenance 与 SBOM，并生成镜像来源证明。标签：`X.Y.Z`；稳定版另加 `X.Y`、`X`、`latest`（预发布不动 `latest`）。
   - `release`：把各作业的 `SHA256SUMS` 片段（Linux、macOS、Windows）合并为一个 `SHA256SUMS`，`gh release create --verify-tag --generate-notes`，附上全部资产；带 `-` 的版本标为预发布。
   - `homebrew`（仅正式版标签，预发布跳过；尽力而为，失败不影响发布）：用 `scripts/release/gen-cask.sh` 把 [`packaging/homebrew/armari.rb.tmpl`](../packaging/homebrew/armari.rb.tmpl) 渲染成 `Casks/armari.rb`（版本、两种架构的 URL 与 sha256），用 `HOMEBREW_TAP_TOKEN` 推送到 `signalridge/homebrew-tap`。没有该密钥时输出 `::notice::` 并跳过，渲染结果作为工作流产物 `homebrew-cask` 上传，可手动提交。
   - `windows-packages`（仅正式版标签，预发布跳过；尽力而为）：用 `scripts/release/gen-scoop.sh` 渲染 `armari-app.json`（桌面应用）与 `armari.json`（CLI），用 `SCOOP_BUCKET_TOKEN`（回退 `HOMEBREW_TAP_TOKEN`）推送到 `signalridge/scoop-bucket`；同时用 `scripts/release/gen-winget.sh` 渲染 `signalridge.armari` 与 `signalridge.armari.CLI` 的 WinGet 1.10.0 清单并上传为工作流产物 `winget-manifests`。首次上架 `microsoft/winget-pkgs` 后，[`.github/workflows/winget.yml`](../.github/workflows/winget.yml) 会在配置 `WINGET_TOKEN` 时每日自动检查并通过 `wingetcreate update` 提更新 PR。

手动运行 `Release` 工作流（workflow_dispatch）是演练：跑完整验证、构建 tar 包、macOS 应用和镜像（不推送、不登录 GHCR、不创建 Release、不更新 tap）。

本地可用 `make dist-headless VERSION=0.2.0` 复现 tar 包（输出到 `build/release/`；macOS 的 bsdtar 无法排序条目，逐字节可复现以 CI 的 GNU tar 为准）。

## 桌面包签名策略

当前没有 Apple Developer 账号或 Windows Authenticode 代码签名证书，macOS 与 Windows 桌面产物均以**未签名 / 未公证**形式发布，并附带 GitHub OIDC 构建来源证明（`gh attestation verify`）：

- **macOS**：仅做 mygo 的 ad-hoc 签名。Homebrew 安装时 cask 的 `postflight` 会去掉隔离属性；手动下载 zip 的用户需在“系统设置 → 隐私与安全性”点“仍要打开”，或执行 `xattr -dr com.apple.quarantine /Applications/armari.app`。
- **Windows**：浏览器直接下载 `.exe` 或 `_setup.exe` 首次运行可能触发 SmartScreen 提示，点“更多信息 → 仍要运行”即可；通过 Scoop 安装（`scoop install signalridge/armari-app`）不带浏览器 MOTW 标记，通常不会触发 SmartScreen。

## 需要的权限与密钥

可选的自建密钥：
- `GH_PAT`：推荐统一配置（与 `signalridge/mare` 相同名称），对 `signalridge/armari`（`contents: write`、`pull-requests: write`）、`signalridge/homebrew-tap`（`contents: write`）与 `signalridge/scoop-bucket`（`contents: write`）具备权限的 PAT；配置后 `Release Please` 合并自动触发完整发版，并一步同步 Homebrew 与 Scoop。
- `HOMEBREW_TAP_TOKEN`：可选，单独覆盖 `signalridge/homebrew-tap`（未配时回退 `GH_PAT`）。
- `SCOOP_BUCKET_TOKEN`：可选，单独覆盖 `signalridge/scoop-bucket`（未配时依次回退 `HOMEBREW_TAP_TOKEN`、`GH_PAT`）。
- `WINGET_TOKEN`：可选，具有 `public_repo` 权限、对应账号已 fork `microsoft/winget-pkgs` 的经典 PAT，供 [`.github/workflows/winget.yml`](../.github/workflows/winget.yml) 自动提交 WinGet 更新 PR。

其余全部使用内置 `GITHUB_TOKEN` 与 OIDC：

| 作业 | permissions |
|---|---|
| `verify` | `contents: read` |
| `tarballs` | `contents: read`、`id-token: write`、`attestations: write` |
| `desktop-macos` | `contents: read`、`id-token: write`、`attestations: write` |
| `desktop-windows` | `contents: read`、`id-token: write`、`attestations: write` |
| `windows-check` | `contents: read` |
| `image` | `contents: read`、`packages: write`、`id-token: write`、`attestations: write` |
| `release` | `contents: write` |
| `homebrew` / `windows-packages` | `contents: read`（推送 tap/bucket 用对应 PAT） |

仓库设置要求：Actions 允许创建并批准的工作流使用 `GITHUB_TOKEN` 写包；首次推送后在 GHCR 把包可见性改为 public（如需公开拉取）；私有仓库使用来源证明需要 GitHub Enterprise Cloud。

## 验证产物

```sh
# tar 包与 macOS zip：校验和与来源证明（macOS 用 shasum -a 256 -c）
sha256sum -c SHA256SUMS --ignore-missing
gh attestation verify armari_0.2.0_linux_amd64.tar.gz --repo signalridge/armari
gh attestation verify armari_0.2.0_darwin_arm64.zip --repo signalridge/armari

# 镜像：来源证明与双架构
gh attestation verify oci://ghcr.io/signalridge/armari:0.2.0 --repo signalridge/armari
docker buildx imagetools inspect ghcr.io/signalridge/armari:0.2.0
docker image inspect --format '{{.Config.User}}' ghcr.io/signalridge/armari:0.2.0   # 65532:65532
```

## 后续

- macOS：有 Apple Developer ID 证书（`.p12` 与密码）和 notarytool 凭据后，在 `desktop-macos` 里设置 mygo 的 `macos.signingIdentity` / `macos.notarize`，再恢复 `.dmg` 并去掉 cask 里的 `postflight`。
- Windows：有 Authenticode 证书（或 Azure Trusted Signing / SignPath）后，在 `desktop-windows` 与 `windows-check` 之间接入签名步，未配置签名时保持降级发布未签名包。
- WinGet：首次提交 `signalridge.armari` 与 `signalridge.armari.CLI` 到 `microsoft/winget-pkgs` 并配置 `WINGET_TOKEN` 后，`winget.yml` 会每日自动提交新版本 PR。
- 另外：`CHANGELOG.md` 尚不存在，Release 说明目前由 GitHub 自动生成。
