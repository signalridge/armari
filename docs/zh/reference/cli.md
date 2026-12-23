# CLI 参考

`armari` 二进制同时承载交互式操作与脚本自动化。任何命令均可通过 `armari <command> --help`（或 `armari <noun> <verb> --help`）查看完整参数说明。

## 全局参数

以下全局参数可写在任意子命令之前或之后：

| 参数 | 默认值 | 说明 |
|---|---|---|
| `-L`, `--library <name>` | 默认库 | 指定操作目标为命名文献库 |
| `--library-dir <path>` | 随库绑定 | 临时覆盖受管附件目录路径 |
| `--config <path>` | 系统配置路径 | 指定 `config.toml` 路径（显式传入不存在路径会直接报错） |
| `--data <path>` | 系统数据目录 | 覆盖应用数据目录（`dataDir`） |
| `--runtime-dir <path>` | 同 `--data` | 覆盖守护进程 Unix Socket 与锁文件目录 |
| `--json` | `false` | 在 stdout 输出紧凑 JSON |
| `-q`, `--quiet` | `false` | 抑制 stderr 上的非必要提示 |
| `--no-input` | `false` | 禁止交互式询问 |
| `-y`, `--yes` | `false` | 在非交互模式下自动确认破坏性操作 |
| `--dry-run` | `false` | 仅校参数并打印计划，不写入变更 |
| `-v`, `--version` | - | 输出构建版本后退出 |
| `-h`, `--help` | - | 显示帮助信息 |

## 独立管理命令

| 命令 | 摘要 |
|---|---|
| `armari serve` | 运行无头常驻守护进程（`--auto`、`--version`、`--idle-timeout`、`--drain-linger`、`--standby-interval`、`--http-listen`、`--remote-listen`、`--allow-network-fs`） |
| `armari mcp` | 运行对接常驻守护进程的 stdio MCP 客户端（`--log-file`） |
| `armari daemon {start,stop,restart,status}` | 启停及查看后台守护进程状态 |
| `armari healthcheck` | 在不自动拉起进程的前提下探测守护进程就绪状态 |
| `armari doctor` | 诊断配置文件、数据库、密钥后端、云盘冲突警告及文献库绑定 |
| `armari config {list,get,set,unset}` | 通过守护进程查询或原子更新 `config.toml` |
| `armari embed {profiles,status,fetch,import,verify}` | 管理带 SHA-256 校验的内置向量与重排序模型 |
| `armari library {init,list,move,rename,delete,sync-organized}` | 初始化、查看、重命名、删除或迁移文献库；从 CSV 同步预整理目录树 |
| `armari backup [<dest-dir>]` | 在线创建包含数据库与受管文件的备份（`--include-linked`） |
| `armari restore <backup-dir> <new-data-dir>` | 将备份恢复至空的新数据目录 |
| `armari eval {search,metadata}` | 运行内置检索质量与元数据准确率评测集 |
| `armari completion {bash,zsh,fish,powershell}` | 生成 Shell 自动补全脚本 |

## 领域操作命令组（`armari <noun> <verb>`）

| 领域 | 命令组 |
|---|---|
| 文献与文件 | `paper`、`attachment`、`import`、`metadata`、`scrape`、`note`、`annotation`、`annotation-template`、`collection`、`collection-bib`、`tag`、`smart-filter`、`library-setting` |
| 阅读、检索与引用 | `search`、`index`、`citation`、`citation-style`、`citation-template`、`reference`、`graph`、`comparison`、`extraction`、`extraction-schema`、`extraction-edit`、`llm`、`model` |
| 发现、订阅与同步 | `discover`、`discover-auth`、`feed`、`scholar`、`site`、`subscription`、`sync`、`sync-conflict`、`sync-remote` |
| 隐私、MCP 与鉴权 | `app`、`approval`、`audit`、`job`、`locale`、`mcp-client`、`mcp-policy`、`notice`、`oauth-client`、`passkey`、`privacy`、`secret`、`service`、`setting`、`skill`、`token` |

## 退出码

| 退出码 | 含义 |
|---|---|
| `0` | 成功（包含 `doctor` 的非致命警告） |
| `1` | 内部错误、I/O 错误或 `healthcheck` 失败 |
| `2` | 参数错误、不支持的操作或非法 JSON 输入 |
| `3` | 鉴权失败、作用域不足、策略限制或被隐私闸门拦截 |
| `4` | 资源不存在 |
| `5` | 冲突、重复项、游标过期或数据库结构版本不匹配 |
| `6` | 守护进程暂不可用、超时或上游限流 |
| `7` | `job wait` 或 `--wait` 等到的后台任务以 `failed` 或 `canceled` 结束 |
| `130` | 收到 `SIGINT` 中断 |

## 相关页面

- [操作与 CLI 完整参考](operations.md)：由代码自动生成的全部操作、MCP 工具、参数与退出码清单。
- [CLI 自动化](../integrate/cli.md)：脚本调用模式、`jq` 处理示例与任务等待。
- [环境变量参考](environment.md)：可替代命令行参数的环境变量清单。
