# 代码标准

评审按这里逐条检查；不满足的地方在评审意见里点名是哪一条。子系统的说明写在 [docs/subsystems/](subsystems/README.md)。

## 一个改动包含什么

| 规则 | 评审看什么 |
|---|---|
| 只做目标需要的事。 | 每一处行为变化都有理由。无关的重构、额外功能放到别的改动里。 |
| 修复覆盖它要覆盖的全部情况。 | 用 `rg` 找同样的写法：同一个模式的兄弟代码在同一个改动里一起修。 |
| 改动在整条路径上成立。 | 从用户输入跟到最终结果：调用者、改动的状态、副作用。一个函数正确不等于整个操作正确。 |
| 读取、解析、哈希失败表示"未知"。 | 永远不当成"空"、"没有"或"相等"。读不出来的允许列表按"全部拒绝"处理。 |
| 外部服务的值取自外部服务。 | Crossref、arXiv、GROBID 等的字段类型和取值来自它们的文档或真实响应，不靠字段名猜。录制的响应来自真实请求。 |
| 持锁时不做可能阻塞的事。 | 持锁时不发通道、不做网络和磁盘 I/O。起 goroutine 或定时器的改动必须跑 `-race`。 |
| 默认值不覆盖用户设的值。 | 补全元数据不覆盖用户改过的字段（`field_sources` 为 `user`）。 |
| 热路径上的开销按调用频率算。 | 列表、搜索、轮询路径上新增的读取或扫描，要在最大输入上计时。 |
| 检查覆盖改动触及的边界。 | 数字查边界；路径查 macOS、Linux、Windows；并发查竞争和过期状态。 |

## 测试

| 规则 | 评审看什么 |
|---|---|
| 修复附带一个没有它就失败的测试。 | 评审把旧代码放回去跑，测试必须失败。 |
| 修复不破坏既有等价与对照契约。 | 改动增量/快速路径或对齐外部协议时，同时跑全量等价或参考实现对照检查（如增量对全量、strict nullable schema 等）。 |
| 测试不访问网络。 | 外部接口的响应取自真实请求保存的字节（`testdata/`）：优先用 `testkit.NewReplayer` 加载 cassette（`testdata/*.cassette.json`，可用 `body_file` 指向已有夹具），需要检查请求内容的才用 `httptest`。任何导入 `internal/testkit` 的测试二进制，`http.DefaultTransport` 只能拨环回地址，其他地址直接报错；需要访问网络的测试必须导入 testkit，不得自建裸 `http.Transport`。录制只能手动设 `ARMARI_RECORD=1`（`CI` 非空时无效），录制时自动脱敏密钥、cookie、邮箱，且不得进入 `make check`。真实接口的检查放在带 build tag 的集成测试里。 |
| 测试用真实输入。 | 真实的 PDF、真实的 BibTeX、真实的接口响应，包括缺字段、空值。 |
| 测试检查行为，不检查实现。 | 断言调用者需要的结果。 |
| 测试不碰真实机器。 | 数据目录、文件库目录、HOME 都用 `t.TempDir()`。不读写 `~/Library/Application Support/armari`、`~/Documents/armari`、`~/armari`，也不修改 `git config --global` 等用户级配置。 |
| 测试启动的东西在测试结束前停下。 | goroutine、子进程、定时器、HTTP 服务在测试返回前停止或等待。 |
| 计时测试两边都留余量。 | 不用负载高的机器可能超过的墙钟时间做断言。 |
| `main` 上失败的测试是现在就要修的 bug。 | "在 main 上也失败"不是基线。 |
| 数据库测试用真实 SQLite。 | `t.TempDir()` 里的临时文件，建表语句来自 `migrations/`，不 mock 数据库。 |

## 验收

改动合并前必须给出下面每一项的结果，没跑的写"没跑"，不能省略：

1. **没有改动就失败的测试**（修复类改动）：说明哪个测试、失败信息是什么。
2. **构建和全部测试**：`make check`。它包含 `gofmt -l`（无输出）、三个平台的 `go vet`（`_test.go` 只有 vet 会编译）、`go test ./...`、前端类型检查。跑 `./...`，不只跑你改的包。
3. **竞争检测**：起了 goroutine 的改动跑 `CGO_ENABLED=0 go test -race`（race 需要 cgo 时用 `CGO_ENABLED=1` 单独跑，并写明）。
4. **真实使用**：能实测的就实测（打包后的应用、真实接口、真实 PDF），写明测了什么；不能实测的写明没测。没实测过的东西不当作已经可用。
5. **子系统说明**：改动改变了某个子系统的职责、接口、状态或失败行为时，同一个改动里更新 `docs/subsystems/` 里对应的页面。

## Go

- `gofmt`；导出的标识符有文档注释；错误用 `fmt.Errorf("...: %w", err)` 包装；不 panic。
- 全程 `CGO_ENABLED=0`。
- 只有 `internal/transport/desktop` 和 `internal/app/shell` 引用 mygo。
- 共享的数据类型在 `internal/domain/model`。领域包之间通过在使用方定义的小接口依赖。
- 时间是 Unix 毫秒整数；主键是 UUIDv7 文本。
- 对外请求一律经过 `internal/domain/privacy` 的判定。

## 前端

- TypeScript + `lit-html` + 纯 CSS 变量（UI v2），颜色只用 `src/styles/tokens.css` 的变量。
- 文案经过 `t()` / `useMessages()`，`locales/{en,zh-Hans,zh-Hant,de,ja}.json` 五套同时补。
- 数据来自 `src/api/ops.gen.ts` 与 `src/mygo.ts` 的绑定；`src/mygo.ts`、`src/api/ops.gen.ts`、`src/api/actions.gen.ts`、`src/api/errs.gen.ts` 是生成文件，不手改。
- 改了前端：`bun run typecheck`、`bun test src`、`bun run build:web`。
- 禁止通过放宽 `ui-lint` / `designGuards` 规则、添加组件豁免或字符替换来清零基线；迁移原语时 `checker.js` 只可新增对应原语类名，检查语义与阈值保持不变。

## 提交

英文祈使句的标题，说明做了什么；超过 400 行的提交在正文里写明跑了什么、结果如何、什么没跑。

## 许可证

- **项目许可证**：`AGPL-3.0-or-later`（全文见仓库根目录 `LICENSE`），当前为非商业项目。`github.com/signalridge/citeproc-go` 保持独立的 `MIT OR Apache-2.0` 模块。
- **代码复用与审计门禁**：被包含的第三方代码保留其原许可证，并列入 `THIRD_PARTY_NOTICES.md`；`make release-check` 校验许可证兼容性（`make check` 仅报告不兼容依赖而不阻断开发）。Go 代码全程保持纯 Go（`CGO_ENABLED=0`）。

## 仓库卫生

`make check` 中的 `repo-check`（[`internal/tools/repo-check`](../internal/tools/repo-check/main.go)）强制执行以下边界：

- **禁止提交文档截图与大文件**：`docs/` 下除 `docs/assets/` 外禁止提交图片文件（`.png`/`.jpg` 等）。单文件超过 `1 MiB` 的已跟踪文件一律拒绝，除非在 `largeFileAllowlist` 中写明理由（如 `pdfium.wasm.gz` 与生成的目录/契约文件）。
- **源码文件长度上限**：非生成的 Go / TypeScript / CSS 文件超过 `1,500` 行即失败（新增或拆分后的文件建议按职责控制在 `800` 行以内）。既有超限文件记录在 [`internal/tools/repo-check/line_budget_ratchet.json`](../internal/tools/repo-check/line_budget_ratchet.json) 中，行数只允许下降不允许上升；拆分后同步调低或移除对应条目。
