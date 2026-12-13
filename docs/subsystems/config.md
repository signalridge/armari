# config：TOML 设备配置、校验、原地写回与文件监听

## 职责和边界

`internal/platform/config` 负责管理设备级单一配置文件 `config.toml`及平台目录解析。

- **拥有**：
  - `config.toml` 单一文件加载与路径解析（[`ConfigPath`](../../internal/platform/config/dirs.go)、[`ResolveConfigPath`](../../internal/platform/config/dirs.go)）以及仅限启动的运行时覆盖（[`ResolveRuntimeOverrides`](../../internal/platform/config/dirs.go)）。
  - 单一 Go schema 结构体 [`Config`](../../internal/platform/config/schema.go)（含 `toml`、`sensitive`、`reload` 标签）、默认值 [`DefaultConfig`](../../internal/platform/config/schema.go)、反射键索引 [`SchemaKeys`](../../internal/platform/config/schema.go) 与动态键解析 [`ResolveKey`](../../internal/platform/config/schema.go)。
  - 由结构体标签索引派生的精确键名解码、全量与域钩子（`Options.Validator`）校验、未知键检测与近似名提示、安全段（`privacy`、`mcp.write`、`mcp.http`、`secrets`）隔离降级（[`validate.go`](../../internal/platform/config/validate.go)）。
  - 基于 `github.com/pelletier/go-toml/v2/unstable/edit` 的保留注释、键序与未知键的原地编辑（含动态映射逐项补丁与内联密钥引用类型化原地替换），以及临时文件同步 → 备份暂存 → 提交前版本号复核 → 原子重命名替换（[`editTOML`](../../internal/platform/config/edit.go)、[`stageTempFile`](../../internal/platform/config/edit.go)）。
  - 并发读写、内容哈希版本控制、无通道单调世代号 [`(*Manager).Generation`](../../internal/platform/config/manager.go)、通过 `Options.EventBus` 向 [`internal/platform/event.Bus`](../../internal/platform/event/bus.go) 发布 `DomainConfig` 变更通知、单一写入入口 [`(*Manager).Apply`](../../internal/platform/config/manager.go) 与基于 `fsnotify` 的手改监听 [`(*Manager).StartWatch`](../../internal/platform/config/watch.go)。
  - 密钥引用类型 [`SecretRef`](../../internal/platform/config/schema.go)（仅非空单源 `{env}`、`{file}`、`{store}`）、与 `internal/platform/secret.Store` 对接的 [`ToSecretRef`](../../internal/platform/config/schema.go) / [`NewSecretStoreResolver`](../../internal/platform/config/schema.go)，以及遵循 [`internal/platform/errs`](../../internal/platform/errs/errs.go) 错误码和 `CommitNotCommitted` 语义的结构化错误包装。
- **不拥有**：
  - 密钥后端的具体实现与解析（归 `internal/platform/secret`，任务 R1c）。
  - 设备 × 库状态与逐库授权（逐库有效 `network_mode`、允许导入目录 `mcp.allowed_dirs`、库写入授权、远程发布授权、已批准外部服务列表、窗口状态与运行时额度账本，均归 `internal/platform/device`，任务 R1c / R2）。`config.toml` 仅保存应用级默认值（如 `privacy.default_network_mode`、全设备 MCP 工具偏好与回环 HTTP 配置）。
  - 远程访问完整配置 schema（归 R5）。
  - 库内业务数据配置如引用键模板、默认引用样式（归库数据库 `armari.db`，由 [`internal/app/wire/libkv.go`](../../internal/app/wire/libkv.go) 与 [`internal/app/ops/cite.go`](../../internal/app/ops/cite.go) 读写）。
  - 不提供任何旧表兼容层或历史配置迁移（R2d 已删除 `legacy_compat.go`，`Manager` 是唯一的设备配置路径）。

## 数据的唯一来源

- **配置文件**：macOS 固定为 `~/.config/armari/config.toml`（不读取 `XDG_CONFIG_HOME`），Linux 为 `$XDG_CONFIG_HOME/armari/config.toml`（默认 `~/.config/armari/config.toml`），Windows 为 `%APPDATA%\armari\config.toml`。配置分层仅有两层：**内置默认（[`DefaultConfig`](../../internal/platform/config/schema.go)）→ `config.toml`**。
- **启动覆盖（不写回）**：仅允许配置路径（flag / `ARMARI_CONFIG`）、数据目录（flag / `ARMARI_DATA_DIR`）、serve 监听地址（flag / `ARMARI_SERVE_LISTEN`）与既有 `ARMARI_LIBRARY_DIR` 覆盖，永不写入 `config.toml`。显式指定路径（`MustExist: true`）在每次读取/写入时均强制要求文件存在。
- **Schema 定义**：[`Config`](../../internal/platform/config/schema.go) 结构体为唯一来源；`ui` 只有 `language`、`theme`、`keymap`（`actionId -> shortcut` 映射，校验重复快捷键；不提供字体与字号设置，只用系统字体）；没有 `[proxy]` 节（出站代理从未接入传输层，已删除）；`mcp.tools` 为 `toolName -> bool` 映射（仅设备级；本机 MCP 的写入类/联网类工具还需该库在 `device.db` 的 `library_mcp_policy.write_enabled` 为开，二者取交集；不硬编码生产工具清单：未传入 `Options.MCPToolDefaults` 时只应用文件显式键值；R2 传入操作注册表默认值）。[`TestSchemaTagsComplete`](../../internal/platform/config/schema_test.go) 与 [`TestKeysAreWhatTheSaveWrites`](../../internal/platform/config/schema_test.go) 守卫标签与往返一致性。
- **版本号（Revision）**：文件字节的 SHA-256 十六进制摘要（空/未创建默认文件为 [`EmptyRevision`](../../internal/platform/config/manager.go)）。

## 主要运行路径

- **打开与读取** [`Open`](../../internal/platform/config/manager.go)：
  - 文件不存在：默认路径使用 [`DefaultConfig`](../../internal/platform/config/schema.go)；`MustExist: true` 时返回错误。
  - 非 `os.ErrNotExist` 的读取错误：直接返回错误，绝不回退为默认值。
  - TOML 解析与逐项校验 [`loadFromBytesWithRegistry`](../../internal/platform/config/validate.go)：
    - 通过 [`schemaChildKeys`](../../internal/platform/config/schema.go) 从结构体标签索引派生精确大小写过滤集合，防止大小写错拼键（如 `[ui] Theme`）误落入有效字段。
    - `mcp.tools` 逐个工具独立解码：单个写入工具值非法仅禁用 `mcp.write`（写入类工具被显式写成 `false`），不影响已明确禁用的只读工具限制；该锁定对本机 MCP 同样生效——即使库的写入开关已打开，被锁定的工具仍不可用；传入 `Options.MCPToolDefaults` 时未知工具名发出警告并排除出有效配置，原样保留于文件。
    - 非安全段未知键：发出 `WarningUnknownKey` 警告（带 Levenshtein 近似名提示），写回时保留。
    - 安全段（`privacy`、`mcp.write`、`mcp.http`、`secrets`）出现未知键、类型错误或校验错误：仅禁用该对应能力；若同一文件在语法有效的前提下同时存在普通段错误，仍立即施加有效安全段变更/撤销与安全段降级，并在 `LastError` 合并报告两类诊断。
    - `config_version > CurrentConfigVersion`：照常加载，按已知字段运行，`Snapshot.HigherVersion` 为真并附 `newerVersion` 警告；`Apply` 以 `ErrUnsupportedVersion` 拒绝任何写入，文件永不被改写。选择“拒绝保存”而不是“保留未知键写回”：新版本可能改变已知键的含义，旧版本写回会把新版语义写坏。
    - `config_version` 不是正整数（0、负数、非整数）或整份 TOML 语法错误：`Open` 不失败，整份按内置默认值运行（安全能力 privacy/mcp.write/mcp.http/remote 按关闭处理，`failClosedDefaults`；热重载遇到时保留上一份有效配置），校验钩子失败只重置其覆盖的段（`repairForValidator`），诊断放在 `Snapshot.LastError`，文件不改写。普通段单个值无效：仅该段用默认值；安全段失效：仅关闭对应能力。读文件本身失败（权限、`MustExist` 缺失）仍返回错误。
    - 版本较旧（`1 <= v < activeConfigVersion`）：`Open`/`Reload` 经 [`migrateFile`](../../internal/platform/config/migrate.go) 依次执行登记的 `vN→vN+1` 步骤（`migrationSteps`，1.0 前为空，无任何旧格式兼容），先备份（`config.toml.v<原版本>.bak`，已存在则加 UTC 时间戳；不用被 `Apply` 轮换的 `.bak`），再临时文件 + `rename` 原子替换；写入前复核文件未被他人改动。失败时文件原样保留，`Snapshot.Migration.Error` 记录原因，`Apply` 拒绝编辑未迁移的旧文件。`Options.ReadOnly`（doctor、CLI 只读命令）永不迁移。
    - 用户通知：[`Snapshot.Notices()`](../../internal/platform/config/migrate.go) 汇总 `loadError`/`sectionDisabled`/`newerVersion`/`migrated`/`migrationFailed`；桌面写日志，`serve` 写 stderr 与日志，界面经 `setting.get` 的 `notices` 在启动时各弹一次提示（i18n 键 `configNewerVersion` 等），`armari doctor` 的 `config` 检查报告版本与状态（较新为 warn，无效为 fail）。
- **单一写入入口** [`(*Manager).Apply`](../../internal/platform/config/manager.go)：
  1. 在互斥锁下重读磁盘文件（保留 `m.mustExist` 约束）并核对 `expectedRevision` 与当前内容哈希；不匹配返回 `ErrRevisionConflict`。
  2. 若已有文件存在 TOML 语法错误、更高 `config_version` 或尚未迁移的较低版本，拒绝覆盖。
  3. 通过 [`ResolveKey`](../../internal/platform/config/schema.go) 校验所有变更键及类型：当传入 `Options.MCPToolDefaults` 时，未知工具名记录警告并在结果中标为 `Applied: false, Reason: "unknownTool"` 而不写入文件；`ui.keymap` 与 `mcp.tools` 整段补丁逐项写入，不删除父表。
  4. 调用 [`editTOML`](../../internal/platform/config/edit.go)（`unstable/edit`）在内存中生成候选文件，并立即用**与运行时相同的加载器** [`loadFromBytesWithRegistry`](../../internal/platform/config/validate.go) 计算生效状态。
  5. 若任一普通段或安全段校验失败、或变更触及已因故障被禁用的安全能力、或 `Options.Validator` 返回错误、或核对当前磁盘文档（`beforeRaw` vs `afterRaw` 分段路径，含未知兄弟键）发现未变更路径受损，则在触盘前整批拒绝。
  6. 依次执行：`stageTempFile` 暂存新文件并 `fsync` → `stageTempFile` 暂存 `.bak` 并 `fsync` → 提交前再次读取并核对磁盘版本号（若被手改则清理临时文件并返回 `ErrRevisionConflict`）→ 原子重命名 `.bak` 与 `config.toml` → 递增 `Generation()`。
- **手改监听** [`(*Manager).StartWatch`](../../internal/platform/config/watch.go)：
  - 若先前监听器的上下文已取消且尚未完全退出，`StartWatch` 在锁外等待旧 `watchLoop` 结束后再启动新监听器；先注册 `fsnotify` 目录监听、再立即执行一次 [`(*Manager).Reload`](../../internal/platform/config/manager.go)。
  - 使用无通道的 `Generation()` 计数器替代同步回调，消除监听器回调内调用 `Close()`/`StopWatch()` 的死锁风险；当配置通过 `Options.EventBus` 注入事件总线时，每次 `Generation()` 递增（`Apply`、`Reload`、`StartWatch`）都在释放 `m.mu` 后发布 `event.DomainConfig`。

## 状态转换

- **默认安全初态**：新装/空配置默认为 `privacy.default_network_mode = "offline"`、`services.embedding.provider = "builtin"`、`services.embedding.profile = "fast"`、`services.embedding.rerank_enabled = false`、`services.embedding.rerank_top_k = 10`（硬上限 `30`）、`mcp.http_enabled = false`（仅允许 `localhost` 或 `netip.ParseAddr` 解析为回环地址的 IP，默认端口 `43115`）、`logging.include_content = false`；`mcp.tools` 在未提供注册表默认时为空映射，仅应用文件显式配置；本机 MCP 的每库策略（写入开关、导入目录、私密可见）不在 `config.toml`，而在 `device.db`。
- **降级状态**：安全段失效时 `Capabilities` 对应布尔位翻为 `false` 且 `SectionErrors` 记录原因；修正配置并重载后恢复 `true`。

## 重要约束

- **密钥引用、后端枚举与 URL 安全**：`SecretRef` 显式存在时必须且仅有一个非空源（`env`、`file` 或 `store`），`{}`、`command`（含空列表）或未知字段一律报错拒绝（通过 `errs` 返回结构化错误码 `unsupported` / `invalidArgument`）；`secrets.backend` 与 `internal/platform/secret.BackendKind` 对齐（`""`、`keychain`、`headless_readonly`、`plaintext_file`、`memory`），且为 `plaintext_file` 时要求配置绝对路径 `secrets.file_path`。URL 禁止 userinfo 及名称（不区分大小写）包含 `token`、`key`、`secret`、`signature`、`credential`、`auth`、`password` 的查询/片段参数，且诊断不回显凭据值。
- **本机路径校验**：`secrets.file_path` 按原样存储值（不 `TrimSpace`）使用当前运行操作系统的绝对路径规则校验（`filepath.IsAbs`）。
- **纯 Go**：全程 `CGO_ENABLED=0`，无 C 依赖。

## 失败时的行为

- 磁盘读取失败或 `MustExist: true` 文件消失：返回错误，保留 `lastGood` 且不重建文件。
- 修订号冲突（含暂存后提交前检测到外部修改）：`Apply` 返回 `ErrRevisionConflict`，清理临时文件，不改写 `config.toml` 或 `.bak`。
- 任一键校验失败、未知键传入 `Apply`、或触及已禁用安全能力：整批拒绝并保留原文件与原快照。
- 整文件 TOML 语法错误：保持 `lastGood`、暴露错误、不覆盖坏文件。
- 安全段配置出错：仅关闭该安全能力并强制 fail-closed，即使同文件普通段有校验错误也立即生效有效安全撤销与降级。

## 验证命令

```sh
CGO_ENABLED=0 go test -count=1 ./internal/platform/config ./internal/archtest
CGO_ENABLED=1 go test -race -count=1 ./internal/platform/config/...
make check
```

## 默认库目录与云同步检测

`DefaultLibraryDir` 在 macOS、Linux 为 `~/armari`，Windows 为 `%USERPROFILE%\armari`（不放在常被云盘同步的 `Documents` 下）。[`IsCloudSyncedDir`](../../internal/platform/config/cloudsync.go) 是廉价的尽力检测：macOS 看路径是否在 `~/Library/Mobile Documents`、`~/Library/CloudStorage` 下，或路径及其到 `$HOME` 之间的祖先带 `com.apple.file-provider-domain-id` 扩展属性（`x/sys/unix.Getxattr`，纯 Go）；Windows 看 `%OneDrive%`、`%OneDriveConsumer%`、`%OneDriveCommercial%`；Linux 恒为否。`library init`、`library move`（输出 `warning` 字段）和 `armari doctor`（`library_cloud_sync` 警告）使用英文 `CloudSyncWarning`（CLI 本身未本地化），桌面向导用 5 种语言的 `wizardCloudSyncWarning`。
