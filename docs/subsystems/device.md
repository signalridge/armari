# device：本机设备状态库（`device.db`）

## 职责和边界

`internal/platform/device` 负责管理数据目录下的本机状态库 `<dataDir>/device.db`，存放所有与当前设备绑定、不应随文献库备份迁移的状态：

- **拥有**：库登记与物理路径/身份唯一配对（`library_bindings`）、按 `(library_id, purpose, normalized_origin)` 粒度的外部服务出站批准与撤销（`outbound_approvals`）、PAT 与 OAuth 令牌的 SHA-256 摘要存储与检索原语（`tokens`，含派生令牌边界与令牌族撤销）、跨库共享配额与冷却账本及串行化持久化（`quota_counters`）、每库本机 MCP 策略（`library_mcp_policy`：写入开关、导入目录 JSON 数组、私密可见；`GetMCPPolicy` / `SetMCPPolicy`，损坏行返回 `ErrCorruptMCPPolicy` 并附默认关闭策略，随库绑定级联删除）、桌面窗口几何状态（`window_states`）、以及 90 天 / 7 天分期保留的安全审计日志与清理接口（`audit_logs`）。
- **不拥有**：`device.db` 的建库、指纹校验、跨进程文件锁、事务与连接池管理（直接复用 [`internal/platform/store`](store.md)）；`armari.db` 备份与恢复（`store` 永不打包或覆盖 `device.db`）；PAT 明文签发与 OAuth 协议流程（由 R5 认证层构建）；审计日志定时调度调用（由 R2 常驻进程启动及每日触发）；配置文件 `config.toml`；密钥明文存取（见 [`secret.md`](secret.md)）。

## 数据的唯一来源

- **结构定义**：`migrations/device/` 下连续编号的 SQL 迁移序列（基线 [migrations/device/0001_init.sql](../../migrations/device/0001_init.sql) 与后续 `0002_*.sql`…）嵌入于 [migrations/device/migrations.go](../../migrations/device/migrations.go) 的 `FS`，复用 `store` 的自动备份与前向增量迁移机制。
- **结构指纹与进程锁**：复用 [`store.Open`](../../internal/platform/store/store.go) / [`store.OpenExisting`](../../internal/platform/store/store.go)（通过 `DBFileName: "device.db"` 与 `LockFileName: "device.lock"`），与 `armari.db` 共存同一 `dataDir` 且锁互不干扰。
- **策略版本**：`meta['policy_revision']` 在修改库联网模式、批准或撤销出站服务、撤销令牌时在同一 SQLite 事务内单调递增，供上层核对最新已提交策略。

## 主要运行路径

- **打开与校验**（[`Open`](../../internal/platform/device/device.go)、[`OpenExisting`](../../internal/platform/device/device.go)）：复用 `store` 的只读探查与 SHA-256 结构指纹比对；若既有 `device.db` 缺少指纹或指纹不匹配，返回包装了 `ErrSchemaMismatch` 的错误并包含 `dataDir` 路径，绝不自动删除或改写任何文件字节。
- **库配对与出站批准**（[`libraries.go`](../../internal/platform/device/libraries.go)、[`approvals.go`](../../internal/platform/device/approvals.go)）：
  - [`RegisterLibrary`](../../internal/platform/device/libraries.go) 与 [`UpdateLibraryAttachmentDir`](../../internal/platform/device/libraries.go) 先解析真实路径（`EvalSymlinks`），再通过文件身份（`os.SameFile`）和目录身份（[`store.SameDirectory`](../../internal/platform/store/backup.go)）拒绝同一物理数据库文件或同一附件目录的重复绑定（显式保留不同路径的恢复副本重新绑定）。
  - [`NormalizeOrigin`](../../internal/platform/device/approvals.go) 将 URL 规范化为小写 `scheme: / host:port`（显式补齐 80/443，括号化 IPv6，拒绝内嵌 userinfo）。
  - [`ApproveOutbound`](../../internal/platform/device/approvals.go) 与 [`RevokeOutboundApproval`](../../internal/platform/device/approvals.go) 通过 `revoked_at` 软撤销并结合部分唯一索引 `outbound_approvals_active` 保证每个有效 `(library_id, purpose, normalized_origin)` 至多一条记录，撤销后允许重新批准。
- **令牌哈希原语**（[`tokens.go`](../../internal/platform/device/tokens.go)）：
  - [`StoreTokenHash`](../../internal/platform/device/tokens.go) 校验 64 位小写 SHA-256 十六进制摘要、绑定库必须已有非空 `library_uuid`、作用域属于固定集合 `{armari:read, armari:content, armari:online, armari:write}`、必须有未来过期时间，并严格区分 `ToolAllowlist == nil`（该层不限）与非空零长度切片 `[]string{}`（全部拒绝）。
  - [`LookupTokenByHash`](../../internal/platform/device/tokens.go) 按摘要检索并校验未撤销、未过期；派生令牌（`parent_id` 非空）创建和每次查询均重新套用签发者寿命、作用域与工具白名单边界；[`RevokeToken`](../../internal/platform/device/tokens.go) 级联撤销派生子令牌，[`RevokeTokenFamily`](../../internal/platform/device/tokens.go) 撤销整族 OAuth 令牌。
- **额度账本**（[`quota.go`](../../internal/platform/device/quota.go)）：[`QuotaTracker`](../../internal/platform/device/quota.go) 启动时从 `quota_counters` 加载，在内存中原子执行 `Reserve` / `RecordRetryAfter`；`Flush` 通过 `flushMu` 将"快照 → 提交 → 确认已刷序列号"全过程串行化，防止并发刷盘相互回滚，同时保持内存 `Reserve` 在磁盘 I/O 期间不阻塞；`StartPeriodicFlush` / `Stop` 在 `loopMu` 下持有独立完成通道避免停启竞争。
- **窗口状态与审计日志**（[`window_state.go`](../../internal/platform/device/window_state.go)、[`audit.go`](../../internal/platform/device/audit.go)）：[`RecordAudit`](../../internal/platform/device/audit.go) 在 `AuthFailed == false` 时自动剥离 `SourceAddr`；[`PruneAuditLogs`](../../internal/platform/device/audit.go) / [`PruneAuditLogsAt`](../../internal/platform/device/audit.go) 在单事务内删除超过 90 天的记录并清空超过 7 天的 `source_addr`（由 R2 常驻进程在打开与每日定时调用）。

## 重要约束

- 不在 `device.db` 中存放任何密钥明文、令牌明文或令牌前缀。
- `internal/platform/device` 不导入 `mygo`，也不直接读写业务文献表。
- 恢复文献库备份（`store.Restore`）不会触碰或清除 `device.db` 中的批准、绑定或本机密钥（由 [`restore_test.go`](../../internal/platform/device/restore_test.go) 覆盖）。

- **库 UUID 配对**：绑定里的 `library_uuid` 必须等于库数据库 `meta.library_uuid`（见 [store](store.md)）。[`AdoptLibraryUUID`](../../internal/platform/device/libraries.go) 只在绑定的 UUID 为空时写入，从不覆盖已有值；生产代码总是带着库数据库的 UUID 注册（`library init`、首次打开未绑定库），空 UUID 只会来自直接调用设备 API 的场景（测试）。打开时不符的处理见 [library](library.md)。

## 失败时的行为

- 结构指纹不一致或缺失：返回 `ErrSchemaMismatch`，保持既有 `device.db` 逐字节不变。
- `device.lock` 锁冲突：返回包装了 `ErrLockBusy` 的错误。
- 令牌过期/已撤销：分别返回 `ErrTokenExpired`、`ErrTokenRevoked`。
- 额度耗尽或处于 `Retry-After` 冷却期：分别返回 `ErrQuotaExceeded`、`ErrCooldownActive`。

## 验证命令

```sh
CGO_ENABLED=0 go test -count=1 ./internal/platform/device
CGO_ENABLED=1 go test -race -count=1 ./internal/platform/device
make check
make race
```
