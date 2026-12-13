# AI 与解析服务

armari 开箱即在本地解析 PDF 并计算静态向量，同时也支持接入本地容器或远程云端服务，提供版面还原、自定义向量模型、重排序与结构化抽取能力。

## 内置解析与外部 PDF 解析器

所有外部解析器均受 `[privacy]`（`layout_parse` 开关与私密文献排除策略）约束；若未开启或被拒绝，系统自动回退到本地内置 PDFium WebAssembly 解析。

| 配置节 | 默认地址 | 模式与关键选项 |
|---|---|---|
| `[services.grobid]` | `http://127.0.0.1:8070` | `enabled`（默认 `false`），输出 TEI XML 结构与参考文献 |
| `[services.docling]` | `http://127.0.0.1:5001` | `enabled`（默认 `false`），保留表格与版面结构的 Docling 服务 |
| `[services.mineru]` | `http://127.0.0.1:8000` | `mode`（`"local"` / `"cloud"`），`cloud_model`（`"vlm"` / `"pipeline"`），密钥槽 `mineru_api_token` |
| `[services.paddleocr]` | `http://127.0.0.1:8080` | `mode`（`"local"` / `"cloud"`），`cloud_model`（默认 `"PaddleOCR-VL-1.5"`，可选 `"PP-StructureV3"`），`chart_recognition`、`restructure_pages`、`markdown_ignore_labels`，密钥槽 `paddleocr_api_token` |

若使用 MinerU 4.x `mineru-kit file-parse-server`，请将 `url` 设为 `"http://127.0.0.1:8003"`。云端模式会主动拦截超出供应商限制的 PDF（MinerU 云端上限 200 MB / 200 页；PaddleOCR 云端上限 50 MB / 1000 页），且永远跳过私密文献。

## 向量模型与重排序

`[services.embedding]` 默认使用 `provider = "builtin"` 与 `profile = "fast"`。内置模型均带有 SHA-256 摘要校验并存放在 `<dataDir>/models/`：

| 档位 | 模型 | 维度 | 约占空间 |
|---|---|---|---|
| `fast` | `minishlab/potion-multilingual-128M` | 256 | ~531 MB |
| `quality` | `intfloat/multilingual-e5-small` | 384 | ~487 MB |
| `max` | `BAAI/bge-m3` | 1024 | ~2.28 GB |

管理内置模型（含可选的本地交叉编码重排序模型 `BAAI/bge-reranker-base`，约 1.13 GB）：

```sh
armari embed profiles
armari embed fetch quality
armari embed verify
```

在离线环境中，可从外部拷贝模型目录并通过 `armari embed import` 完成 SHA-256 校验与导入。

你也可将 `[services.embedding]` 改为 `none`、`ollama`（默认 `http://127.0.0.1:11434`）、`openai`、`gemini`、`jina`、`voyage` 或 `openai-compatible`（配合 `model`、`dim` 与 `api_key`）。外部重排序可通过 `[services.rerank]` 配置（`none`、`builtin`、`cohere`、`jina`、`voyage`、`siliconflow`、`siliconflow-global`、`rerank-compatible`，`top_n` 上限 `30`）。

## LLM 服务与预设

当 `privacy.extract = true` 时，`[services.llm]` 负责结构化论文卡片提取（`armari extraction run`）。支持的 `provider` 包括 `none`、`ollama`、`openai`、`anthropic`、`gemini` 与 `openai-compatible`。

使用兼容 OpenAI 协议的平台时，设定 `provider = "openai-compatible"` 并搭配内置 `preset`：

```toml
[services.llm]
provider = "openai-compatible"
preset = "deepseek"
model = "deepseek-chat"
api_key = { store = "llm_api_key" }
```

可选 `preset`：`deepseek`、`dashscope`（别名 `qwen`）、`dashscope-intl`、`moonshot`（别名 `kimi`）、`moonshot-global`、`zhipu`、`siliconflow`、`siliconflow-global`、`openrouter`、`opencodego`（别名 `opencode-go`）、`vllm`、`lmstudio` 与 `llamacpp`。当 `provider = "openai"` 时，可通过 `api` 切换 `"chat"` 或 `"responses"`。

## 检测服务连通性

在终端一键列出已配置服务并探测实时可达性：

```sh
armari service list
armari service probe
```

## 相关页面

- [隐私设置](privacy.md)：管理哪些元数据、文本或 PDF 允许发往本机以外。
- [检索](../use/search.md)：向量与重排序如何参与混合检索。
- [存储与密钥](storage-and-secrets.md)：在钥匙串或环境变量中托管 API 密钥。
