# 常驻进程、运行日志与 PDFium 子进程隔离（`internal/app/daemon`、`internal/platform/logging`、`internal/domain/pdftext`）

负责单用户常驻守护进程的生命周期管理、运行时发现、本机控制传输（Unix Domain Socket / Windows Named Pipe）、优雅排空与自动拉起， 按大小轮转与脱敏日志，以及 PDFium 文本提取的有界子进程隔离。

## 职责和边界

- **`internal/platform/logging`**：
  - 提供纯 Go 按大小轮转写入器 [`RotatingWriter`](../../internal/platform/logging/rotate.go)（`0700` 目录并收紧既有目录权限、`0600` 文件、按 `MaxSizeMB`/`MaxFiles` 原子轮转，及进程拉起前的 [`RotateFileIfNeeded`](../../internal/platform/logging/rotate.go)）；Windows 下通过 `FILE_SHARE_DELETE` 打开（[`OpenAppendFile`](../../internal/platform/logging/rotate.go)），并在遇到 `ERROR_SHARING_VIOLATION` 等共享锁冲突时短暂退避重试后继续向当前文件追加写入，避免日志卡死。
  - 提供 [`Logger`](../../internal/platform/logging/logger.go) 与动态脱敏 `slog.Handler`（同时通过 `StdLogger` 接入 `http.Server.ErrorLog`）：当 `logging.include_content = false`（默认）时自动遮蔽通过 [`Content`](../../internal/platform/logging/redact.go) 标记、内容字段名（`query`、`title`、`body`、`content`、`notes`、`snippet`、`fulltext`、`path`、`filename` 等）以及字符串/错误中的 URL 查询串与本地文件路径；通过 [`ApplySettings`](../../internal/platform/logging/logger.go) 支持 `level` 与 `include_content` 热更新；在任何日志级别和 `include_content` 开关下均通过 [`RedactString`](../../internal/platform/logging/redact.go) 与递归 `slog.Any` 脱敏过滤所有 [`device.OpaqueTokenPrefixes`](../../internal/platform/device/tokens.go) 前缀（`armp_`、`armoa_`、`armr_`、`armb_`、`armc_`、`armcid_`、`armcs_`、`armown_`、`arms_`）、`Bearer`/`Basic`、完整 `Cookie`/`Set-Cookie`、OAuth 查询参数（`?code=`/`code_verifier`/`state`/`client_secret` 等）、API key 与 URL `userinfo`（含单 token 与 `socks5: / `），并跳过 `err_code` 等非密钥数字/状态字段。
- **`internal/app/daemon`**：
  - 管理每用户常驻进程的单实例互斥：Unix 上以 `bind` Unix Domain Socket 仲裁；Windows 上通过 [`bindLocalTransport`](../../internal/app/daemon/transport_windows.go) 使用 `FILE_FLAG_FIRST_PIPE_INSTANCE | PIPE_REJECT_REMOTE_CLIENTS` 与仅当前用户 SID 的保护 DACL（`D:P(A;;GA;;;<userSID>)`）创建 Named Pipe `\\.\pipe\armari-<hash>`，在 `Accept` 交出已连接句柄前预创建下一监听实例以保证内核管道句柄数永不归零，并发连接采用 `FILE_FLAG_OVERLAPPED` 异步读写与取消。
  - 原子写入并按 `instanceId` 认领清理 `daemon.json`（[`RuntimeInfo`](../../internal/app/daemon/runtime.go)）。
  - 提供本机内部控制 HTTP 服务（`GET /healthz`、`GET /readyz`、`POST /api/v1/ops/{name}`、`POST /admin/shutdown`、`POST /admin/restart`、`GET /admin/status`），将操作分发到 [`Invoker`](../../internal/app/daemon/server.go) 接口（R2 由 `internal/app/op` 注册表实现）。
  - 实现 `RoleServe`（默认开启 `FollowBinary` 跟随二进制替换空闲重启，除非设置 `DisableFollowBinary`；第二实例待命不崩溃）、`RoleDesktop`（可请求 `RoleAuto` 退位接管；其 `Invoker`、就绪检查与 `ExternalStatus` 与 `serve` 一样经共享 [`resident.Host`](../../internal/app/resident/host.go) 路由，`-L` 可指向本机任何已绑定库，缺省落到稳定默认库——名为 `default` 的库，否则数据根下的库；非交互入口不跟随桌面 UI 当前库）、`RoleAuto`（空闲自动退出）与客户端 [`EnsureRunning`](../../internal/app/daemon/client.go)（跳过 `draining` 实例、自动拉起 `armari serve --auto`、`--library-dir` 只在本次拉起守护进程时生效（`ClientOptions.LibraryDir`：守护进程已运行且该目录不在 `ExternalStatus.attachmentDirs` 里时返回 `invalid_argument`，匹配则放行）、版本不一致时请求空闲重启或拒绝旧客户端、失败返回 [`*errs.Error`](../../internal/platform/errs/errs.go) `errs.CodeUnavailable`，CLI 退出码 `6` 并附 `logPath`）。
  - 暴露 `armari daemon start|stop|restart|status` 所需的 [`StartDaemon`](../../internal/app/daemon/control.go)、[`StopDaemon`](../../internal/app/daemon/control.go)、[`RestartDaemon`](../../internal/app/daemon/control.go)、[`DaemonStatus`](../../internal/app/daemon/control.go)。
  - 宿主入口 [`internal/transport/serve/command.go`](../../internal/transport/serve/command.go)（在 [`main.go`](../../main.go) 中通过 `cli.Options.ExtraCommands` 注入 `serve.NewCommand` 注册，使 `transport/cli` 不直接依赖 `transport/serve`）提供隐藏/无窗子命令 `armari serve`（`--auto`、`--runtime-dir`、`--version`、`--idle-timeout`、`--drain-linger`），最小宿主注册 `daemon.ping`，其余操作返回 `errs.CodeUnsupported`。
  - **边界**：不导入 `github.com/egoist/mygo`，不直接打开业务数据库或执行领域逻辑。
- **`internal/domain/pdftext`**：
  - 通过 [`PDFiumExtractor`](../../internal/domain/pdftext/pdfium.go) 维护有界子进程池（默认并发 `2`、单次调用总超时默认 `60s`，涵盖排队等槽与子进程 RPC），以隐藏子命令 `armari __pdfium-worker`（[`WorkerSubcommand`](../../internal/domain/pdftext/worker.go) / [`MaybeRunWorker`](../../internal/domain/pdftext/worker.go)）重执行当前二进制，经 stdin/stdout 换行分隔 JSON RPC 调度 `go-pdfium` 提取任务。
  - **边界**：保持原有 [`NewPDFiumExtractor`](../../internal/domain/pdftext/pdfium.go) 与 [`Extractor`](../../internal/domain/pdftext/pdftext.go) / [`Inspector`](../../internal/domain/pdftext/pdftext.go) 接口签名不变，对上层 `parse`、`scrape`、`wire` 透明；父进程只校验路径语法（不提前 `os.Open` PDF），由子进程打开与读取 PDF；所有使用 `PDFiumExtractor` 的二进制入口（`main.go`、`eval/v2`、`eval/metadata`）必须在 `main()` 开头调用 `pdftext.MaybeRunWorker()`。

## 数据的唯一来源

- **运行时发现记录**：`<RuntimeDir>/daemon.json`（`0600` 权限原子重命名），记录 `pid`、`version`、`role`、`instanceId`、`socket`、`started`、`host`；仅作发现提示，客户端必须通过 `GET /healthz` 核对 `pid` 与 `instanceId` 后方可使用。
- **单实例仲裁**：Unix 上以绑定 `<RuntimeDir>/daemon.sock`（路径超过 `96` 字节时回退至 `os.TempDir()` 下按 `RuntimeDir` 哈希命名的短路径）作为唯一单实例判决。仅当 `os.Lstat` 确认为 `os.ModeSocket` 且 `net.DialTimeout` 返回 `ECONNREFUSED` 时才unlink 死 socket 后重绑，绝不删除普通文件、目录或符号链接。
- **不可用库的降级**：[`resident.Host`](../../internal/app/resident/host.go) 启动时，默认库（`default` 绑定或数据目录内的库）打不开仍 fail-closed；其他绑定缺失、卷未挂载或 schema 不匹配时被跳过并记录原因，`Resolve` 对其返回 `unavailable`（带原因，每次请求会重试打开，重新挂载后无需重启即可恢复），`Ready` 不因此失败，`daemon status` 的 `external.unavailableLibraries` 列出 `id`/`name`/`reason`。`library.list` 经 [`resident/catalog.go`](../../internal/app/resident/catalog.go) 复用同一信息（含论文数），并在 `Host` 打开每个库时把 `Catalog`/`Switcher` 注入该库的注册表；`HostOptions.CallbacksFor` 给每个库一个带库 ID 的事件总线视图。
- **运行态与排空闸门**：[`Server`](../../internal/app/daemon/server.go) 通过互斥锁 `stateMu` 原子协调 `draining`、`inFlight`（`TryAdmitRequest()`）与在 `stateMu` 锁外求值的外部 `BusyCount`（在 [`serve.Run`](../../internal/transport/serve/run.go) 中接入无锁快照 [`resident.Host.BusyCount()`](../../internal/app/resident/host.go) -> [`Scheduler.ActiveOrQueuedCount`](../../internal/platform/sched/controls.go)，覆盖 `available`/`pending`/`running` River 作业），保证 `Busy() > 0` 时阻止 `RoleAuto` 空闲退出、`FollowBinary` 升级重启及 `/admin/restart`；在监控循环中当 `busy > 0` 时同步刷新 `lastActivity`，并对 `/admin/restart` 增加 `RestartSettle` 稳定窗口。
- **运行日志与脱敏**：`<RuntimeDir>/logs/daemon.log` 与 `<DataDir>/logs/mcp.log` 均按 `config.toml` `[logging]`（`config.ReadLoggingSettings`）通过 [`logging.Logger`](../../internal/platform/logging/logger.go) 写入并轮转脱敏；[`startBackgroundDaemon`](../../internal/app/daemon/client.go) 在拉起后台进程前按 CLI/MCP 传入的 `LogMaxSizeMB`/`LogMaxFiles` 预检查轮转，并以 `FILE_SHARE_DELETE` 方式打开 `daemon.log`。
- **PDFium 工作进程**：每次无状态 RPC（`inspect`、`page_count_path`、`metadata_path`、`extract_pages_path`）在子进程内短暂打开并关闭 PDF（`inspect` 在单次打开内同时返回页数、元数据与首页文本），子进程复用 wazero 磁盘编译缓存（`<UserCacheDir>/armari/pdfium-wazero` 或 `ARMARI_PDFIUM_CACHE_DIR`）。

## 主要运行路径

- `GET /admin/mcp-tools?library=<选择器>`：返回该库的本机 MCP 工具开关（读取工具跟随 `config.toml`，写入/联网类为库写入开关与 `config.toml` 单工具开关的交集）；`daemon.Caller` 不再携带 `IncludePrivate` / `EnableTools`。

1. **客户端连接与自动拉起（[`EnsureRunning`](../../internal/app/daemon/client.go)）**：
   - 调用 [`Discover`](../../internal/app/daemon/client.go) 读取 `daemon.json` 并探测 `GET /healthz`（使用 `golang.org/x/mod/semver` 做 `CompareVersions`）。
   - 若正在排空（`draining`）：跳过而不立即发重复请求，等待其退出或接替后重新连接。
   - 若版本不一致：常驻进程更旧（或开发构建不一致）时发送 `POST /admin/restart` 等待其空闲重启或退位后拉起新版；常驻进程更新时返回 `CodeUnavailable` + `ErrVersionMismatch`。
   - 若未运行：通过基于 `RuntimeDir` 的进程内信号量与 `autostart.lock`（`flock`）串行化并发自启，二次检查发现后仅由单一胜出方通过 `detachCmd` 在后台启动 `armari serve --auto`（stdout/stderr 重定向到 `daemon.log`）并轮询等待就绪；若探测 `/healthz` 在高负载下出现瞬时超时则在 `StartTimeout` 预算内重试，即使同批竞争启动的候选进程先干净退出（`exit 0`），也会持续轮询至 `StartTimeout` 超时，避免误杀并发胜出者或残留延迟启动的孤儿进程。
2. **操作转发（`POST /api/v1/ops/{name}`）**：
   - 拒绝携带 `Origin` 或 `Sec-Fetch-*` 的浏览器跨源请求（`403`）。
   - 通过 `TryAdmitRequest()` 原子准入；排空中直接返回 `503`（`errs.CodeUnavailable`）。
   - 解析 [`Caller`](../../internal/app/daemon/server.go) 请求头后调用 `Invoker.Invoke`，统一经 `internal/platform/errs`（`errs.FromError`、`errs.HTTPStatus`）编码 JSON 错误响应；客户端 [`Client.Invoke`](../../internal/app/daemon/client.go) 若遇到超出 `maxBodyBytes` 的响应返回显式 `errs.CodeBudgetTooSmall` 错误，绝不静默截断。
3. **SIGTERM 排空（[`RunServe`](../../internal/app/daemon/server.go) / [`Server.Stop`](../../internal/app/daemon/server.go)）**：
   - 收到 `SIGTERM`/关闭信号后立即置位 `draining`，使 `GET /readyz` 立刻返回 `503`；
   - 在单一硬截止时间 `DrainTimeout`（`ARMARI_DRAIN` 或默认 `7s`）内完成：`DrainLinger`（默认 `2s`，当剩余预算更短时按比例缩短）→ 异步 `OnDrain` 回调 → `http.Server.Shutdown` → 若超时则取消在途上下文 `opCancel()` 与 `http.Server.Close()` 并等待 `opWg` 结束；最后仅当 `daemon.json` 仍属于本实例（`mine()`）时删除并释放 socket。
   - `/readyz` 先检查 `draining` 与 `Invoker != nil && ReadyCheck != nil`，并直接读取异步刷新线程维护的 `ExternalStatus` 缓存，不阻塞请求路径。
4. **PDFium 子进程执行与隔离（[`PDFiumExtractor`](../../internal/domain/pdftext/pdfium.go)）**：
   - 父进程 [`lifeMu`](../../internal/domain/pdftext/pdfium.go) 统一保护 `closed` 标记与 `wg.Add(1)` 预留，保证 `Close()` 与新子进程启动无竞态，等待全部子进程被收割后 `Close()` 才返回。
   - 每次调用受单一总超时 `callTimeout` 约束（含等待 `slots` 槽位与子进程 RPC）；超时或 `ctx` 取消时立即 `Kill` 子进程并等待其退出回收，释放空槽位供后续调用拉起新子进程。

## 状态转换

- **守护进程生命周期**：`Starting`（绑定 UDS / 待命）→ `Running`（`/healthz=200`，`/readyz` 需 `Invoker != nil && ReadyCheck != nil` 且通过）→ `Draining`（`SIGTERM`/停机/重启，`/readyz=503`、`TryAdmitRequest` 拒绝新请求）→ `Stopped`（清理自有 `daemon.json` 与 socket）。
- **PDFium 池槽位**：`Empty` → `Active(proc)`（`lifeMu` 预留 `wg` 后按需拉起子进程）→ 发生超时或崩溃时 `Kill + Reap` → 回到 `Empty`，下次调用自动重启新子进程。

## 重要约束

- **不崩溃循环**：`RoleServe` 与 `RoleDesktop` 在遇到已有实例时进入待命循环，不退出报错导致 systemd/launchd 重启风暴；并发 `RoleAuto` 竞态失败方直接退出，由客户端重新发现胜出者。
- **不信任未探测的运行时文件**：仅当存在合法 UDS 节点且探测返回 `ECONNREFUSED` 时才回收死 socket；`ReadRuntime` 区分 `os.ErrNotExist` 与 JSON 损坏/读取错误。
- **纯 Go 与跨平台**：全程 `CGO_ENABLED=0`；Unix 使用 `0600` UDS 与 `Setsid` / `syscall.Exec`；Windows 使用基于 `golang.org/x/sys/windows` 的受保护 Named Pipe（`\\.\pipe\armari-<hash>`）与 `CreateProcess`（`DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP | CREATE_NO_WINDOW`）及 `WaitForSingleObject` 进程存活探测。
- **子进程隔离测试模式**：`go test` 进程在 `flag.Lookup("test.v") != nil` 时附加 `ARMARI_PDFIUM_TEST_WORKER=1` 通过 `init()` 进入 `MainWorker`；生产/评测可执行程序在 `main()` 开头显式调用 `pdftext.MaybeRunWorker()`。

## 失败时的行为

- 自动拉起子进程提前退出或超时：[`EnsureRunning`](../../internal/app/daemon/client.go) 返回 `*errs.Error`（`Code: errs.CodeUnavailable`、`errs.CLIExitCode(err) == 6`），`Details["logPath"]` 与错误消息附带日志路径及尾部内容。
- `ReadyCheck` 失败或 `Invoker == nil`：`GET /healthz` 仍返回 `200`（进程存活），`GET /readyz` 返回 `503`；外部服务状态 `ExternalStatus` 由后台定时刷新并在响应中附带，不阻塞就绪检查。
- PDFium 子进程挂死或崩溃：父进程在 `callTimeout` 或 `EOF` 后立即杀死并回收子进程、归还池槽位，返回带上下文的错误，下一次调用透明重启新子进程。

## 测试进程防孤儿

测试二进制（daemon、e2e 的 `TestMain`）调用 `procguard.ExportParent()` 导出 `ARMARI_TEST_PARENT_PID`；`main` 与 daemon 测试辅助子进程启动时调用 `procguard.ExitWithParent()`，该测试进程消失后（`go test` 超时或被杀）自身发 SIGTERM 优雅退出，15 秒内未退出则强制退出。判据是按 PID 探活而不是 `PPID`，因此 `setsid` 脱离的自动拉起守护进程也受保护。变量不设置时（生产）完全无效。

## 验证命令

```sh
CGO_ENABLED=0 go test -count=1 ./internal/platform/logging/... ./internal/platform/secret/... ./internal/platform/sched/... ./internal/app/daemon/... ./internal/domain/pdftext/...
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go vet ./...
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go test -c -o /dev/null ./internal/app/daemon ./internal/platform/secret ./internal/platform/logging
CGO_ENABLED=1 go test -race -count=1 ./internal/platform/logging/... ./internal/platform/sched/... ./internal/app/daemon/... ./internal/transport/mcp/...
make check
make race
```
