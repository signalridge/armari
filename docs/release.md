# 发布流程

发布产物：Linux `amd64` / `arm64` 无头 tar 包、macOS `arm64` / `amd64` 桌面应用 zip（**未签名、未公证**，见下文“macOS 桌面包策略”）、`SHA256SUMS`、源码 SPDX SBOM，多架构非 root 容器镜像（GHCR），以及 Homebrew cask（`signalridge/homebrew-tap`）。由 [`.github/workflows/release.yml`](../.github/workflows/release.yml) 构建。Windows 安装包暂不发布，见文末“后续”。

## 发一个版本

1. 确认 `main` 的 CI 全绿。
2. 在 `main` 上打带注释的 `v*` 标签并推送（版本号为语义化版本，预发布加后缀，如 `v0.2.0-rc.1`）：

   ```sh
   git tag -a v0.2.0 -m "armari v0.2.0"
   git push origin v0.2.0
   ```

3. 工作流按顺序执行：
   - `verify`：`make release-check`（`make check` + 开源许可证审计），标签必须是合法语义化版本。
   - `tarballs`：`scripts/release-tarballs.sh`（`CGO_ENABLED=0`、`-trimpath`、`-buildvcs=false`，`-X main.appVersion=<版本>`；GNU tar 固定排序/时间戳/属主，`gzip -n`），生成 `armari_<版本>_linux_{amd64,arm64}.tar.gz`、`SHA256SUMS`、SPDX SBOM，并为 tar 包生成构建来源证明。
   - `desktop-macos`（`macos-latest`，`arm64` 与 `amd64` 两个矩阵项；mygo 纯 Go 交叉编译，不需要 Intel 机器）：通过 `MYGO_LDFLAGS="-X main.appVersion=<版本>"` 与 `bun run build -- -platform darwin/<arch> -skip-dmg -version <版本>` 得到 ad-hoc 签名的 `armari.app`，在宿主机架构上校验 `armari --version` 等于目标版本，再由 `scripts/release/package-macos.sh` 用 `ditto -c -k` 打成 `armari_<版本>_darwin_{arm64,amd64}.zip` 并写出校验和片段 `SHA256SUMS.darwin_<arch>`，同样生成构建来源证明。只发 zip，不发 `.dmg`：CI 与本机都出现过 `hdiutil` “Device not configured”，不稳定。
   - `image`：`docker buildx` 构建 `linux/amd64,linux/arm64`，推送到 `ghcr.io/<owner>/armari`，带 OCI 标签、BuildKit provenance 与 SBOM，并生成镜像来源证明。标签：`X.Y.Z`；稳定版另加 `X.Y`、`X`、`latest`（预发布不动 `latest`）。
   - `release`：把各作业的 `SHA256SUMS` 片段合并为一个 `SHA256SUMS`，`gh release create --verify-tag --generate-notes`，附上全部资产；带 `-` 的版本标为预发布。
   - `homebrew`（仅正式版标签，预发布跳过；尽力而为，失败不影响发布）：用 `scripts/release/gen-cask.sh` 把 [`packaging/homebrew/armari.rb.tmpl`](../packaging/homebrew/armari.rb.tmpl) 渲染成 `Casks/armari.rb`（版本、两种架构的 URL 与 sha256），用 `HOMEBREW_TAP_TOKEN` 推送到 `signalridge/homebrew-tap`。没有该密钥时输出 `::notice::` 并跳过，渲染结果作为工作流产物 `homebrew-cask` 上传，可手动提交。

手动运行 `Release` 工作流（workflow_dispatch）是演练：跑完整验证、构建 tar 包、macOS 应用和镜像（不推送、不登录 GHCR、不创建 Release、不更新 tap）。

本地可用 `make dist-headless VERSION=0.2.0` 复现 tar 包（输出到 `build/release/`；macOS 的 bsdtar 无法排序条目，逐字节可复现以 CI 的 GNU tar 为准）。

## macOS 桌面包策略

当前没有 Apple Developer 账号，macOS 桌面应用**未签名（仅 mygo 的 ad-hoc 签名）、未公证**。用户首次打开会被 Gatekeeper 拦截：Homebrew 安装时 cask 的 `postflight` 会去掉隔离属性；手动下载 zip 的用户需在“系统设置 → 隐私与安全性”点“仍要打开”，或执行 `xattr -dr com.apple.quarantine /Applications/armari.app`（README 有说明）。Windows 在有代码签名之前仍不发布。

## 需要的权限与密钥

唯一需要自建的密钥是 `HOMEBREW_TAP_TOKEN`（可选）：对 `signalridge/homebrew-tap` 仅有 `contents: write` 的细粒度 PAT，存为本仓库的 Actions secret。缺失时只是不自动更新 tap。其余全部使用内置 `GITHUB_TOKEN` 与 OIDC：

| 作业 | permissions |
|---|---|
| `verify` | `contents: read` |
| `tarballs` | `contents: read`、`id-token: write`、`attestations: write` |
| `desktop-macos` | `contents: read`、`id-token: write`、`attestations: write` |
| `image` | `contents: read`、`packages: write`、`id-token: write`、`attestations: write` |
| `release` | `contents: write` |
| `homebrew` | `contents: read`（推送 tap 用 `HOMEBREW_TAP_TOKEN`） |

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
- Windows：Authenticode 签名需要代码签名证书（或 Azure Trusted Signing 配置）；有签名之前不接入 `release.yml`。
- 另外：`CHANGELOG.md` 尚不存在，Release 说明目前由 GitHub 自动生成。
