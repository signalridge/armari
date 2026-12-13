# secret：凭据后端与配置密钥引用

## 职责和边界

`internal/platform/secret` 负责设备级密钥槽位的后端抽象、只写不读的传输层安全封装、实时状态探测以及 `config.toml` 中密钥引用的解析：

- **拥有**：
  - 五种密钥后端实现：系统钥匙串适配层（[`KeychainBackend`](../../internal/platform/secret/keychain.go)）、环境变量（[`EnvBackend`](../../internal/platform/secret/env.go)）、只读凭据文件（[`FileBackend`](../../internal/platform/secret/file.go)）、显式开启的明文文件后端（[`PlaintextFileBackend`](../../internal/platform/secret/plaintext.go)）与内存后端（[`MemoryBackend`](../../internal/platform/secret/memory.go)）。
  - 传输层安全的只写/删/查状态 API [`Service`](../../internal/platform/secret/secret.go)（故意不提供任何 `Get` 方法）及供后端内部调用的 [`Store`](../../internal/platform/secret/secret.go)。
  - 配置引用解析 [`Ref`](../../internal/platform/secret/ref.go) / [`Store.ResolveRef`](../../internal/platform/secret/ref.go)（直接接收从配置解析器反序列化的类型化 `Ref`，支持 `{env=}`、`{file=}`、`{store=}`，显式拒绝即使为空的 `{command=}`）。
  - 设备级稳定槽位名与统一前缀 `sync:remote:`（通过 [`NormalizeSlot`](../../internal/platform/secret/secret.go) 将历史 `sync_remote:` 统一归一化为 `sync:remote:`）。
- **不拥有**：直接引入 `github.com/egoist/mygo`（桌面层通过 [`KeychainClient`](../../internal/platform/secret/keychain.go) 接口注入 `mygo.Secrets`）；在 SQLite 中保存"已配置"布尔缓存标志（状态完全由后端当场算出）；TOML/JSON 字符串扫描器。

## 数据的唯一来源

- **运行态后端选择**（[`Open`](../../internal/platform/secret/open.go)）：
  - `ARMARI_SECRET_STORE=memory` 是唯一保留的环境变量开关（仅用于测试与 `scripts/desktop-test.sh`）；其余取值一律忽略。
  - 生产环境的后端选择（`OpenOptions.Backend`：`BackendKeychain`、`BackendHeadlessReadOnly`、`BackendPlaintextFile`、`BackendMemory`）与目录由调用方从配置传入；未指定（`BackendAuto`）时桌面模式选 `BackendKeychain`，无头模式选 `BackendHeadlessReadOnly`。
- **状态真值**：[`SlotStatus`](../../internal/platform/secret/secret.go) 每次实时探测后端计算 `configured` / `absent` / `locked` / `unavailable`，不依赖数据库缓存。

## 主要运行路径

- **钥匙串后端（无静默回退 + 无共享读缓存）**：[`KeychainBackend`](../../internal/platform/secret/keychain.go) 通过 `KeychainClient` 接口读写系统钥匙串。若客户端未提供或返回 `errors.ErrUnsupported` / `ErrUnavailable`，所有操作立即返回 `ErrUnavailable`（绝不静默回退到内存或文件）；每次 `Get` 均发起独立读取并各自受 `ReadTimeout` 与 `ctx.Done()` 约束，轮换或删除密钥后绝不会复用到变更前未完成的读取结果。
- **环境变量与只读文件后端（无有损名称映射）**：
  - [`EnvBackend`](../../internal/platform/secret/env.go) 仅自动映射 4 个固定内置槽位到 `ARMARI_SECRET_*`（`embedding_api_key`、`llm_api_key`、`anthropic_api_key`、`mcp_http_token`）；任意名称需使用显式 `{env="..."}` 配置引用。
  - [`FileBackend`](../../internal/platform/secret/file.go) 使用 `os.OpenRoot` 打开凭据目录（`$CREDENTIALS_DIRECTORY`、`/run/secrets`），仅按精确规范化槽位名查找（不做有损字符替换）；`Set` 与 `Delete` 返回 `ErrReadOnly`。
  - stdin 与文件读取共用 [`readBoundedSecret`](../../internal/platform/secret/secret.go)，额外多读 1 个哨兵字节以拒绝超长输入（绝不静默截断），并只剥离末尾至多一个完整的 `\r\n` 或 `\n`。
- **明文文件后端（`0700`/`0600` 显式 opt-in）**：[`PlaintextFileBackend`](../../internal/platform/secret/plaintext.go) 要求 `OptIn == true`；Unix 下通过 [`fileperms_unix.go`](../../internal/platform/secret/fileperms_unix.go) 强制校验目录 `0700`、文件 `0600` 及当前用户属主（权限放宽立即返回 `ErrInsecurePermissions`）；Windows 下 [`fileperms_windows.go`](../../internal/platform/secret/fileperms_windows.go) 拒绝符号链接/重解析点，对目录与临时写入后的文件均强制授予当前用户 SID 属主及受保护的仅属主 DACL（`SE_DACL_PROTECTED`），并在校验时对提权令牌（`TokenOwner == BUILTIN\Administrators`）保持严格的仅当前用户 SID ACE 检查；写入使用 `flock` 加锁后经临时文件 `0600` + `Sync` + `ensurePrivateFileSecurity` + `Rename` 原子替换。
- **配置引用解析**：[`Store.ResolveRef`](../../internal/platform/secret/ref.go) 校验并解析类型化 `Ref`；`Ref.Kind()` 检查 `r.Command != nil`，使即使为空切片的 `{command=[]}` 也按规范被拒绝。

## 重要约束

- **传输层不可读密**：[`Service`](../../internal/platform/secret/secret.go) 仅暴露 `Set`、`SetFromReader`、`Delete`、`Status`、`Statuses`、`BackendName`，任何传输层（桌面、CLI、MCP、HTTP）不得暴露 `Get`。
- **桌面钥匙串不回退**：桌面模式钥匙串不可用时返回 `ErrUnavailable` / `StatusUnavailable`，绝不自动降级到明文文件或内存。
- **独立于文献库备份**：恢复不含密钥的文献库备份不会影响任何后端中保存的本机密钥。

## 失败时的行为

- 钥匙串不可用：`ErrUnavailable`（状态 `unavailable`）。
- 钥匙串锁定、权限拒绝或超时：`ErrLocked`（状态 `locked`）。
- 只读后端（`env`、`file`、`headless_readonly`）执行 `Set` / `Delete`：返回 `ErrReadOnly`。
- 明文文件或目录权限过宽或为符号链接：返回 `ErrInsecurePermissions`。
- 超出 `MaxSecretSize`（64 KiB）：返回 `ErrInvalidValue`（不截断）。
- `{command=[...]}` 配置引用：返回 `ErrCommandRefUnsupported`。

## 验证命令

```sh
CGO_ENABLED=0 go test -count=1 ./internal/platform/secret
CGO_ENABLED=1 go test -race -count=1 ./internal/platform/secret
GOOS=windows GOARCH=amd64 go vet ./internal/platform/secret
make check
make race
```
