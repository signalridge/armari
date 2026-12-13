# UI Lint 子系统（`internal/tools/ui-lint`）

## 职责与边界

`internal/tools/ui-lint` 提供无头 Web UI（`/ui/`）的自动化布局、对比度、对齐、间距与国际化回归检测，作为独立内部工具通过 `make ui-lint` 运行（不纳入 `make check`，因为会拉取真实 arXiv PDF 语料并启动无头 Chromium）。

- 入口与调度：[main.go](../../internal/tools/ui-lint/main.go)
- 语料与服务编排：[corpus.go](../../internal/tools/ui-lint/corpus.go)（`DiscoverLocales`、`DownloadArxivCorpus`、`StartServerAndSeed`）
- 浏览器驱动：[browser.go](../../internal/tools/ui-lint/browser.go)（`DefaultViewSpecs`、`RunBrowserAudit`）
- 注入检查脚本：[checker.js](../../internal/tools/ui-lint/checker.js)（`window.__armariUiLint`）
- 去重、截图裁剪与基线比对：[report.go](../../internal/tools/ui-lint/report.go)（`DeduplicateAndGroup`、`CropScreenshot`、`UpdateBaseline`、`WriteReport`）
- 已提交基线：[baseline.json](../../internal/tools/ui-lint/baseline.json)

## 数据唯一来源与矩阵

- **服务端与界面**：基于 `make build-headless` 编译出的 `build/armari`（内嵌 `--base=/ui/` 构建产物），通过临时数据目录与临时自签名本地 HTTPS 监听（`https: / localhost:<port>/ui/`）启动真实 `armari serve`。
- **测试语料**：默认从 `https: / arxiv.org/pdf/<id>` 以 `curl` 拉取 20 篇真实 PDF（每次请求间隔 ≥ 3 秒、通用 User-Agent、校验 `%PDF-` 文件头），仅写入临时目录并在退出时清理（不提交仓库）。通过真实操作协议（`import.file`、`collection.create`/`add`、`tag.create`/`apply`、`smart-filter.create`、`note.create`）导入并建立侧栏与详情夹具。
- **审计矩阵**：27 个视图/弹窗状态（含库切换菜单 `library-switcher-menu`——无头 Web 宿主不能切换库，因此该状态注入与真实菜单相同的标记；以及桌面宽屏 `library-sidebar-collapsed` 与 `< 1100px` 窄屏 `library-detail-drawer`）× 自动发现的 `locales/*.json` 语言列表（当前 `en, zh-Hans, zh-Hant, ja, de`，可通过 `--locales` 覆盖）× 3 种窗口尺寸（`900x700, 1280x800, 1920x1080`）× 2 种主题（`light, dark`），完整矩阵共 `640` 个状态。
- **窄屏尺寸**：另有 `640x800`（`--narrow-sizes`，默认值）只对 `--narrow-locales`（默认 `en,de`：基准语言与文本最长的语言）× 2 种主题运行，每个状态集合额外 `124` 个，避免把完整语言矩阵乘以第 4 个尺寸。选 `640`：它正好落在 CSS 断点 `<=640px`（顶栏搜索独占一行、状态栏分隔线隐藏、`.mcp-grid` 单列）上，也对应桌面 125% 缩放下约 800 CSS px 宽的窗口或浏览器 200% 缩放下的 1280px；`<=480px` 的断点不在此矩阵内。窄屏下必须 0 违规，不进基线。`--sizes` 若已包含窄屏尺寸，则该尺寸对所有语言运行（`splitNarrow` 去重）。

## 检测规则与输出

1. **溢出、截断与占位符**：`overflow-content`、`text-clipped-no-ellipsis`、`ellipsis-no-tooltip`、`premature-truncation`、`placeholder-truncated`、`viewport-overflow`、`container-overflow`、`toolbar-hscroll`（含 `overflow-x: auto|scroll` 检测）、`tablist-overflow`、`sticky-bleed`。
2. **遮挡、窗口 chrome 与闭合控件**：`overlap`、`titlebar-inset-overlap`（在无头模式下注入 `--mygo-titlebar-inset-left: 78px` 与 `--mygo-titlebar-inset-height: 38px` 模拟 macOS 交通灯避让区）、`drag-region-missing-nodrag`、`sticky-transparent-bg`、`missing-header-close-button`、`duplicate-action-button`、`multiple-active-nav`。
3. **对齐、表单与间距**：`misalignment`、`header-misalignment`、`label-value-collision`、`label-wrapped`、`label-not-top-aligned`、`cramped-spacing`、`toolbar-edge-cramped`、`orphaned-divider`、`touch-target-small`（`< 24px`）、`keycap-too-small`（`< 12px` 字号或 `< 20px` 高）。
4. **对比度、焦点环与样式令牌**：`contrast-text`（正文 4.5:1 / 大字 3:1）、`contrast-nontext`（控件边界与图标 3:1）、`disabled-primary-contrast`、`undefined-css-var`、`focus-style-not-visible-only`、`focus-ring-color`、`focus-ring-clipped`、`dialog-shell-focus-ring`、`nonstandard-font-weight`。
5. **本地化、字体、排版语义与内部标识符**：`untranslated-text`、`raw-id-visible`、`cjk-name-order`、`cjk-font-stack`、`rtl-ellipsis-abuse`、`us-date-in-non-us-locale`、`zero-count-badge`、`lone-dash-placeholder`、`venue-bad-format`、`pill-used-as-button`、`non-tabular-numeric`。

检查脚本同时匹配现有组件选择器及目标 `.ui-*` 原语类名，保证过渡期间规则平滑覆盖。
输出写入 `.artifacts/ui-lint/<runId>/report.json`、`report.md` 及 `crops/<hash>.png`，按视图分组并按 `(view, rule, selector)` 去重（重复列表行规范化选择器，避免受行数或排序波动影响）。

## 基线约束与失败行为

- `baseline.json` 记录既有 `(view, rule, selector)` 键。
- 常规运行发现任意不在 `baseline.json` 中的新违规即以退出码 `1` 失败。
- `--update-baseline` 强制单调不增（若出现新增违规会拒绝写入，除非显式传 `--seed-baseline` 重建基线）。

## 验证命令

```sh
CGO_ENABLED=0 go test -v ./internal/tools/ui-lint
make ui-lint
```

## 子进程生命周期

- `main` 通过 `run()` 返回退出码，所有出口都会执行 `defer sess.Close()`；无头 `armari serve` 子进程由 [proc.go](../../internal/tools/ui-lint/proc.go) 的 `startableCommand` 启动在独立进程组（`Setpgid`，[proc_unix.go](../../internal/tools/ui-lint/proc_unix.go)），取消上下文（SIGINT/SIGTERM）时向整组发 SIGTERM，`Close` 在等待超时或结束后再对整组 SIGKILL 清扫，`WaitDelay` 兜底。
- `watchParent` 轮询父进程 PID：`make ui-lint` 的 `go run` 被杀、ui-lint 被重新挂到 init 下时自行取消，避免遗留的 `build/armari` 一直持有单实例锁。纯 Go 无法在 macOS 上实现 Linux 的 `Pdeathsig`，对 ui-lint 自身被 SIGKILL 的情形只能依靠下一次启动前人工清理。

## 夹具约定

- `waitJobsSettled` 读取 `job.list` 的 `stats`（`status` 字段，不是 `state`），队列空闲才继续；停滞超过 `jobStallWindow` 的排队任务视为离线 parked 并打印，超过上限则失败。
- 夹具失败（`fixtureCall`）、needs-review 数量不稳（`verifyNeedsReview`）、引用边不足（`seedCitationEdges`，至少 12 条）都会让运行直接失败，不再得到空状态。
- 离线夹具不产生参考文献，[edges.go](../../internal/tools/ui-lint/edges.go) 在解析完成后直接把真实引用结构（库内边 + 外部引用）写入 `refs` 表。
- 批注与笔记夹具取自被标注论文本身（ViT，`2010.11929`；`StartServerAndSeed` 优先选它为第二篇论文），不再用 Attention 论文的引文；`focus-ring-clipped` 探测与真实 Tab 一致：先把控件 `scrollIntoView({block:'nearest'})`（遵循 `scroll-padding`），再对容器内框做严格四边检查，最后恢复所有滚动位置；`overflow: hidden/clip` 容器不滚动，按原位严格检查，没有任何跳过。`.set-scroll` 因此新增 `scroll-padding-block`。`overflow-content` 规则跳过 `.sr-only` / `.visually-hidden` / `.graph-sr-only` 子树（屏幕阅读器镜像本就被裁成 1px），比给镜像行加 `overflow:hidden` 更精确且不放宽对可见内容的检查。
- 选择器优先 `data-tab-id`、`data-seg-value`、`data-nav-id`、`data-testid`，不用位置下标；`reader-annotations` 状态打开带标注的第二篇论文。

## 最窄档

- 新增 `--tight-sizes`（默认 `480x800`）与 `--tight-locales`（默认 `en`）：只对 en × light/dark 运行，每次约 +70 个状态（约 +1 分钟）。480 是快速粘贴窗口的最小宽度（`internal/app/shell/quickpaste.go`），也是主窗口最小宽度 960 在 200% 缩放下的 CSS 宽度；460 低于所有真实窗口的最小宽度，未纳入（实测 460 en 另有约 6 类重复违规，其中多数与 480 相同）。
- 阅读器状态在窄屏（<=760）侧栏默认关闭：`reader-thumbnails`/`reader-annotations` 的 PrepJS 会点工具栏的 `data-action="toggle-reader-sidebar"` 打开，CleanupJS 再关回默认。
- `label-not-top-aligned` 只豁免真正堆叠的行：标签整体位于值上方（`label.bottom <= value.top + 1`）**并且**两者行内起始边相差不超过 2px（LTR 比 left，RTL 比 right）；值被推到并排标签下方、或标签横向错位的情形仍然报告。
- 英文检测器对 de 增加借词白名单（`LOCALE_LOANWORDS`：`paper`/`papers`），德语界面里的 “Paper” 不再被计为英文词；其他语言与规则不变。
- 夹具钩子仅在 ui-lint 以 `?armari_ui_lint=1` 打开界面时由 `main.ts` 动态加载（`src/app/uiLintSeed.ts`），正常使用不监听。新增状态 `library-notes-compose`（笔记草稿已输入、“新建笔记”按钮可见）。

## 详情栏、设置与向导状态

- `settings-privacy-offline`：经 `armari:ui-lint-seed` 的 `privacy-offline` 把隐私页的联网模式显示为 `offline`（无头 Web 宿主不能改模式），检查被暂停的功能开关；清理时发 `privacy-offline-clear` 还原。
- `reader-highlight-tool`（高亮工具提示在状态栏）、`reader-paper-menu`（纸张菜单，仅 `>=1100px`，`WideOnly`；清理时关闭菜单）、`reader-annotation-edit`（编辑评论对话框）、`reader-outline-active`（翻到第 4 页，两条目同页起始，只高亮一条）、`graph-timeline-no-edges`（孤立种子的时间线，无空纵轴）。阅读器工具按钮带 `data-action="reader-tool-<id>"` 钩子。
- 完整矩阵增加 6 个状态（每个状态 × 语言 × 尺寸 × 主题）。规则、阈值与基线均未改动。
- wizard：另有 4 个首次启动向导状态（`wizard-network`、`wizard-library`、`wizard-library-error`、`wizard-done`，定义在 [`wizard_views.go`](../../internal/tools/ui-lint/wizard_views.go)，经 `armari:ui-lint-seed` 的 `wizard-open`/`wizard-close` 播种），在其余状态之外再加这 4 个状态（共 37 个；各状态 × 语言 × 尺寸 × 主题）。

## paddleocr 新状态

- `settings-parsers-paddleocr-local`（自建服务：地址与探测读到的能力）、`settings-parsers-paddleocr-cloud`（云模式未设置：整份 PDF 上传警告、缺令牌、缺批准）、`settings-parsers-paddleocr-cloud-ready`（云模式已就绪：令牌已设、已批准、静态能力）。经 `armari:ui-lint-seed` 的 `paddleocr`（`local`/`cloud-needs-setup`/`cloud-ready`）播种配置、密钥、批准与探测状态，清理时发 `paddleocr-clear` 还原。无头夹具没有 PaddleOCR 服务与 AI Studio 账号，因此是视图状态。
- 检查器的缩写白名单加了 `paddleocr`、`paddlex`、`paddle`、`latex`、`ocr`（产品名与术语，与 `mineru` 同类）。规则、阈值与基线均未改动。

## 错误提示与批准表单状态

- `toast-error-details`（操作错误 toast，展开“详情”；种子 `toast-error`/`toast-clear`）、`settings-approvals-url-error`（经真实表单提交一个无 scheme 的地址，显示行内提示；同时种子 `approvals-rows`）、`settings-approvals-rows`（一条已批准的长源站 + 一条已撤销行）、`library-retraction` / `library-retraction-table`（种子 `retraction`：前三行标为已撤回/关注，详情横幅；舒适与表格布局）、`dialog-palette-annotation-long` / `dialog-palette-annotation-cjk`（面板搜索标注命中：长引文窗口化、带版面空格的中文高亮）。
- 夹具新增两条标注（一条长英文引文，一条带 PDF 版面空格的中文引文，第 3 页），因此标注页签与面板可测长引文与 CJK 高亮。
- `settings-parsers-mineru-cloud*` 现在滚动到 MinerU 区块再截图。规则、阈值与基线均未改动。
