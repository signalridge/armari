# AI・解析サービス

armari は既定のままローカルで PDF 解析と埋め込み計算を行えますが、レイアウト認識パーサー、外部埋め込みモデル、クロスエンコーダ再ランキング、LLM 構造化抽出のためにローカルコンテナやクラウド API を接続することもできます。

## 内蔵パーサーと外部 PDF パーサー

すべての外部パーサーは `[privacy]`（`layout_parse` スイッチとプライベート論文除外）に従い、無効時や拒否時には内蔵 PDFium WebAssembly ワーカーへフォールバックします。

| セクション | 既定 URL | モードと主な設定 |
|---|---|---|
| `[services.grobid]` | `http://127.0.0.1:8070` | `enabled`（既定 `false`）。TEI XML 形式で構造と参考文献を抽出 |
| `[services.docling]` | `http://127.0.0.1:5001` | `enabled`（既定 `false`）。レイアウト保持型 Docling HTTP サービス |
| `[services.mineru]` | `http://127.0.0.1:8000` | `mode`（`"local"` / `"cloud"`）、`cloud_model`（`"vlm"` / `"pipeline"`）、スロット `mineru_api_token` |
| `[services.paddleocr]` | `http://127.0.0.1:8080` | `mode`（`"local"` / `"cloud"`）、`cloud_model`（既定 `"PaddleOCR-VL-1.5"`、他に `"PP-StructureV3"`）、`chart_recognition`、`restructure_pages`、`markdown_ignore_labels`、スロット `paddleocr_api_token` |

MinerU 4.x の `mineru-kit file-parse-server` を使う場合は `url = "http://127.0.0.1:8003"` を設定してください。クラウドモードはプロバイダー上限を超える PDF（MinerU クラウド: 200 MB 超または 200 ページ超、PaddleOCR クラウド: 50 MB 超または 1000 ページ超）を拒否し、プライベート論文は常にスキップします。

## 埋め込みモデルと再ランキング

`[services.embedding]` は既定で `provider = "builtin"`、`profile = "fast"` を使用します。内蔵モデルは SHA-256 ダイジェストで検証され `<dataDir>/models/` に配置されます。

| プロファイル | モデル | 次元数 | 目安サイズ |
|---|---|---|---|
| `fast` | `minishlab/potion-multilingual-128M` | 256 | 約 531 MB |
| `quality` | `intfloat/multilingual-e5-small` | 384 | 約 487 MB |
| `max` | `BAAI/bge-m3` | 1024 | 約 2.28 GB |

内蔵モデル（および任意のリランカー `BAAI/bge-reranker-base`、約 1.13 GB）の管理コマンド:

```sh
armari embed profiles
armari embed fetch quality
armari embed verify
```

オフライン環境では別マシンで取得したモデルフォルダを `armari embed import` で SHA-256 検証付きで取り込めます。

また `[services.embedding]` には `none`、`ollama`（既定 `http://127.0.0.1:11434`）、`openai`、`gemini`、`jina`、`voyage`、`openai-compatible`（`model`・`dim`・`api_key` 指定）も選べます。再ランキングは `[services.rerank]`（`none`、`builtin`、`cohere`、`jina`、`voyage`、`siliconflow`、`siliconflow-global`、`rerank-compatible`、`top_n` 最大 `30`）で設定します。

## LLM プロバイダーとプリセット

`privacy.extract = true` のとき、`[services.llm]` がスキーマ検証付き論文カード抽出（`armari extraction run`）を実行します。対応 `provider` は `none`、`ollama`、`openai`、`anthropic`、`gemini`、`openai-compatible` です。

OpenAI 互換エンドポイントでは `provider = "openai-compatible"` と名前付き `preset` を組み合わせて指定できます。

```toml
[services.llm]
provider = "openai-compatible"
preset = "deepseek"
model = "deepseek-chat"
api_key = { store = "llm_api_key" }
```

指定可能な `preset` は `deepseek`、`dashscope`（別名 `qwen`）、`dashscope-intl`、`moonshot`（別名 `kimi`）、`moonshot-global`、`zhipu`、`siliconflow`、`siliconflow-global`、`openrouter`、`opencodego`（別名 `opencode-go`）、`vllm`、`lmstudio`、`llamacpp` です。`provider = "openai"` では `api` で `"chat"` または `"responses"` を切り替えられます。

## 疎通確認

設定済みのパーサー・埋め込み・リランカー・LLM エンドポイントを一括点検するには次を実行します。

```sh
armari service list
armari service probe
```

## 関連ページ

- [プライバシー設定](privacy.md): どのデータまで外部送信を許可するか制御します。
- [検索](../use/search.md): 埋め込みと再ランキングがハイブリッド検索へどう使われるか。
- [ストレージとシークレット](storage-and-secrets.md): API キーの安全な保管方法。
