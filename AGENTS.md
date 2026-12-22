# 贡献指南 / Contributor guide

在这个仓库里改代码前读一遍。人和自动化工具都适用。设计说明由维护者另行保管；这里只写怎么动手。

Read this before changing code in this repository. It applies to people and automated tools alike. Design notes are maintained separately; this file only covers how to work in the repo.

## 先读什么

1. [docs/architecture.md](docs/architecture.md)：目录结构、各包职责、“代码放哪里”索引表。
2. [docs/code-standards.md](docs/code-standards.md)：评审逐条检查的规则和合并前的验收。
3. [docs/subsystems/](docs/subsystems/README.md)：你要改的子系统的说明页。

## 构建与测试

```sh
make check      # gofmt、三平台 go vet、go test ./...、前端类型检查与 bun test、绑定/契约/i18n/许可证与第三方声明检查
make race       # 在 CI（Linux）上对全仓库跑竞争检测；本地仅针对改了 goroutine 的包运行 `CGO_ENABLED=1 go test -race ./internal/<pkg>`
make regen      # 重新生成绑定、i18n、压缩静态资源与第三方声明
make generate   # 校验生成文件与源码一致
make release-check  # 发布前的完整许可证兼容性审计
```

全部通过后再提交。提交信息用英文祈使句，说明做了什么、为什么。

## 约定

- **纯 Go。** 全程 `CGO_ENABLED=0`，不引入需要 cgo 的依赖。
- **依赖方向：** `transport`（`desktop`、`mcp`）→ `app`（`shell`、`wire`）→ `domain` → `platform`（`store`、`config`）。领域包之间通过在使用方定义的小接口依赖。
- **mygo 只在两处引用：** `internal/transport/desktop` 和 `internal/app/shell`，其他包不 import `github.com/egoist/mygo`。
- **共享类型在 `internal/domain/model`。** 只有被两个及以上领域包共享的纯数据类型才放进去，按领域概念命名文件；只被单一包使用的类型留在所属包内。
- **只改你任务相关的目录。** 需要别的包提供什么，就在自己的包里定义接口，不要顺手改别人的包。
- **依赖：** 新增依赖用 `@latest`，`make outdated` 列出可升级的。
- **数据库：** `migrations/0001_init.sql` 与 `migrations/device/0001_init.sql` 已冻结为基线；后续表结构变更必须新增连续编号的增量迁移文件（`0002_<name>.sql`、`0003_<name>.sql`…），启动和恢复备份时会自动备份并前向迁移。

## 生成文件（不要手改）

`src/mygo.ts`、`src/api/ops.gen.ts`、`src/api/actions.gen.ts`、`src/api/errs.gen.ts`、`locales/catalog_gen.go`、`src/locales.ts`、`contracts/ops.lock.json`、`internal/platform/pdfiumwasm/pdfium.wasm.gz`、`docs/{en,zh,ja}/reference/operations.md`、`docs/assets/diagrams/*.svg`、`THIRD_PARTY_NOTICES.md`。

分别用 `bunx mygo generate`、`go run ./internal/tools/armari-gen`、`go run ./internal/tools/gen-assets`、`bun scripts/export-diagrams.mjs`、`go run ./internal/tools/gen-notices` 重新生成（或直接 `make regen`）。

## 代码风格

- Go：`gofmt`；导出的标识符有文档注释；错误用 `fmt.Errorf("...: %w", err)` 包装；不 panic。
- 注释和标识符用英文；面向用户的文案用中文，并为英文预留（i18n，五套词典同时补）。
- 数据库测试用真实 SQLite 临时文件（`t.TempDir()`），不 mock 数据库。
- 时间是 Unix 毫秒整数；主键是 UUIDv7 文本（`github.com/google/uuid` 的 `NewV7`）。
- 前端：TypeScript + `lit-html` + 纯 CSS 变量；设计变量放在 `src/styles/tokens.css`；操作调用经生成客户端 `src/api/ops.gen.ts`。

## 桌面实机测试

用 `scripts/desktop-test.sh` 启动打包后的应用做截图或点击测试，不要直接启动 `build/` 下的应用：

- `launch`：用临时数据目录启动应用；在装有 AeroSpace 的机器上，应用的所有窗口放到专用工作区，不打扰你自己的工作区。
- `run -- <命令>`：切到测试工作区执行命令，结束后切回（每次最长 90 秒，可用 `ARMARI_TEST_RUN_TIMEOUT` 调整）。
- `size <W>x<H>` / `size tiled`：固定窗口尺寸或恢复平铺。
- `stop`：退出应用。

`launch` 会设置 `ARMARI_SECRET_STORE=memory`，测试实例的密钥只放在内存里，不读写系统钥匙串。应用是单实例的；已有实例在运行时 `launch` 会拒绝启动，请等它结束，不要停掉别人的实例。没有 AeroSpace 时脚本直接执行命令。

## 许可证

项目采用 `AGPL-3.0-or-later`，全文见 [LICENSE](LICENSE)。被包含的第三方代码保留其原许可证，并列入 [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)。`make release-check` 校验依赖许可证兼容性（`make check` 只报告不阻断）。
