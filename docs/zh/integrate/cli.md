# CLI 自动化

armari 的每一个桌面交互与 MCP 工具底层都经由同一本地宿主与操作注册表分发，因此 Shell 脚本能够以结构化 JSON 和确定性退出码稳定驱动导入、检索、引用排版与备份任务。

## CLI 工作方式

绝大多数子命令（`armari <noun> <verb>`）都是经由数据目录（或 `--runtime-dir`）中的 Unix Socket 与本地宿主通信的轻量客户端：

- 若该数据目录上已有桌面端或 `armari serve` 运行，CLI 会直接复用它发送请求。
- 若尚无守护进程运行，多数操作命令会自动拉起一个无窗口后台守护进程（`armari serve --auto`），并在空闲超时后自动退出。
- `armari doctor`、`armari healthcheck` 与 `armari daemon status` 仅做状态探查，不会意外拉起守护进程。

## 脚本常用全局参数与 JSON 输入输出

全局参数可放在命令行的任意位置：

| 参数 | 用途 |
|---|---|
| `--json` | 在 stdout 输出紧凑 JSON，诊断日志保持在 stderr |
| `-q`, `--quiet` | 抑制非必要的诊断提示 |
| `--no-input` | 遇到需要交互确认时直接失败，不挂起等待输入 |
| `-y`, `--yes` | 在非交互脚本中确认破坏性操作 |
| `--dry-run` | 仅校验参数并展示计划执行的操作，不写入磁盘 |
| `-L`, `--library <name>` | 指定操作目标为命名文献库，而非默认库 |
| `--input <json\|@file\|->` | 直接传入原始 JSON 请求体，或从 `@文件`、标准输入 `-` 读取 |

配合 `jq` 进行检索与导出：

```sh
# 检索段落并输出论文 ID、页码和命中片段
armari passage search --query "kv cache quantization" --json \
  | jq -r '.data[] | "\(.paperId)\tp.\(.locator.page // "-")\t\(.text)"'

# 分页列出指定命名库 2024 年后的文献
armari -L lab-reading paper list --filter 'year>=2024 tag:systems' --limit 50 --json

# 导出某文件夹的 BibTeX
armari citation export --format bibtex --collection col_01abc...
```

对 PDF 解析、索引重建或远端同步等异步后台任务，可结合 `--json` 获取任务 ID 后阻塞等待结果：

```sh
job_id=$(armari import file --path /path/to/paper.pdf --json | jq -r '.queuedJobs[0].id // empty')
[ -n "$job_id" ] && armari job wait --id "$job_id"
```

## 退出码约定

| 退出码 | 含义 | 常见场景 |
|---|---|---|
| `0` | 成功（或非致命警告） | 操作成功完成；`doctor` 出现 `warn` 仍返回 `0` |
| `1` | 内部或未预期错误 | I/O 失败、`healthcheck` 未就绪或未知异常 |
| `2` | 参数或输入格式错误 | 未知参数、非法 JSON 载荷或缺少必填字段 |
| `3` | 权限、作用域或策略拒绝 | 隐私闸门拦截外发请求、令牌权限不足或本地写策略关闭 |
| `4` | 目标不存在 | 找不到指定论文、文件夹、引用键、任务或 `config.toml` |
| `5` | 冲突或版本过期 | 乐观锁版本冲突、重复文献、歧义选择器或分页游标失效 |
| `6` | 暂时不可用 | 守护进程忙碌、无可用执行器、上游限流或超时 |
| `7` | 后台任务未成功 | `armari job wait`（或 `--wait`）最终状态为 `failed` 或 `canceled` |
| `130` | 用户中断 | 收到 `SIGINT` 信号 |

## Shell 自动补全

生成并安装对应 Shell 的补全脚本：

```sh
# Zsh
armari completion zsh > "${fpath[1]}/_armari"

# Bash
armari completion bash > ~/.local/share/bash-completion/completions/armari

# Fish
armari completion fish > ~/.config/fish/completions/armari.fish
```

## 巡检与定时备份

在定时任务中加入环境健康检查与在线热备份：

```sh
armari doctor --json
armari backup /var/backups/armari-$(date +%F)
```

`armari backup` 会通过常驻守护进程加锁并拷贝一致状态的 `armari.db`、受管 PDF 与派生目录到尚不存在的新目标文件夹；添加 `--include-linked` 可同时收入外部链接文件。

## 相关页面

- [CLI 参考](../reference/cli.md)：完整子命令分组与全局选项表。
- [无头服务端](server.md)：使用 systemd 或 Docker 长期托管 `armari serve`。
- [存储与密钥](../configure/storage-and-secrets.md)：通过 `--data`、`--library-dir` 与密钥后端分离数据。
