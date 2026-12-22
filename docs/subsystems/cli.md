# CLI 轻量客户端（`internal/transport/cli`、`main.go`）

由 `op.Registry` 驱动生成 `armari <noun> <verb>` 命令树与标志，作为常驻守护进程的轻量客户端运行，不直接打开业务数据库或执行后台任务。

## 职责和边界

- **负责**：
  - [`NewRootCommand`](../../internal/transport/cli/root.go) 与 [`Run`](../../internal/transport/cli/root.go)：使用 `github.com/spf13/cobra`（v1.10.2）从 `*op.Registry` 自动装配 `<noun> <verb>` 与 `Spec.CLICommands` 声明式别名命令树（跳过 `Surfaces.CLI.Mode == op.SurfaceOff` 的操作）；设置根命令 `--version` 模板输出版本号、`AGPL-3.0-or-later` 许可证与对应源码地址（经 `config.ReadEffectiveSourceURL` 只读解析 `runtime.source_url` 或回退 `config.DefaultSourceURL`，不写盘、不拉起常驻进程）。
  - [`schemaFlagBinder`](../../internal/transport/cli/schema_flags.go)：从 `op.Operation.InputSchema` 推导命令标志（camelCase → kebab-case）、支持 `Selector` 位置参数简写（`doi:`、`arxiv:`、`@key`、`sha256:`、裸 UUID via `op.ParseSelectorCLI`）、`Spec.PositionalArgs` 声明式位置参数绑定（如 `library.move` 的 `<target-dir>`）、经 `armari:"localPath"`（Schema `"format": "local-path"`）由客户端按调用方 CWD 将相对路径解析为绝对路径后再发往常驻进程、支持 `--selector` / `--id` / `--doi` / `--arxiv` / `--citation-key` / `--sha256`、`Scope`（`--all`、`--ids`、`--collection` + `--recursive`、`--filter`、`--scope`）、`--clear <field>`（JSON Merge Patch `null`）、`--input`（`UseNumber()` 保留大整数精度、拒绝 `null`/非对象并校验整型边界、无覆盖参数时透传原始 JSON）以及全局参数（`-L/--library`、`--library-dir`、`--config`、`--data`、`--runtime-dir`、`--json`、`-q/--quiet`、`--no-input`、`-y/--yes`、`--dry-run`）。
  - [`DaemonInvoker`](../../internal/transport/cli/root.go)：通过 `daemon.EnsureRunning` 发现或自动拉起 `armari serve --auto`，经 UDS 本地连接将请求转发给常驻进程（包括 `-L` 选定库，常驻进程通过 `device.Store.GetLibrary` 路由或拒绝未绑定库名；`backup`/`restore`/`library move` 亦经由常驻进程执行，CLI 进程不直接打开 SQLite）。
  - [`addDaemonCommands`](../../internal/transport/cli/daemon_cmds.go)（`armari daemon start|stop|restart|status`）、[`addHealthcheckCommand`](../../internal/transport/cli/daemon_cmds.go)（`armari healthcheck`，不启动常驻进程）、[`addConfigCommands`](../../internal/transport/cli/config_cmds.go)（`armari config list|get|set|unset`，经 `setting.{list,get,apply}` 与 `config.Manager.Apply` 校验并按 key 输出应用结果，支持  TOML 内联 `SecretRef` 语法并优先使用 `DiskRevision` 修复手改普通校验错误）、[`addEmbedCommands`](../../internal/transport/cli/embed_cmds.go)（`armari embed profiles|status|fetch|install|import|verify`，通过 `internal/platform/modelstore` 与注入的 `ModelDownloadClient` 在  隐私门控下检查、下载/断点续传、离线导入与 SHA-256 校验内置模型；不直接导入 `domain/*`）、[`addDoctorCommand`](../../internal/transport/cli/doctor_cmds.go)（`armari doctor`，只读巡检配置/密钥后端/数据目录网络盘检测/数据库文件存在性与权限错误/内置模型库状态/常驻进程状态/仅当常驻进程已就绪时检查库绑定，复用 `actions.ValidateConfig` 并按与 `MCPToolDefaults` 一致的 `Surfaces.MCP.Mode != op.SurfaceOff` + `Effect == op.EffectRead` 分类构造默认工具表，填充默认 `runtimeDir`，不启动常驻进程、不打开 SQLite、不触发钥匙串解锁）、[`buildJobWaitCommand`](../../internal/transport/cli/job_cmds.go)（`armari job wait [<id>...] [--all] [--paper] [--timeout]`，先收集首轮快照确保 `notFound` 等立即错误保持 `stdout` 为空，在无活跃任务时回查最近任务以捕获 `--paper` 已失败任务，以 NDJSON 逐行流式输出状态并附带 `{"_end":...}`，将 `skipped` 视为正常终态（退出 `0`），将 `failed`/`canceled` 映射到退出码 `7`、超时映射到 `6`、调用方 `Ctrl-C` 映射到 `130` 而不取消服务端任务），以及 [`library_cmds.go`](../../internal/transport/cli/library_cmds.go) 中的 `armari library init`（通过 [`RunParentHelpOrUnknown`](../../internal/transport/cli/root.go) 拒绝未知子命令并返回退出码 `2`）、[`backup_cmds.go`](../../internal/transport/cli/backup_cmds.go) 中的 `armari backup|restore`、[`mcp_cmds.go`](../../internal/transport/cli/mcp_cmds.go) 中的 `armari mcp`（不再有 `--include-private` / `--enable-write`，旧参数会报 unknown flag；权限改由 `armari -L <库> mcp-policy get|set` 管理，`set` 支持 `--write-enabled`、`--private-visible`、`--add-import-dirs`、`--remove-import-dirs`、`--dry-run`，仅本机、永不对远端开放） 与 [`eval_cmds.go`](../../internal/transport/cli/eval_cmds.go) 中的 `armari eval search|metadata`（复用 [`internal/app/eval/searcheval`](../../internal/app/eval/searcheval/runner.go) 与 [`internal/app/eval/metadataeval`](../../internal/app/eval/metadataeval/eval.go)；`eval search` 支持 `--ollama-url` / `--embed-url` / `--embed-model` / `--embed-api-key` / `--allow-non-loopback`，默认 `--dim=0` 继承模型默认维度或合成向量 `256`）。
  - [`RegisterTag`](../../internal/app/ops/tag.go) 在 `tag.apply` 上挂载 `Spec.CLICommands` 映射，提供 `armari tag add <tags...>` 与 `armari tag remove <tags...>`；各操作文件为全部 19 项不可逆/破坏性写操作（`paper.delete`、`paper.purge`、`paper.merge`、`attachment.delete`、`note.delete`、`annotation.delete`、`collection.delete`、`tag.delete`、`smart-filter.delete`、`subscription.delete`、`extraction-edit.discard`、`token.revoke`、`passkey.revoke`、`oauth-client.revoke`、`approval.revoke`、`secret.delete`、`secret.rotate`、`collection-bib.delete`、`skill.uninstall`）声明 `Spec.Destructive = true`。
- **不负责**：
  - 不直接打开 SQLite、不加载模型或执行流水线任务。
  - 不导入 `github.com/egoist/mygo` 或任何 `internal/domain/*` 包（由 `internal/archtest` 守住）。

## 主要运行路径

1. **入口分发（[`main.go`](../../main.go)、[`internal/transport/cli/root.go`](../../internal/transport/cli/root.go)、[`internal/transport/serve/run.go`](../../internal/transport/serve/run.go)）**：
   - 先调用 `pdftext.MaybeRunWorker()`。
   - 无参数时，在无图形显示的 Linux 上打印 CLI 帮助，否则调用 `desktop.Run(embeddedThirdPartyNotices)`（内部经 [`shell.RunWithBridge`](../../internal/app/shell/app.go)）启动桌面；有参数时若符合桌面深链/LaunchServices/本地文件且非已知 CLI 子命令则启动桌面，否则交给 `cli.Run`（`main.go` 经 `cli.Options.ExtraCommands` 注入 `serve.NewCommand`）。
   - `armari serve` 独立解析 `--data` 与 `--runtime-dir`（不互混），在空库/缺卷时拒绝启动并失败退出，获取单实例 UDS 锁后才启动受管 HTTP/MCP 监听。
2. **`--help` 无副作用**：
   - Cobra 在进入任何 `RunE` 前完成帮助输出，不触碰配置文件、数据目录、运行时文件或常驻进程。
3. **执行与输出（[`output.go`](../../internal/transport/cli/output.go)）**：
   - 对声明不支持 `dryRun` 的操作传入 `--dry-run` 时返回 `errs.CodeUnsupported`（退出码 `2`）；非交互模式（未传 `--no-input` 且 `Opts.Stdin` 与 `Opts.Stdout` 均为真实 TTY 才视为交互模式，经 `tty_*.go` 对字符设备检测 termios/console mode 以拒绝管道或 `/dev/null` 输入）执行声明 `Spec.Destructive` 的操作且未传 `--yes`（或 `--dry-run`）时返回 `errs.CodeConfirmationRequired`（退出码 `3`）。
   - 成功时：`--json` 原样输出 `op` 层的单次编码 JSON；默认输出人类可读表格或键值视图，warnings 打印到 `stderr`（`-q/--quiet` 仅静默 `stderr` 诊断与进度，不丢弃 `stdout` 业务结果）。对 `LongRunning` 操作加 `--wait` 时直接委托给与 `armari job wait` 共用的 [`runJobWaitStreamWithInitial`](../../internal/transport/cli/job_cmds.go)（要求 `job.get` 已注册，否则写 `_end` 并返回 `CodeUnavailable` 退出码 6；按状态签名去重并在存在 `job.wait` 时走服务端长轮询），退出前补发 `{"_end":...}`；`skipped` 作为正常终态返回退出码 `0`；`failed` / `canceled` 返回退出码 `7` 并在错误详情携带 `failures`（见 `errs.JobNotSucceeded`）、超时返回 `6`；按 `Ctrl-C` 返回 `130` 且只停止观察，不取消后台任务。`search --all-libraries` 按各库排名交错合并结果，单个库出错时记录告警并继续，仅全部可用库均失败时返回错误。
   - 失败时：`stdout` 保持为空，错误信息写到 `stderr`（`CommitNotCommitted` 自动附带 `"未做任何改动 / nothing was changed"`），进程退出码经 `errs.CLIExitCode` 映射为 `0/1/2/3/4/5/6/7/130`。`armari daemon status --json` 在常驻进程未运行时仍返回 `{"running":false,...}` 并以 `0` 退出。

## 验证命令

```sh
CGO_ENABLED=0 go test -count=1 ./internal/transport/cli ./internal/transport/parity
CGO_ENABLED=1 go test -race -count=1 ./internal/transport/cli ./internal/transport/parity
```
