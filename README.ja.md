<div align="center">

<p>
  <img src="docs/assets/brand/armari-wordmark-dark.svg#gh-dark-mode-only" width="384" height="96" alt="armari">
  <img src="docs/assets/brand/armari-wordmark-light.svg#gh-light-mode-only" width="384" height="96" alt="armari">
</p>

<p><strong>ローカルファーストの文献管理・PDF リーダー。</strong></p>

<p>
  <a href="https://signalridge.github.io/armari/ja/">ウェブサイト</a> ·
  <a href="docs/README.md">ドキュメント</a> ·
  <a href="docs/ja/get-started/installation.md">インストール</a> ·
  <a href="docs/ja/get-started/quickstart.md">クイックスタート</a> ·
  <a href="README.md">English</a> ·
  <a href="README.zh-CN.md">简体中文</a> ·
  <strong>日本語</strong>
</p>

<p>
  <img src="docs/assets/screenshots/library-dark.png#gh-dark-mode-only" width="820" alt="armari ダークモードのライブラリ画面。フォルダー、タグ、論文一覧、詳細インスペクターを表示">
  <img src="docs/assets/screenshots/library-light.png#gh-light-mode-only" width="820" alt="armari ライトモードのライブラリ画面。フォルダー、タグ、論文一覧、詳細インスペクターを表示">
  <br><sub>スクリーンショットは Web 版の画面です。デスクトップアプリも同じレイアウトです。</sub>
</p>

</div>

armari は PDF、書誌情報、ノート、全文検索インデックスをすべてローカルの SQLite に保管します。macOS・Windows デスクトップアプリとヘッドレス Linux サーバーを同一の Pure Go コードベースからビルドし、UI、CLI、HTTP、MCP から同じ操作体系を呼び出せます。

## 主な機能

- **既定で完全オフライン。** 新規ライブラリは外部通信を行いません。PDF 解析と全文索引の作成は、プロバイダーを許可しない限り端末内で完結します。
- **論文単位のハイブリッド検索。** 内蔵 PDFium やローカルの GROBID、Docling、MinerU、PaddleOCR で論文を構造化ドキュメントツリーと本文に解析し、FTS5 とベクトル検索でセクション文脈とページ番号付きのスニペットを返します。
- **PDF リーダーと注釈。** 白紙とウォームダーク紙面の切り替え、4 色ハイライト、Markdown ノート、BibTeX・RIS・CSL 形式の引用出力に対応しています。
- **ローカル引用グラフ。** 所蔵論文間の引用関係、最短経路、引用文脈をそのまま辿れます。
- **ライブラリ単位の MCP 権限。** Claude Code や Codex に読み取り専用の検索・論文閲覧を提供し、書き込みや外部通信、非公開論文はライブラリごとに明示許可するまで無効に保ちます。

## クイックスタート

macOS では Homebrew で `armari.app` と `armari` コマンドをまとめて導入できます。

```sh
brew tap signalridge/tap
brew trust signalridge/tap # 外部 tap の信頼確認が必要な場合のみ
brew install --cask signalridge/tap/armari
```

手動で導入する場合は [GitHub Releases](https://github.com/signalridge/armari/releases) から `armari_<version>_darwin_arm64.zip` または `armari_<version>_darwin_amd64.zip` を取得し、`SHA256SUMS` で検証してください。現在の macOS 版はアドホック署名のみで公証を行っていないため、初回起動時は「システム設定」の「プライバシーとセキュリティ」から「このまま開く」を選ぶか、`xattr -dr com.apple.quarantine /Applications/armari.app` を実行します。デスクトップ版には macOS 13 以降（WebKit 16.2 以上）または Windows 10 以降が必要です。

Windows（`amd64` / `arm64`）では [Scoop](https://scoop.sh) で導入できます。

```powershell
scoop bucket add signalridge https://github.com/signalridge/scoop-bucket
scoop install signalridge/armari-app  # デスクトップアプリ（スタートメニューに登録）
scoop install signalridge/armari      # コンソール CLI・サーバー・MCP
```

または [GitHub Releases](https://github.com/signalridge/armari/releases) から `armari_<version>_windows_<arch>_setup.exe`（NSIS インストーラー）、`armari_<version>_windows_<arch>.exe`（ポータブル版）、`armari-cli_<version>_windows_<arch>.exe` を直接ダウンロードできます。現在の Windows ビルドは未署名のため、初回起動時に SmartScreen が表示された場合は「詳細情報 → 実行」を選択してください。

Linux サーバーやコンテナでは、`ghcr.io/signalridge/armari` またはリリースの `.tar.gz` を使い、先にライブラリを初期化してから起動します。

```sh
armari library init && armari serve
```

## 画面イメージ

<table>
  <tr>
    <td align="center">
      <img src="docs/assets/screenshots/reader-dark.png#gh-dark-mode-only" width="400" alt="armari ダークモードの PDF リーダー。白いページ、注釈サイドバー、ハイライトを表示">
      <img src="docs/assets/screenshots/reader-light.png#gh-light-mode-only" width="400" alt="armari ライトモードの PDF リーダー。白いページ、注釈サイドバー、ハイライトを表示">
      <br><sub>目次・注釈・紙面トーン切り替えを備えた PDF リーダー</sub>
    </td>
    <td align="center">
      <img src="docs/assets/screenshots/search-dark.png#gh-dark-mode-only" width="400" alt="armari ダークモードのコマンド・パッセージ検索パレット">
      <img src="docs/assets/screenshots/search-light.png#gh-light-mode-only" width="400" alt="armari ライトモードのコマンド・パッセージ検索パレット">
      <br><sub>該当ページへ直接ジャンプできるコマンド＆パッセージ検索</sub>
    </td>
  </tr>
</table>

<p align="center">
  <img src="docs/assets/screenshots/graph-dark.png#gh-dark-mode-only" width="820" alt="armari ダークモードの引用グラフ。1 本の論文と 40 件の引用関係を表示">
  <img src="docs/assets/screenshots/graph-light.png#gh-light-mode-only" width="820" alt="armari ライトモードの引用グラフ。1 本の論文と 40 件の引用関係を表示">
  <br><sub>発行年別の配色で隣接文献と文脈を確認できるローカル引用グラフ</sub>
</p>

## アーキテクチャ

すべての入口は `app` 層の操作レジストリを経由し、`transport`、`app`、`domain`、`platform` の単方向依存と cgo なしの Pure Go 構成を保っています。

<p align="center">
  <img src="docs/assets/diagrams/architecture-dark.svg#gh-dark-mode-only" width="820" alt="armari の 4 層アーキテクチャ：Desktop・CLI・HTTP・MCP の各入口が op.Registry と resident ホスト経由で domain 層と SQLite へ接続する構成（ダーク）">
  <img src="docs/assets/diagrams/architecture-light.svg#gh-light-mode-only" width="820" alt="armari の 4 層アーキテクチャ：Desktop・CLI・HTTP・MCP の各入口が op.Registry と resident ホスト経由で domain 層と SQLite へ接続する構成（ライト）">
</p>

## MCP

Claude Code には stdio 経由で接続します。起動中のデスクトップ版へ転送し、未起動ならヘッドレスデーモンを自動で立ち上げます。

```sh
claude mcp add --transport stdio armari -- armari mcp
```

OpenAI Codex では `~/.codex/config.toml` に以下を追記します。

```toml
[mcp_servers.armari]
command = "armari"
args = ["mcp"]
```

## ドキュメント

| ドキュメント | 内容 |
| --- | --- |
| [ドキュメント目次](docs/README.md) | 日本語・English・简体中文の全ガイド一覧 |
| [インストール手順](docs/ja/get-started/installation.md) & [クイックスタート](docs/ja/get-started/quickstart.md) | 導入方法、ライブラリ作成、PDF 取り込みと検索 |
| [操作・ツールリファレンス](docs/ja/reference/operations.md) | 自動生成された CLI サブコマンド、MCP ツール、終了コード |
| [アーキテクチャ](docs/architecture.md) & [サブシステム](docs/subsystems/README.md) | 4 層構造、パッケージ境界、サブシステム内部設計 |
| [コントリビュートガイド](CONTRIBUTING.md) | ソースからのビルド、テスト、規約、ドキュメント生成 |
| [セキュリティポリシー](SECURITY.md) | 脆弱性の報告方法とサポート対象リリース |
| [変更履歴](CHANGELOG.md) | リリースノートと更新履歴 |

## 謝辞

armari の設計と実装は、エコシステム内の多くのプロジェクトと基盤に支えられています。

- **文献管理と閲覧ワークフロー:** paperlib、Zotero、Lattice
- **記憶と検索:** gbrain、hindsight
- **ビジュアルデザイン:** Tolaria。**常駐デーモンと CLI:** magpie
- **コアランタイムとレンダリング基盤:** [mygo](https://github.com/egoist/mygo)、PDFium / `@embedpdf`、[citeproc-go](https://github.com/signalridge/citeproc-go)、[River](https://github.com/riverqueue/river)

## ライセンス

[AGPL-3.0-or-later](LICENSE) の下で公開されています。サードパーティの著作権表示と通知は [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md) に記載しています。
