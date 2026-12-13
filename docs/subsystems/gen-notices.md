# 第三方声明与许可证审计子系统（`internal/tools/gen-notices`）

## 职责与边界

`internal/tools/gen-notices` 生成并校验仓库根目录的 [`THIRD_PARTY_NOTICES.md`](../../THIRD_PARTY_NOTICES.md)（由 [`main.go`](../../main.go) 通过 ` / go:embed THIRD_PARTY_NOTICES.md` 编入发布二进制），并在发布前门禁中校验依赖许可证与 `AGPL-3.0-or-later` 的兼容性。

- 入口与实现：[main.go](../../internal/tools/gen-notices/main.go)（`runWithOptions`、`collectGoDeps`、`collectLinkedGoModules`、`collectNpmDeps`、`enforceLicenseGate`、`renderNotices`）
- 单元测试：[main_test.go](../../internal/tools/gen-notices/main_test.go)
- 生成产物：[THIRD_PARTY_NOTICES.md](../../THIRD_PARTY_NOTICES.md)

## 数据唯一来源与范围

- **Go 模块**：不从 `go.mod` 全量 `require` 表枚举（避免把仅在 `cgo` 构建标签下才引入的间接依赖如 `github.com/gomlx/go-xla`、`github.com/knights-analytics/ortgenai`、`github.com/microsoft/onnxruntime/go` 纳入通知并触发未下载缓存报错），而是通过 `go list -deps -f` 在 `CGO_ENABLED=0` 下针对实际发布二进制 `.` 枚举以下发布矩阵中所有已链接非主模块包的并集：
  - 目标平台/架构：`darwin/arm64`、`windows/amd64`、`windows/arm64`、`linux/amd64`、`linux/arm64`
  - 构建标签：`""`（默认标签，用于无头/容器发布构建）与 `"mygo_nodownload,mygo_noinspector"`（用于 `mygo build` 桌面发布构建）
  - 当 `go.mod` 无任何 `require` 时（如合成测试仓库）直接返回空列表；否则结合 `go.mod` 解析版本、`replace` 目录与 `direct`/`indirect` 角色，并从本地模块目录读取许可证文件。
- **前端 / Node 依赖**：来自 `package.json`、`bun.lock` 及已安装的 `node_modules/`（不遍历未锁定的散落目录），按跨平台包与平台可选包分别渲染，并对当前主机上已锁定的已安装包执行许可证校验。
- **内置素材**：`@phosphor-icons/core` v2.1.1（MIT）、4 套官方 CSL 1.0.2 样式（CC BY-SA 3.0；CSL locales 由 `github.com/signalridge/citeproc-go/locales` 提供），以及 `pdfium.wasm` 静态链接的子库（FreeType FTL、libjpeg-turbo IJG/BSD-3-Clause/Zlib、OpenJPEG BSD-2-Clause、Little CMS MIT、zlib、libpng、Anti-Grain Geometry）的完整许可文本（并随主列表一起纳入许可证允许列表校验）。

## 运行路径与失败行为

- `go run ./internal/tools/gen-notices`：收集 Go 与 npm 依赖、执行许可证校验（严格模式），并在内容变化时覆写 `THIRD_PARTY_NOTICES.md`。
- `-check`：先执行许可证校验，再比对生成结果与现有 `THIRD_PARTY_NOTICES.md`；存在差异即退出码 `1`。
- `-check -report-only`（`make check` 使用）：发现不兼容许可证时输出告警到 stderr 而不阻断开发，但 `THIRD_PARTY_NOTICES.md` 存在漂移时仍退出码 `1`。
- `-check-licenses`（`make release-check` 使用）：仅执行严格许可证允许列表校验。
- **失败行为**：任何实际链接进发布矩阵的 Go 模块若缺少本地模块缓存目录（`Dir == ""`）或无法读取许可证文件，直接报错返回（不把缺失当作空集合）。

## 验证命令

```sh
CGO_ENABLED=0 go test -v -count=1 ./internal/tools/gen-notices
make notices-check
make check-licenses
```
