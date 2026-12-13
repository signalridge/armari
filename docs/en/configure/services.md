# AI and parsing services

armari parses PDFs and computes embeddings locally out of the box, and lets you connect local containers or remote cloud APIs for layout-aware parsing, embeddings, reranking, and LLM extraction.

## Built-in vs. external PDF parsers

All external parsers respect `[privacy]` gates (`layout_parse` and Private paper exclusion) and fall back cleanly to the embedded PDFium WebAssembly worker if disabled.

| Service section | Default URL | Modes & key options |
|---|---|---|
| `[services.grobid]` | `http://127.0.0.1:8070` | `enabled` (`false`); TEI XML scholarly metadata and references |
| `[services.docling]` | `http://127.0.0.1:5001` | `enabled` (`false`); structure-preserving Docling HTTP server |
| `[services.mineru]` | `http://127.0.0.1:8000` | `mode` (`"local"` or `"cloud"`), `cloud_model` (`"vlm"` or `"pipeline"`), secret slot `mineru_api_token` |
| `[services.paddleocr]` | `http://127.0.0.1:8080` | `mode` (`"local"` or `"cloud"`), `cloud_model` (`"PaddleOCR-VL-1.5"`, `"PP-StructureV3"`), `chart_recognition`, `restructure_pages`, `markdown_ignore_labels`, secret slot `paddleocr_api_token` |

For MinerU 4.x `mineru-kit file-parse-server`, set `url = "http://127.0.0.1:8003"`. Cloud modes reject files exceeding vendor caps (MinerU cloud: >200 MB or >200 pages; PaddleOCR cloud: >50 MB or >1000 pages) and always skip Private papers.

## Embedding and reranking models

By default `[services.embedding]` uses `provider = "builtin"` with `profile = "fast"`. Three built-in pure-Go models are pinned by SHA-256 digest and stored under `<dataDir>/models/`:

| Profile | Model | Dimensions | Approx. size |
|---|---|---|---|
| `fast` | `minishlab/potion-multilingual-128M` | 256 | ~531 MB |
| `quality` | `intfloat/multilingual-e5-small` | 384 | ~487 MB |
| `max` | `BAAI/bge-m3` | 1024 | ~2.28 GB |

Manage built-in models (plus the optional `BAAI/bge-reranker-base` cross-encoder reranker, ~1.13 GB):

```sh
armari embed profiles
armari embed fetch quality
armari embed verify
```

In air-gapped environments, download the files elsewhere and import with SHA-256 verification via `armari embed import`.

You can also point `[services.embedding]` to `none`, `ollama` (default `http://127.0.0.1:11434`), `openai`, `gemini`, `jina`, `voyage`, or `openai-compatible` (with `model`, `dim`, and `api_key`). For cross-encoder reranking beyond the built-in ONNX/Go model, configure `[services.rerank]` (`none`, `builtin`, `cohere`, `jina`, `voyage`, `siliconflow`, `siliconflow-global`, or `rerank-compatible`, `top_n` up to `30`).

## LLM providers and presets

`[services.llm]` powers schema-validated field extraction (`armari extraction run`) and reading-assisted queries when `privacy.extract = true`. Supported `provider` values are `none`, `ollama`, `openai`, `anthropic`, `gemini`, and `openai-compatible`.

For OpenAI-compatible endpoints, set `provider = "openai-compatible"` together with a named `preset`:

```toml
[services.llm]
provider = "openai-compatible"
preset = "deepseek"
model = "deepseek-chat"
api_key = { store = "llm_api_key" }
```

Available presets: `deepseek`, `dashscope` (`qwen`), `dashscope-intl`, `moonshot` (`kimi`), `moonshot-global`, `zhipu`, `siliconflow`, `siliconflow-global`, `openrouter`, `opencodego` (`opencode-go`), `vllm`, `lmstudio`, and `llamacpp`. When `provider = "openai"`, `api` selects `"chat"` or `"responses"`.

## Testing live reachability

Verify all configured parser, embedding, rerank, and LLM endpoints from the CLI:

```sh
armari service list
armari service probe
```

## Related pages

- [Privacy](privacy.md): control when metadata, text, or PDFs may leave localhost.
- [Search](../use/search.md): how embeddings and rerankers feed hybrid retrieval.
- [Storage and secrets](storage-and-secrets.md): store provider API keys in your keychain or environment.
