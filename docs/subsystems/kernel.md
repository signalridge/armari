# kernel：错误、事件与操作内核

统一错误表、进程内事件总线、操作注册表、契约生成、架构边界守护以及基础测试夹具。

## 职责和边界

- **`internal/platform/errs`**：定义 [`Error`](../../internal/platform/errs/errs.go)（`Code`、`Message`、`Details`、`Retryable`、`RequestID`、`CommitState`）、[`Warning`](../../internal/platform/errs/errs.go) 以及单一码表 `codeTable`，将同一错误码映射到 CLI 退出码（`0/1/2/3/4/5/6/130`；其中 `CommitUnknown` 按 `1` 退出，避免未知提交状态被当作 `notCommitted` 退出码 `6`）、HTTP 状态与认证质询策略（`401` 与 `403 insufficientScope` 带质询，`403 policyDenied` 永不带质询）以及 MCP 错误（协议级 `-32602`/`-32603` 或工具 `isError: true`）。
- **`internal/platform/event`**：提供有界、慢消费者不阻塞、溢出丢弃并带 `Epoch`/`Seq` 和 `Generation{Paper, Job, Config}` 合并的进程内广播 [`Bus`](../../internal/platform/event/bus.go)（串行化序列分配与非阻塞投递以保序）与缺口检测器 [`GapTracker`](../../internal/platform/event/bus.go)（在 `epoch` 变化时先重置序号再判缺口并丢弃陈旧包）。`Envelope.LibraryID` 标记事件来自哪个库：`Bus.Scoped(id)` 返回共享同一序列、订阅者和历史的视图，其 `Publish` 给每个信封打上库 ID（`BindLibrary` 可在库打开后补绑），`Coalesce` 按（领域、库）分别合并；配置等进程级事件不带库 ID。真相仍在 SQLite，事件只提示消费者重读。
- **`internal/app/op`**：操作内核，完全不依赖 `domain/*` 与 `transport/*`。负责 [`Caller`](../../internal/app/op/caller.go)（含 `CanSeeContent()` 守卫 `armari:content`）、表面声明 [`Surfaces`](../../internal/app/op/registry.go)（CLI/MCP/Desktop/HTTP 四端显式 `On`/`LocalOnly`/`Off(reason)`）、`Spec.PositionalArgs`（声明式 CLI 位置参数绑定与验证）、泛型注册 [`Register`](../../internal/app/op/registry.go)（使用 `github.com/google/jsonschema-go/jsonschema` 推导输入输出 JSON Schema，并为 `Selector`、`Scope`、`AsyncOutcome`、`PatchField` 提供显式 `oneOf` 约束）、固定选项的 `encoding/json/v2` 单次编解码（[`Marshal`](../../internal/app/op/codec.go) / [`Unmarshal`](../../internal/app/op/codec.go)，camelCase 字段）、共享输入输出原语（[`Selector`](../../internal/app/op/inputs.go)、[`Scope`](../../internal/app/op/inputs.go)（含 `collection` 同级的 `recursive`）、[`Page`](../../internal/app/op/inputs.go)、[`Cursor`](../../internal/app/op/inputs.go)、[`PatchField`](../../internal/app/op/inputs.go)、RFC 7396 [`ApplyMergePatch`](../../internal/app/op/inputs.go)（基于 `jsontext.Value` 保留 64 位整数精度）、[`CheckRevision`](../../internal/app/op/inputs.go)、[`PackWithinBudget`](../../internal/app/op/inputs.go)（纯 `maxBytes` 预算并经 `PageResult.WithEncodedBytes` 复用已编码字节）、[`WaitShort`](../../internal/app/op/inputs.go)）、幂等回执事务辅助 [`RunIdempotentTx`](../../internal/app/op/idempotency.go) / [`RunIdempotentProjected`](../../internal/app/op/idempotency.go) 以及有针对性的动词检查 [`ValidateRegistryContracts`](../../internal/app/op/registry.go)（`VerbSynonymBlacklist` 与 `AntonymPairs`，允许领域动词）。
- **`internal/app/ops`**：按名词向 `op.Registry` 注册全部 23 组领域操作（汇总于 [`RegisterAll`](../../internal/app/ops/register.go)，要求显式提供 `CommonDeps`，不再从 `PaperDeps` 回退；包含 CLI-only 的 `library.move`），并由 [`wire.Container.RegisterOps`](../../internal/app/wire/ops_deps.go) 在桌面与 `armari serve` 两个生产组合根统一装配。
- **`internal/app/op/gen` 与 `internal/tools/armari-gen`**：从注册表导出确定性契约快照 [`contracts/ops.lock.json`](../../contracts/ops.lock.json) 与前端 TypeScript 契约类型 [`src/api/ops.gen.ts`](../../src/api/ops.gen.ts)（含判别联合及标有 `RequiresDesktopRevision` 操作的必填 `expectedRevision`）。
- **`internal/archtest`**：通过 Go AST 导入分析守住依赖方向（`transport -> app -> domain -> platform`，`legacyRatchet` 已清零、`mygo` 仅限 `desktop` 与 `shell` 及非测试 `locales/catalog_gen.go` 的 i18n 子包、无头闭环不含 `mygo`、`op` 与 `domain` 互不引用、`testkit` 不进生产代码、全程无 cgo）、测试命名规范（仅 `wire`、`ops` 暂留过渡白名单）以及 `domain/model` 纯净度与多消费包约束（`TestDomainModelPurityAndMultiConsumer`）。
  - `TestProductionCodeDoesNotUseForTestHelpers`（[fortest_calls_test.go](../../internal/archtest/fortest_calls_test.go)）：全仓库非 `_test.go` 文件不得**引用**任何以 `ForTest` 结尾的标识符（调用、方法值、带括号或泛型调用都算；声明本身除外）。测试专用设置器（如同步引擎的 `SetVisibilityCheckerForTest`、`SetLockStaleTimeoutForTest`）会削弱公开仓库 PDF 拒绝、锁租约裕度等生产不变量。例外是显式列出的三个配置字段 `AllowInsecureLoopbackForTest`、`DisableSecureCookieForTest`、`AllowLoopbackCIMDForTest`，新增一个需要评审；解析失败会让测试失败；`testdata/` 被跳过。
- **`internal/transport/parity`**：四端一致性夹具（[`parity_harness_test.go`](../../internal/transport/parity/parity_harness_test.go)、[`parity_inputs_test.go`](../../internal/transport/parity/parity_inputs_test.go)、各端测试 [`desktop_transport_test.go`](../../internal/transport/parity/desktop_transport_test.go) / [`cli_transport_test.go`](../../internal/transport/parity/cli_transport_test.go) / [`http_transport_test.go`](../../internal/transport/parity/http_transport_test.go) / [`mcp_transport_test.go`](../../internal/transport/parity/mcp_transport_test.go) 与一致性矩阵 [`parity_test.go`](../../internal/transport/parity/parity_test.go)）通过 `wire.Container.RegisterOps` 装配全部真实后端（零 `unwiredSmoke`），在单份临时 SQLite 文献库上验证每个已注册操作在 Desktop、CLI、MCP、HTTP 四端返回一致结果、错误码与远端隔离。
- **`internal/testkit`**：提供基于 `t.TempDir()` 真实 SQLite 的合成库生成器 [`NewLibrary`](../../internal/testkit/testkit.go)、[`VisibilityFixture`](../../internal/testkit/testkit.go) 与不污染全局 `http.DefaultTransport` 的离线客户端 [`OfflineTransport`](../../internal/testkit/testkit.go) / [`NewOfflineHTTPClient`](../../internal/testkit/testkit.go)。
  - **HTTP 回放**：[`NewReplayer`](../../internal/testkit/replay.go) 是一个 `http.RoundTripper`，按「方法 + URL（查询参数排序、密钥参数遮蔽）+ 脱敏后请求体哈希」从 cassette JSON 取响应；未命中时报错并写入测试日志。cassette 的 `body_file` 可引用同目录相对路径下的已有夹具。设置 `ARMARI_RECORD=1`（`CI` 非空时忽略）进入录制模式：未命中的请求走真实网络，响应脱敏后追加写入 cassette。默认脱敏查询参数 `api_key`/`key`/`token`/`mailto` 等、`Authorization`/`Cookie`/`Set-Cookie`/`X-Api-Key` 头、邮箱、Bearer/Basic 凭据与 `sk-` 密钥，可用 [`WithRedactor`](../../internal/testkit/replay.go) 追加。
  - **默认无网络**：[`replay.go`](../../internal/testkit/replay.go) 的 `init` 把 `http.DefaultTransport` 换成克隆自它的 `*http.Transport`，仅其拨号函数拒绝非环回地址（类型不变，`Clone()` 它的代码照常工作）。因此导入 testkit 的测试二进制不会意外访问外网；录制模式下不安装。未导入 testkit 的包不受保护。

## 数据的唯一来源

- **错误码与警告码映射**：[`internal/platform/errs/errs.go`](../../internal/platform/errs/errs.go) 中的 `codeTable`。
- **操作契约与 Schema**：[`internal/app/ops`](../../internal/app/ops/register.go) 向 `op.Registry` 的泛型注册，由 `internal/tools/armari-gen` 冻结至 [`contracts/ops.lock.json`](../../contracts/ops.lock.json) 与 [`src/api/ops.gen.ts`](../../src/api/ops.gen.ts)。 `Register` 推导一次输入/输出 Schema 用于校验类型与 CLI 映射，但不保留；`Operation.InputSchema()` / `OutputSchema()` 首次使用时再推导并缓存（`sync.Once`），桌面进程不走这些路径，空闲堆因此少约 9 MB。`SetOutputSchemaForTest(nil)` 让操作只返回文本（测试用）。
- **写操作幂等回执**：[`migrations/0001_init.sql`](../../migrations/0001_init.sql) 中的 `idempotency_receipts` 表（主键 `(library_id, op_name, principal, request_id)`，默认保留 24 小时），与业务变更在同一 SQLite 写事务内读写。

## 主要运行路径

- **统一调用路径** [`(*Registry).Invoke`](../../internal/app/op/registry.go)：
  1. 根据 `Caller.Transport`、`Caller.Locality`、`Caller.Scopes`、`Caller.MCPToolWhitelist` 与已注册的特性标记校验权限（不满足时写操作附带 `commitState: "notCommitted"`；桌面端标有 `RequiresDesktopRevision` 的写操作强制要求提供 `expectedRevision`）。
  2. 使用 `RejectUnknownMembers(true)` 的 `encoding/json/v2` 解码输入 JSON；未显式提供 `requestId` 的写操作由内核自动补全 UUIDv7 `requestId`。
  3. 集中校验 `dryRun`：未在 `Spec.DryRun` 声明支持的写操作直接返回 `errs.CodeUnsupported`。
  4. 调用领域 handler；其中 `paper.get` 与 `paper.list` 在单一只读 SQLite 事务快照内（`withReadTx`）执行，读出单调递增的 `papers.revision` / `notes.revision`，无 `armari:content` 权限时不返回笔记正文，并在 SQL `WHERE` 阶段先应用 `deleted_at` 与 `private` 可见性条件再计数、排序与键集分页，对无 `Host.Paths` 或远程调用者剥离本地文件路径，所有页退出路径统一执行字节预算检查。
  5. 以固定选项 `encoding/json/v2`（确定性排序、不转义 HTML、空切片序列化为 `[]`）编码一次结果字节（若 `PreEncodedResult` 已提供预算计算期间的字节则直接复用）。
- **事件广播与缺口恢复**：`Bus.Publish` 在锁内更新 `seq`、领域 `Generation` 与有界历史环形缓冲区，在锁外向各订阅者通道非阻塞投递；缓冲区满时驱逐最旧项并将 `Resync` 置为 `true`，消费者通过 `GapTracker.Observe` 或 `Bus.Since` 感知缺口后回库重读。

## 重要约束与失败行为

- 每个注册操作必须显式声明 `CLI`、`MCP`、`Desktop`、`HTTP` 四个入口状态（`On`、`LocalOnly` 或带枚举 `OffReason` 的 `Off`），且 `MCP` 开启时必须给出 `MCPTool`，否则注册失败。
- **特性与构建能力只在 `Registry.Invoke` 里检查一次**：操作用 `Spec.Feature` 声明所属特性；特性登记时必须给 `FeatureFlag.Enabled`（策略侧开关，缺省即视为关闭），可选 `RequiresBuild`（该二进制必须提供的 `BuildCapability`，由组装根调用 `Registry.SetBuildCapabilities` 提供）。任一不满足时在 handler 之前返回 `policyDenied`（`<特性> feature is disabled` 或 `... unavailable in this build`），桌面、CLI、MCP、HTTP 同一条路径。`Spec.Feature` 为空即显式声明“无额外要求”。handler 里不再重复检查（依赖运行时参数的检查除外）。当前只有 `remote_sync`，没有生产用的构建能力（仓库里没有相关构建标签）。
- 远程 `Caller` 即使携带 `AllowPrivate` / `AllowTrash` / `Host.Paths` 标记，`CanSeePrivate()`、`CanSeeTrash()`、`CanExposePaths()` 仍恒返回 `false`。
- 不可见条目（私密或未授权访问回收站）统一返回 `errs.CodeNotFound`（`"paper not found"`），与不存在完全同响应；选择器在可见集内匹配到多篇时返回 `errs.CodeAmbiguousSelector`。
- `contracts/ops.lock.json` 与 `src/api/ops.gen.ts` 过期、两次生成结果不一致、动词命中同义词黑名单或混用反义词对时测试直接失败。

## 验证命令

```sh
CGO_ENABLED=0 go test -count=1 ./internal/platform/errs ./internal/platform/event ./internal/app/op ./internal/app/op/gen ./internal/app/ops ./internal/archtest ./internal/testkit
CGO_ENABLED=1 go test -race -count=1 ./internal/platform/event ./internal/app/op ./internal/app/ops
make check
```
