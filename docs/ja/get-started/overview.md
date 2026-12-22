# 概要

armari は、macOS・Windows デスクトップアプリ、CLI、MCP サーバー、Linux ヘッドレスサーバーを単一バイナリで提供するローカルファーストの文献管理ツールです。

PDF ファイル、注釈、ノート、全文検索インデックスはすべてローカルの SQLite データベースと管理用添付ディレクトリに保存されます。新規作成したライブラリは既定で `offline` モードとなり、メタデータ取得やオンライン検索、外部サービスを明示的に有効化するまで外部への通信を行いません。

<img src="../../assets/diagrams/ingest-pipeline-dark.svg#gh-dark-mode-only" alt="armari の取り込み・検索パイプライン">
<img src="../../assets/diagrams/ingest-pipeline-light.svg#gh-light-mode-only" alt="armari の取り込み・検索パイプライン">

## 主な機能

- PDF、DOI、arXiv ID、PMID、BibTeX、RIS、EndNote、CSL-JSON、Zotero 7 ライブラリを取り込めます。
- 既定では内蔵の PDFium WebAssembly ワーカーでローカル解析を行い、必要に応じて GROBID、Docling、MinerU、PaddleOCR へ切り替えてレイアウト解析を実行できます。
- 抄録、ノート、注釈、本文テキストを SQLite FTS5 と論文レベルの int8 ベクトルインデックスに格納し、キーワード検索・セマンティック検索・ハイブリッド検索を実行できます。
- 内蔵 WASM PDF リーダー上で、ハイライト・下線・領域選択キャプチャ・コメント・システム CJK フォールバックフォントを使った閲覧を行えます。
- 安定した引用キーを自動生成し、CSL 1.0.2（`apa`、`gb-t-7714-2015`、`ieee`、`chicago-author-date`）の書式整形および BibTeX、BibLaTeX、RIS、CSL-JSON 書き出しに対応しています。独自の CSL スタイルも追加できます。
- 解析した参考文献からローカルの引用グラフを構築し、許可したデータソースに対して OpenAlex や Semantic Scholar で 1 ホップのオンライン拡張を行えます。

## 単一バイナリで使える 4 つのサーフェス

すべての入口が同じ常駐ホストに接続し、共通の操作レジストリ経由で実行されます。

| サーフェス | エントリーポイント | 用途 |
|---|---|---|
| デスクトップアプリ | `armari`（macOS、Windows） | ネイティブ WebView ワークスペース、Quick Paste フローティングウィンドウ、メニューバー常駐 |
| CLI | `armari <noun> <verb>` | ローカル Unix ソケット経由の軽量クライアント（必要に応じてウィンドウなしデーモンを自動起動） |
| MCP サーバー | `armari mcp` または `/mcp` | Claude Code、Claude Desktop、OpenAI Codex、Cursor 向け Stdio / Streamable HTTP ツール |
| ヘッドレスサーバー | `armari serve` | `/api/v1/*` HTTP API、内蔵 Web UI、OAuth 2.1、WebAuthn パスキーを提供する常駐サーバー |

## プライバシー境界

外部への HTTP 通信は、送信前に必ずフェイルクローズ型のプライバシーゲートを通過します。

<img src="../../assets/diagrams/privacy-modes-dark.svg#gh-dark-mode-only" alt="armari の送信プライバシーゲート">
<img src="../../assets/diagrams/privacy-modes-light.svg#gh-light-mode-only" alt="armari の送信プライバシーゲート">

- 新規ライブラリは常に `offline` で開始します。
- プライベート（Private）に設定した論文は、メタデータ照会、引用グラフ拡張、外部（非ループバック）パーサー、リモート MCP 応答のいずれにも送信されません。
- API キーやトークンは OS キーチェーン、環境変数、systemd 資格情報、またはパーミッション `0600` の専用ファイルに保存され、SQLite や `config.toml` には保存されません。

## 開発状況とライセンス

armari は 1.0 リリース前のソフトウェアであり、ライセンスは `AGPL-3.0-or-later` です。データベーススキーマ変更は番号付きの前方マイグレーションとして提供され、起動時やバックアップ復元時にアップグレード前のバックアップ（`armari.db.pre-v<N>-to-v<M>.bak`）を自動作成します。なお、1.0 到達までは操作コントラクトが変更される場合があります。

## 次のステップ

- [インストール](installation.md): macOS、Linux、Docker への導入手順とソースからのビルド方法。
- [クイックスタート](quickstart.md): 最初の PDF 取り込み、ハイブリッド検索、注釈、引用書き出しを試します。
- [プライバシー設定](../configure/privacy.md): 通信モードとホスト単位の承認ルールを確認します。
- [MCP 連携](../integrate/mcp.md): Claude Code、Codex、Cursor とライブラリを接続します。
