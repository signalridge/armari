# 引用图谱

查看从本地参考文献解析出的引用网络，并在授权后通过 OpenAlex 或 Semantic Scholar 进行受预算限制的一跳在线扩展。

<img src="../../assets/screenshots/graph-dark.png#gh-dark-mode-only" alt="armari 引用图谱">
<img src="../../assets/screenshots/graph-light.png#gh-light-mode-only" alt="armari 引用图谱">

## 本地图谱与在线扩展

- **本地只读图谱（`graph get`、`graph neighbors`、`graph paths`、`graph context`）**：完全离线运行，仅读取本地解析的 `refs` 表、库内匹配关系（`refs.matched_paper_id`）以及之前缓存的外部图谱节点（`graph_nodes`、`graph_edges`）。
- **一跳在线扩展（`graph expand`）**：每次最多接收 20 篇非私密种子论文，在严格的请求数、节点数和边数配额内向 OpenAlex 或 Semantic Scholar 查询一跳关系，结果本地缓存 7 天。

多跳图遍历（`graph get` 支持 `depth` 1 到 3，`graph paths` 支持 `max-hops` 1 到 6）始终只在本地 SQLite 图谱表与已缓存扩展边上运行。

## 浏览与键盘操作

在桌面端或 Web UI 中打开**引用图谱**视图，选定种子论文或文件夹后，可在**图谱（Map）**（确定性力导向布局）和**节点列表**两种模式间切换。

图谱画布支持全键盘导航：

| 按键 | 操作 |
|---|---|
| 方向键 | 在相连论文节点之间移动焦点 |
| `PageUp` / `PageDown` | 按顺序遍历全部可见节点（含未连线节点） |
| `Enter` / `Space` | 选中当前聚焦的论文 |
| `o` | 在阅读器或详情栏中打开该论文 |
| `e` | 以当前聚焦论文为种子发起一跳在线扩展 |
| `+` / `-` / `0` | 放大、缩小与适配画布缩放 |
| `Esc` | 清空当前选中 |

对应的命令行用法：

```sh
armari graph get --seeds '[{"id":"<paper-id>"}]' --depth 2 --direction both
armari graph paths --from '{"id":"<id1>"}' --to '{"id":"<id2>"}' --max-hops 4
armari graph context --id <id1> --peer '{"id":"<id2>"}' --direction outgoing
```

## 发起一跳在线扩展

在线扩展需同时满足以下条件：

1. 当前文献库联网模式设为 `identifiers_only` 或 `identifiers_and_title`。
2. 已为 `https://api.openalex.org` 与/或 `https://api.semanticscholar.org` 批准 `purpose = "graph"` 联网权限（在图谱扩展弹窗中点击**批准**，或执行 `armari approval grant --purpose graph --target-url https://api.openalex.org`）。
3. 所选种子论文未标记为私密，且具备 DOI、arXiv ID、OpenAlex ID 或 Semantic Scholar ID。

```sh
armari graph expand \
  --seeds '[{"doi":"10.1145/3442188.3445922"}]' \
  --direction both \
  --max-requests 4 --max-nodes 100 --max-edges 200 \
  --wait
```

单次扩展任务的默认预算与上限：

- `--max-requests`：默认 `4`，上限 `50`。
- `--max-nodes`：默认 `100`，上限 `500`。
- `--max-edges`：默认 `200`，上限 `1000`。

如果任务在到达 `--max-nodes` 或 `--max-edges` 时截断，armari 会保留已拉取的节点和边，但暂不写入 7 天完成标记，方便之后调高预算继续扩展。

## 隐私与限流处理

- 出站扩展仅发送规范化标识符（DOI、arXiv ID、OpenAlex ID、S2 ID），论文标题、笔记与正文绝不外传。
- 标记为私密的论文在入队前及每次 HTTP 请求前都会被严格拦截；命中私密文献标识符的外部缓存节点也会在远程和 MCP 接口中自动隐藏。
- 在**设置 > 密钥**（或通过 `armari secret set`）填入可选的 `openalex_api_key` 与 `semanticscholar_api_key` 可提高上游配额。若遇到 OpenAlex 的 `daily_budget` 429 限流响应，系统会暂缓任务并在配额重置时间窗口后（或补充 API 密钥后）自动重试。
