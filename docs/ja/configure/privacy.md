# プライバシーと通信モード

armari は `offline` モードで起動し、すべての外部 HTTP クライアントが接続を開く前に中央のプライバシーゲートで検査を行います。

<img src="../../assets/diagrams/privacy-modes-dark.svg#gh-dark-mode-only" alt="armari の送信プライバシーゲート">
<img src="../../assets/diagrams/privacy-modes-light.svg#gh-light-mode-only" alt="armari の送信プライバシーゲート">

## 4 段階の通信モード

| モード | ループバック（`127.0.0.1` / `localhost`） | 公開学術 API（DOI、arXiv、OpenAlex、OA PDF） | 外部 AI・クラウド解析・タイトル検索 |
|---|---|---|---|
| `offline` | ブロック（ローカル `file://` Git 同期のみ可） | ブロック | ブロック |
| `no_upstream` | 許可 | ブロック | ブロック |
| `identifiers_only` | 許可 | DOI / arXiv ID 照会とオープンアクセス PDF 取得のみ許可 | ブロック |
| `identifiers_and_title` | 許可 | すべてのメタデータ・タイトル検索を許可 | 機能スイッチが有効なら許可 |

`no_upstream` では `127.0.0.1`・`::1`・`localhost` 上のサービス（ローカル起動した Ollama、GROBID、Docling、MinerU など）への接続が許可されますが、`offline` ではループバック宛て通信も含めて完全に遮断されます。

## 機能別の送信スイッチ

通信モードに加え、`config.toml` の `[privacy]` にある 7 つのブール値スイッチで用途ごとの送信を制御できます（いずれも既定 `true` のため、通信モードを引き上げた際に有効にしたいものだけ残せます）。

- `scrape_identifier`: DOI または arXiv ID による書誌情報の照会。
- `scrape_title`: タイトルと著者による Crossref・DBLP・OpenAlex 等の検索。
- `download_pdf`: 確認済みの OA 根拠または arXiv ID を持つ論文の PDF ダウンロード。
- `layout_parse`: 非プライベート論文の PDF を外部レイアウトパーサーへ送信。
- `embedding`: 非プライベート論文のテキストを外部埋め込み API へ送信。
- `extract`: 非プライベート論文のテキストを外部 LLM 構造化抽出へ送信。
- `update_check`: `runtime.source_url` に対するアプリ更新確認。

`crossref_mailto` に連絡先メールアドレスを設定すると、Crossref API へ polite pool ヘッダーを送れます。

## ライブラリごとの上書き設定

機密性の高いライブラリを `offline` に固定したまま、別の読書用ライブラリだけ `identifiers_only` に設定できます。

```sh
# 全体の既定値
armari privacy set --default-network-mode no_upstream

# 名前付きライブラリのみ上書き
armari -L lab-reading privacy set --library-network-mode identifiers_only
```

現在の全体設定およびライブラリ別設定は次のコマンドで確認できます。

```sh
armari privacy get --json
```

## プライベート論文とドメイン承認

**プライベート（Private）** に設定した論文は、通信モードに関わらずローカルから外に出ません。

- 外部へのタイトル検索・識別子照会・引用グラフ拡張の対象から常に除外されます。
- 非ループバックの外部パーサー、外部埋め込み、外部 LLM へは送信されません。
- 既定では同期スナップショットから除外され（`--include-private` 指定時のみ対象）、リモート MCP 呼び出しからも隠蔽されます（ローカル MCP で参照するには `mcp-policy set --private-visible` が必要です）。

同期リモート、オンライン探索、RSS 購読、カスタムサイト取得などの外部通信先については、`device.db` 上でドメイン/URL 単位の事前承認も管理されます。

```sh
armari approval list
armari approval grant --purpose sync --target-url https://github.com/you/armari-library.git
armari approval revoke --approval-id <approval-id>
```

## 関連ページ

- [AI・解析サービス](services.md): ループバックコンテナとクラウド API の使い分け。
- [MCP 連携](../integrate/mcp.md): ライブラリごとの MCP 書き込み権限とプライベート論文の公開設定。
- [マルチデバイス同期](../use/sync.md): プライベート除外と同期承認の仕組み。
