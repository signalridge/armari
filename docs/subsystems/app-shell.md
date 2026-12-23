# 桌面外壳、生命周期与宿主绑定（`internal/app/shell`、`internal/app/actions`、`internal/transport/desktop`、`internal/app/wire`）

将所有领域包与平台层装配为可运行的桌面应用与常驻守护进程，负责进程启动顺序、全量 22 组操作注册表装配、嵌入式 `daemon.Server`（`RoleDesktop`）与可选回环 HTTP/MCP 监听管理、定时调度、流水线阶段注册以及最小化桌面宿主服务绑定。

## 职责和边界

- **负责**：
  - `main.go` 入口分发（约 146 行）：无参（非无头 Linux）或桌面参数（`armari: / ` 深链、`-psn_*`、本地文件/目录）走 [`desktop.Run`](../../internal/transport/desktop/run.go) 进入 [`shell.RunWithBridge`](../../internal/app/shell/app.go)；其余子命令统一经 [`cli.NewRootCommand`](../../internal/transport/cli/root.go)（包含 Cobra CLI 轻量客户端、`serve` 常驻守护进程、`mcp` stdio 轻量客户端、`library`、`backup`/`restore`、`eval`）分发。
  - [`internal/app/wire`](../../internal/app/wire/container.go)：唯一跨领域装配 `store`、`config.Manager`、`device.Store`、`secret.Store`、`event.Bus`、`sched.Scheduler`（River）、`library`、`files`、`importer`、`privacy`、`scrape`、`parse`、`docjson`、`paperdoc`、`locator`、`ftsindex`、`vindex`、`embed`、`search`、`extract`、`llm`、`cite`、`subscription`、`sync` 的协调包（不引入 `github.com/egoist/mygo`），并通过 [`Container.BuildOpsDeps`](../../internal/app/wire/ops_deps.go) / [`Container.RegisterOps`](../../internal/app/wire/ops_deps.go)（按需动态读取 `LibraryDir`、scrapers 与 LLM/Embed 能力标志）和 [`Container.StartRuntime`](../../internal/app/wire/runtime.go) 为桌面端与 [`internal/app/resident`](../../internal/app/resident/host.go)（`armari serve` 多库宿主）提供共享装配与运行底座。
  - [`internal/app/actions`](../../internal/app/actions/table.go)：维护唯一的桌面 UI 动作表（15 个显式声明的界面动作，`Action ID + Scope + Category + 默认快捷键`），提供跨平台加速器解析与规范化、`Resolve()` 冲突/无效覆盖检测（含 `override-vs-override`、`override-vs-default`、修饰键/键名别名等价识别）、`ValidateConfig()` 配置打开/重载/写入前校验，以及经 `armari-gen -actions src/api/actions.gen.ts` 将动作表与共享键名别名表同步到前端（后端 `op` 不会自动暴露为 UI 动作）。
  - [`internal/app/shell`](../../internal/app/shell/lifecycle.go)：使用 [`Lifecycle`](../../internal/app/shell/lifecycle.go)（支持启动中取消与安全回滚）有序启动/逆序停止组件，先获取内嵌 [`daemon.Server`](../../internal/app/daemon/server.go)（`RoleDesktop`，拒绝外部 `daemon stop/restart` 而不进入 `draining`）的 UDS 所有权，再启动与 `armari serve` 共用的 [`resident.Host`](../../internal/app/resident/host.go)（`device.db`、本机全部已绑定库；每库一个 `Container`、River 运行时与挂钟维护调度器 [`resident.Scheduler`](../../internal/app/resident/maintenance.go)；全新数据目录经 `CreateIfMissing` 自动建库），以及可选回环 HTTP API + `/mcp` 监听。桌面 UI 的“当前库”由 `DesktopRuntime.SwitchLibrary` 切换（经 Host 懒打开、不重启进程；桌面 UI 自身的请求落到当前库；来自 UDS/本机 HTTP 的 CLI/MCP 请求未指定库时落到稳定默认库，不跟随 UI 当前库，`-L` 可指向任何已绑定库）；状态栏库切换菜单经桌面独有的 `library.switch` 操作调用它，`library.list`（桌面与 CLI）列出所有已绑定库（当前库标记、可用性及原因、论文数；Web/远程调用方看不到本地路径，且 MCP/HTTP 不开放，见 [`ops/library_switch.go`](../../internal/app/ops/library_switch.go)）。库操作由 Host 在每个库的注册表上补上 `Catalog`（[`resident/catalog.go`](../../internal/app/resident/catalog.go)）和 `Switcher`（桌面运行时自己）。每个库经 `Bus.Scoped` 视图发布事件，桌面的论文/作业回调只对当前库弹系统通知。外壳另配置单实例/深链/窗口状态/直接读取共享 `config.Manager`（无包级可变全局状态）的原生菜单（[`menu.go`](../../internal/app/shell/menu.go)）/全局快捷键与快速粘贴浮窗（[`quickpaste.go`](../../internal/app/shell/quickpaste.go)，`mygo.Window{Panel: true, URL: "/#/quick-paste"}`）/桌面通知。通过 [`HostBridge`](../../internal/app/shell/bridge.go) 回调与传输层解耦（零 `shell -> transport` 依赖）。
  - [`internal/transport/desktop`](../../internal/transport/desktop/ops.go)：仅通过 `mygo.Bind` 暴露 4 个最小服务：[`Ops`](../../internal/transport/desktop/ops.go)（单一 `Ops.Invoke` + `OpEvent`）、[`AppInfo`](../../internal/transport/desktop/appinfo.go)、[`Host`](../../internal/transport/desktop/host.go)（`PickFiles`、`PickDirectory`、`RevealAttachment`、`OpenAttachmentExternal`、`ExportAttachment`、`PreviewAttachment`（macOS Quick Look）、`ConsumePendingOpenTarget`、`ShowQuickPaste`、`HideQuickPaste`、`CopyText`、`BackupLibrary`、`RestoreBackup`、`SetDockBadge`）以及开发态 [`ReaderDev`](../../internal/transport/desktop/reader.go)。零 `domain/*` 导入，所有业务 CRUD 统一经 `Ops.Invoke`。
- **不负责**：
  - 不修改 `armari-pdf: / ` 协议实现与主窗口初始选项（见 [reader.md](reader.md) 与 [pdfproto.go](../../internal/app/shell/pdfproto.go)、[window.go](../../internal/app/shell/window.go)）。
  - 除 `internal/app/shell` 与 `internal/transport/desktop`（以及生成的 `locales/catalog_gen.go` i18n 子包）外，其他 Go 包不导入 `github.com/egoist/mygo`。

## 数据的唯一来源与依赖接口

- **设备配置（`config.toml`）**：唯一入口为 [`platform/config.Manager`](../../internal/platform/config/manager.go)（在 `Open`、`Reload`、`Apply` 全路径执行 `Validator: actions.ValidateConfig`，并传给 `wire.Open`）。启动时或手改、经 `setting.apply` 提交含冲突/非法/未知动作 `ui.keymap` 时均会被校验拒绝。`Generation()` 递增时发布 `event.DomainConfig`，驱动 `DesktopRuntime` 实时重载隐私/服务/Embedding/LLM、UI 语言（`ui.language`，无旧表迁移）、原生菜单快捷键与全局快速粘贴快捷键（[`syncQuickPasteShortcutForManager`](../../internal/app/shell/quickpaste.go)），以及守护进程回环 HTTP/MCP 监听。
- **设备状态（`device.db`）**：[`platform/device.Store`](../../internal/platform/device/device.go) 保存本机库绑定（`db_path`、`attachment_dir`、`network_mode`）、逐库逐用途出站服务批准（`outbound_approvals`）、窗口几何状态（[`deviceWindowStateStore`](../../internal/app/shell/window_state.go)）、令牌与审计日志。`Container.LibraryDir` / `ChangeLibraryDir` 统一读写 `device.db`，支持 `ARMARI_LIBRARY_DIR` 进程级覆盖而不写回。
- **密钥凭据（`platform/secret.Store`）**：桌面端通过 [`openDesktopSecretStore`](../../internal/app/shell/secrets.go) 将 `mygo.Secrets` 适配为 `secret.KeychainClient` 并打开 `*secret.Store`（遵循 `ARMARI_SECRET_STORE=memory` 与 `secrets.backend` 配置，绝不静默降级）。启动阶段不触碰系统钥匙串，明文仅在请求时按需读取。
- **库数据（`armari.db`）**：业务文献、附件、标注、分块、向量、River 作业表（`river_job`、`sched_jobs`）及库内业务设置（`attachment_link_mode`、`filename_template`、`citekey_template`、embedding 模型目标标记与调度器状态 `scheduler.state.*`，见 [`libkv.go`](../../internal/app/wire/libkv.go)）全部落在库 SQLite 中。
- **隐私动态策略（[`privacy.go`](../../internal/app/wire/privacy.go)）**：`configPolicySource` 结合 `config.Manager.Generation()` 与 `device.Store.PolicyRevision()` 实现跨进程即时生效的 fail-closed 策略检查。

## 主要运行路径

### 1. 桌面启动与停机顺序（[`DesktopRuntime`](../../internal/app/shell/lifecycle.go)）

1. `main.go` 调用 `desktop.Run(appNotices...)` 内部经 [`desktop.NewHostBridge`](../../internal/transport/desktop/run.go) 注入 MCP 配置片段生成器、MCP 默认工具表与 [`serve.StartLoopbackHTTPListener`](../../internal/transport/serve/loopback.go)，随后调用 `shell.RunWithBridge(...)`。
2. `shell.RunWithBridge` 绑定 `desktop.Bind()`、`registerPDFProtocol()`，若设置 `MYGO_GENERATE` 则直接生成 `src/mygo.ts` 后退出；否则申请单实例锁并注册 `armari: / ` URL scheme、原生菜单与事件钩子。
3. `mygo.App.WhenReady` 启动 [`DesktopRuntime.Start`](../../internal/app/shell/lifecycle.go)，按序启动 6 个 `Component`：
   - `daemon`：先获取本机 UDS 所有权（`RoleDesktop`，对 `RoleAuto` 发起让位，若其他常驻进程持有 UDS 则在不打开任何数据库/worker 的状态下待机；待机期间退出可干净中止无泄漏），并拒绝外部 `daemon stop/restart` 请求而不进入 `draining`。
   - `store`：打开 `config.Manager`（开启 `StartWatch`）与 `secret.Store`，构造 `wire.Container`，调用 `c.RegisterOps` 注册全部 22 组操作到 `*op.Registry`。
   - `runtime`：调用共享 [`Container.StartRuntime`](../../internal/app/wire/runtime.go) 启动 River 调度器、外部服务探测管理、外部写入监控（`DB.WatchChanges`；每次 `data_version` 变化先计算[公开水位](../../internal/app/wire/public_watermark.go)——公开论文的 `max(updated_at)` 与数量、公开作业的最大 id 与终态/运行中数量、种子非私密论文的 `graph_expansions` 最新 `fetched_at`、订阅条目的 `max(fetched_at)` 与未读数——水位变化时发无 ID 的公开 `paper`/`job` 提示（远程客户端据此刷新外部写入），水位未变（仅私密变化）只发本地专用提示；水位读取失败按“变化”处理，提示不含数据，因此不会泄露）、自动 `.bib` 监听（[`StartAutoBibWatcher`](../../internal/app/wire/site_gate.go)）、电池暂停监控及 `event.DomainConfig` 订阅器（热重载网络/服务/语言/回环监听）。
   - `scheduler`：启动桌面挂钟定时调度器并执行过期任务 catch-up。
   - `http-listener`：按 `mcp.http_enabled` 经 `StartHTTPListener` 启动守护进程持有的回环 HTTP API + `/mcp` 监听。
   - `window`：注入动态读取 `d.Container()` 的 `HostBackend`、先安装活跃库解析器 `SetLibraryResolver(d.ActiveLibraryID)` 再注入 `(opReg, eventBus)` 到 `desktop` 绑定，设置 `deviceWindowStateStore`，同步 `ui.language`，打开主窗口；初始化隐藏的 `quickPasteManager` 浮窗，注入 `QuickPasteController`，安装最新 `ui.keymap` 对应的原生菜单并注册 `cite.quickPaste` 全局快捷键。
4. `OnQuit` 先取消 `appCtx` 再调用 `DesktopRuntime.Stop`：先停止接收新启动导入并等待在途导入收敛，再按逆序停机（注销全局快捷键并销毁快速粘贴浮窗、清除窗口与活跃库解析器绑定 → 关闭回环 HTTP/MCP 监听 → 停止挂钟调度器 → 停止共享 `ContainerRuntime` → 关闭容器与配置管理器 → 排空并停止 `daemon` UDS）。

### 2. 生产组合根一致性

- **桌面端**（[`DesktopRuntime.Start`](../../internal/app/shell/lifecycle.go)）与**无头常驻服务**（[`resident.NewHost`](../../internal/app/resident/host.go) + [`serve.Run`](../../internal/transport/serve/run.go)）共同使用 [`Container.RegisterOps`](../../internal/app/wire/ops_deps.go) 与 [`Container.StartRuntime`](../../internal/app/wire/runtime.go)（无头多库宿主运维、备份/恢复与调度器收敛至 [`internal/app/resident`](../../internal/app/resident/doc.go)），且两者均先获取 UDS 所有权再打开库与启动 River/探测/配置热重载。
- **后台升级**：`resident.NewHost` 用 `store.NeedsUpgrade` 只读检查每个非默认库；结构较旧的库不阻塞启动，由 `openUpgrades` 在后台逐个打开并迁移。期间 `Resolve` 立即返回 `unavailable`，`library.list` 标记 `upgrading`；关闭应用会取消迁移，下次启动重新执行。默认库仍在启动时同步升级；没有其他库可用时也会同步等待。
- [`ops.RegisterAll`](../../internal/app/ops/register.go) 不再从 `PaperDeps` 回退推导 `CommonDeps`，所有公共依赖由 `CommonDeps` 显式提供。
- [`TestProductionCompositionRootAllOpsWired`](../../internal/transport/parity/composition_test.go) 在 parity 级预置文献库上构建唯一生产组合根 `resident.Host`（无头与桌面两种配置），向每个已注册操作传入 schema 合法输入，断言全部真正进入处理器且零 `CodeUnavailable` 与零预分发拒绝。

### 3. 桌面宿主绑定（[`internal/transport/desktop`](../../internal/transport/desktop/host.go)）

- `Ops.Invoke(ctx, name, inputJSON)`：所有业务读写的唯一 IPC 入口，其 `DefaultCaller()` 通过 `ActiveLibraryID()`（由 `SetLibraryResolver` / `SetLibraryID` 提供）动态解析当前 `device.db` 绑定 ID（不再硬编码 `"default"`，切换库后即时生效）；桌面内嵌守护进程（`invokeFromDaemon`、`resident.backup`/`resident.restore` 及回环附件 `desktopPDFResolver`）同样将空选择器、库名（含 `"default"`）及 `library_uuid` 解析为当前活跃容器的规范绑定 ID 并拒绝非活跃或未知库；事件通过 `OpEvent` 转发 `platform/event.Bus` 到前端 `"op.event"`。
- `AppInfo`：返回应用版本与平台信息。
- `Host`：向前端暴露最小原生宿主接口——`PickFiles`、`PickDirectory`、`RevealAttachment`、`OpenAttachmentExternal`、`ExportAttachment`（SHA-256 核验 + 原生 Save 对话框 + 原子复制， Web 风格导出回退）、`ConsumePendingOpenTarget`、`ShowQuickPaste`、`HideQuickPaste`、`CopyText`、`BackupLibrary`、`RestoreBackup`、`SetDockBadge`（Go 侧深链 `openURL`、剪贴板 `readClipboard` 与菜单/快速粘贴事件派发经 [`HostBridge`](../../internal/app/shell/bridge.go) 桥接）。
- 原生菜单（[`menu.go`](../../internal/app/shell/menu.go)）：全部应用动作菜单项均以 `actions.Resolve(keymap, runtime.GOOS)` 输出的规范快捷键与唯一 Action ID（如 `file.import.files`、`settings.open`、`palette.toggle`）生成，按分组隔开并避免重复退出菜单（macOS 由 `RoleAppMenu` 提供 `Quit`）或绑定冲突快捷键，通过 `app.action` 派发至前端；设置菜单直达 `⌘,`。
- 快速粘贴浮窗（[`quickpaste.go`](../../internal/app/shell/quickpaste.go)）：独立无边框 Panel 窗口（`#/quick-paste`），按居中偏上位置显示、失焦/关闭自动隐藏；按下全局快捷键或点击菜单打开时触发 `quickpaste.shown` 事件重置并聚焦搜索框。
- 关窗后驻留菜单栏/托盘（[`tray.go`](../../internal/app/shell/tray.go)）：`window` 组件启动后用 `mygo.NewTray` 加单色模板图标（`tray_icon.png`，源 SVG 为 `resources/icon/src/armari-tray-template.svg`；macOS 随菜单栏明暗着色，Windows/Linux 在深色面板上显示为浅色），菜单为“打开 Armari / 快速粘贴 / 退出 Armari”（`trayOpenWindow`、`trayQuickPaste`、`trayQuit`，5 种语言，语言切换时由 `refreshTray` 重建）。托盘存在时主窗口的 `OnClose` 被拦截为隐藏（`bgResidency.hideOnClose`），所以重新打开是即时的且保留界面状态；真正退出（托盘“退出”、⌘Q、系统注销）经 `OnBeforeQuit` 置 `quitting` 后窗口才真关闭，并走原有 `OnQuit → DesktopRuntime.Stop` 优雅停机（调度器、River、daemon、监听逐一回收）。快速粘贴浮窗始终预加载，常驻期间全局快捷键照常可用，后台作业和本机 MCP 继续运行。macOS 点击 Dock 图标（`OnActivate`，无可见窗口）会重新显示主窗口。创建托盘失败（例如 Linux 无 StatusNotifier 宿主）时不拦截关窗：Windows/Linux 关窗即退出（`quitOnLastClose`），macOS 仍有 Dock 图标可唤回。没有“关闭时驻留”开关。
- `ReaderDev`：仅在开发模式启用的 PDF 阅读器测试入口。

## 重要约束与失败行为

- 架构测试 [`internal/archtest`](../../internal/archtest/arch_test.go) 直接拒绝任何非法分层依赖（无 `legacyRatchet` 豁免表）：依赖方向严格满足 `transport -> app -> domain -> platform`，且禁止 `transport -> domain` 与 `shell -> desktop`。
- 离线模式及未批准非回环服务严格 fail-closed；`ChangeLibraryDir` 变更 `device.db` 绑定前校验 `ARMARI_LIBRARY_DIR` 与有效根目录，提交失败时回滚目录记录与文件。

## 性能探针（仅测试）

设置 `ARMARI_PERF_TRACE=<文件>` 时，[`mainWindowURL`](../../internal/app/shell/window.go) 给主窗口加 `?armari_perf=<场景>`（`ARMARI_PERF_SCENARIO`：`start`、`scroll`、`ops`、`heap`、`all`），[`PerfProbe`](../../internal/transport/desktop/perf.go) 绑定把页面内 [`src/app/perfProbe.ts`](../../src/app/perfProbe.ts) 的测量以 JSON 行追加到该文件，并记录相对进程启动（macOS 取内核启动时间）的毫秒和 Go 内存。`heap` 场景在页面可交互 20 s 后记录 `runtime.MemStats` 分解（堆 Sys/Idle/Released、栈、其他）并写出堆 profile（`<文件>.heap.pprof`，`go tool pprof -sample_index=inuse_space`）。未设置时不绑定服务，页面也不加载探针代码。10k 种子库用 `eval/perf/seed`。

## 验证命令

## 库记忆与原生菜单

- 上次打开的库：`SwitchLibrary` 成功后写入 `device.db` 的 `meta.desktop_last_library`（[desktop_state.go](../../internal/platform/device/desktop_state.go)，无需改表结构）；桌面启动时 `defaultDesktopLibrary` 优先重开它，已解绑或打不开则回退 `default` 绑定。CLI/MCP 仍解析 `default`，不跟随桌面（测试 `TestDesktopReopensLastLibraryOnRelaunch`）。
- 原生菜单：`Edit`、`Window` 角色菜单显式传入应用自己的标题（`menuEdit`/`menuWindow`），因为 mygo 内置菜单词典只有 ja/zh-Hans/zh-Hant，德语会显示英文。

```sh
make check
CGO_ENABLED=1 go test -race -count=1 ./internal/app/shell ./internal/app/daemon ./internal/platform/config ./internal/transport/desktop ./internal/transport/httpapi ./internal/transport/mcp
```

## wizard（首次启动向导）

- 触发：桌面端 `resident.NewHost` 以 `FirstRun: true` 启动（已移除 `CreateIfMissing`）。数据目录经 [`ClassifyDataDir`](../../internal/app/resident/library_init.go) 判定：全新目录，或 `device.db` 存在但零绑定，则 `Host.NeedsSetup()` 为真，`DesktopRuntime` 不建库，`d.active` 为 nil，直到向导完成。全新目录在用户确认前不写任何文件（连 `device.db` 也由 `CreateFirstLibrary` 才创建）。数据目录及其父目录都不存在（卷缺失）仍 fail-closed；无 `device.db` 的旧版 `armari.db` 仍静默收养。已知局限：空的挂载点目录与全新目录无法区分，所以向导库页显示数据目录路径。
- 云同步提示：前端在默认目录加载后与每次改动/选择文件夹后调用 `Setup.CheckLibraryDir()`（[`transport/desktop/setup.go`](../../internal/transport/desktop/setup.go) → `config.IsCloudSyncedDir`），为真时显示本地化警告 `wizardCloudSyncWarning`（不阻止创建）。
- 完成：前端 `Setup.Status()` / `Setup.Complete()`（[`transport/desktop/setup.go`](../../internal/transport/desktop/setup.go)）→ `DesktopRuntime.CompleteSetup`（[`shell/setup.go`](../../internal/app/shell/setup.go)，拒绝相对路径）→ `Host.CreateFirstLibrary` → 与 `armari library init` 共用的 `resident.InitLibrary`。附件目录先于数据库与绑定创建，任何一步失败都撤销自己创建的文件，重试从干净状态开始；崩溃或打开失败遗留的根目录 `armari.db` 就地收养（`AdoptUnbound` 总是指向数据目录根，不会改道到 `libraries/<名>/`）。默认附件目录为 `config.DefaultLibraryDir()`（`~/armari`）。
- 默认库：名为 `default` 的绑定，否则 DB 位于数据目录根的绑定（`isDefaultBinding`）；向导创建的第一个库在根目录，因此即为默认库，重启后 `Host.Resolve("")` 稳定。无 `-L` 的 `armari library init` 在已有以其他名字存在的根目录库时拒绝。库名不得含路径分隔符或为点名。
- 向导期间到达的启动导入路径只保存在本次运行的内存里（`DesktopRuntime.pendingLaunch`，无持久化队列）；`CompleteSetup` 成功后一次性交给 `SubmitLaunchImport` 导入，用户退出向导则随进程丢弃。测试 `TestDesktopFirstRunWizardImportsLaunchPDF`。
- 测试夹具：`scripts/desktop-test.sh launch` 默认先对测试目录执行 `armari library init`，应用直接进入库；`ARMARI_TEST_WIZARD=1` 保留向导。Go 测试用 `completeSetupForTest` / `completeDesktopSetup`。
- **公开水位测试的确定性**：`TestPolledChangeTickIsPublicOnlyWhenPublicWatermarkMoves` 不再用固定的 2 秒等待。run-on-start 的两个周期任务在负载高时可能数秒后才入库，每次入库都会移动公开水位；测试先等两行 `river_job` 出现，再用仅私密的屏障写入直到轮询器连续两次只发本机 tick，之后按事件等待而不是睡眠。

## 备份与恢复、Dock 角标（backupui）

- `Host.BackupLibrary(includeLinked)`：原生文件夹选择器选父目录，在其中新建 `armari-backup-<时间戳>` 子目录，经 `HostBackend.BackupLibrary` → `resident.Host.HandleResidentBackup`（与 CLI `armari backup` 同一处理器，校验失败报错）写入完整备份，返回 `{done, dir, files, verified}`；取消选择器返回 `done=false`。
- 备份遇到磁盘上缺失的受管文件时不再失败：这些文件只记入备份报告，`BackupResult` 带 `missing`/`changed`/`warnings`（= 两者之和）计数和备份目录 `dir`（前端展示留待后续任务）；真正的校验失败（哈希不符、复制错误）才报错，并删除本次新建的 `armari-backup-*` 目录。
- `Host.RestoreBackup()`：先选备份目录，再选父目录，在其中新建 `armari-restored-<时间戳>` 并经 `HandleResidentRestore` 恢复（表结构指纹不符、目标与任何已绑定库重叠都被拒绝）。恢复只创建一个新的数据目录，**不替换当前库**，所以不需要重启；结果里给出新数据目录与附件目录。设置 → 存储页的“备份与恢复”区在恢复前弹出确认对话框说明这一点。
- 设置 → 存储页同一处还有“引用键模板”（`citation-template.get/set`，库级设置，服务端用 `cite.ValidateKeyTemplate` 校验占位符）。
- `Host.SetDockBadge(count)`：仅 macOS 调用 `mygo.App.SetBadgeCount`，0 清除。前端 `bindDockBadge`（[dockBadge.ts](../../src/shell/dockBadge.ts)）把侧栏的“待确认”数（`needsReviewCount`， 只写“程序坞角标”，此处取需要用户处理的待确认数）同步过去，未知数不改动角标（所以快速粘贴窗口不会清掉它）。
- 测试：`TestContainerHostBackendBackupAndRestore`（真实运行时与 SQLite 临时目录）、`TestHostBackupAndRestoreUsePickedFolders`、`TestHostSetDockBadgeClampsNegative`；前端 `backup.test.ts`、`citationTemplate.test.ts`、`dockBadge.test.ts`。

## 启动本机解析服务

- `Host.ParseServicesStatus()` / `Host.StartParseServices()`（[host.go](../../internal/transport/desktop/host.go)）是仅桌面的宿主动作，逻辑在 [internal/app/parsedocker](../../internal/app/parsedocker/parsedocker.go)（不引用 mygo，也不经 HostBackend，因为不涉及库）。
- 检测：先在 `PATH`，再在 `/usr/local/bin`、`/opt/homebrew/bin`、`/Applications/Docker.app/Contents/Resources/bin`、`~/.docker/bin` 里找 `docker`（从 Finder 启动的应用没有终端的 `PATH`）；找到后用 8 秒超时跑 `docker info`，得到 `not_installed` / `not_running` / `ready`。子进程的 `PATH` 前置 docker 所在目录，使 `docker-credential-desktop` 等辅助程序可解析。
- 启动：只用 argv 调 `docker compose -f <数据目录>/parse-services/compose.yaml -p armari-parse up -d`（超时 30 分钟，首次要拉数 GB 镜像）。compose 文件由 [deploy/deploy.go](../../deploy/deploy.go) 用 `go:embed` 嵌入 `deploy/compose.yaml`，写入时先写临时文件再改名，所以与手动运行的是同一个文件、不会漂移。守护进程未运行时不写文件也不跑 compose。结果是状态枚举（`started` / `failed` 带输出末尾 2 KB / `not_running` / `not_installed`），由页面本地化；只有本地写文件失败才返回错误。
- 前端：设置 → 解析器页的“本机解析服务（Docker）”行（[SettingsParseDockerSection.ts](../../src/features/settings/view/SettingsParseDockerSection.ts)，状态 [parseDocker.ts](../../src/features/settings/state/parseDocker.ts)），仅在桌面宿主检测到 Docker 时显示，网页版不显示。启动成功后立即调用 `service.probe`，让下方服务列表刷新；**启动不会自动启用 GROBID/docling**，页面提示用户自己在下方开启。没有提供“停止”按钮，要停用运行 `docker compose -p armari-parse down`。
- 测试：`parsedocker_test.go`（临时目录里的假 `docker` 脚本：未安装、在额外目录找到、守护进程未运行、compose 失败、嵌入文件与写出文件一致、argv 与日志）、`TestParseServicesHostActions`、`parseDocker.test.ts`、`SettingsParsersSection.test.ts` 的 Docker 行用例；ui-lint 视图 `settings-parsers-docker-{available,starting,started,failed,not-running}`。没有对真实 Docker 做过实测。
