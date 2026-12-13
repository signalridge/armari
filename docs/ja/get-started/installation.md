# インストール

armari は macOS および Linux、またはコンテナイメージ上で動作します。デスクトップ版とヘッドレスサーバー版は同一コードベースからビルドされ、リリース配布物は macOS デスクトップ（`arm64`、`amd64`）および Linux ヘッドレス（`amd64`、`arm64`）を対象としています。

## システム要件

- **macOS デスクトップアプリ**: macOS 12 Monterey 以降。WebView UI は Safari/WebKit 16.2 以降（CSS `:has`、`@container`、`color-mix`）を必要とします。
- **Linux ヘッドレスバイナリ**: `amd64` または `arm64`（`CGO_ENABLED=0` によるピュア Go 構成で、C コンパイラ不要で動作します）。
- **ローカルストレージ**: SQLite データディレクトリはローカルファイルシステム上に配置してください。NFS、SMB、CIFS、9p、sshfs などのネットワークマウントは SQLite のロック破損を防ぐため既定で拒否されます。

## macOS

### Homebrew cask

```sh
brew tap signalridge/tap
brew trust signalridge/tap
brew install --cask signalridge/tap/armari
```

利用中の Homebrew でサードパーティ tap の信頼設定が必要な場合は、先に `brew trust signalridge/tap` を実行してください。cask により `/Applications` へ `armari.app` が配置され、同梱の `armari` CLI が `PATH` へリンクされるほか、隔離属性（quarantine）も自動的に解除されます。

### 手動ダウンロード

1. [GitHub Releases](https://github.com/signalridge/armari/releases) から `armari_<version>_darwin_arm64.zip`（Apple シリコン）または `armari_<version>_darwin_amd64.zip`（Intel）と `SHA256SUMS` をダウンロードします。
2. チェックサムを検証します。

```sh
shasum -a 256 -c SHA256SUMS --ignore-missing
```

3. zip を展開し、`armari.app` を `/Applications` へドラッグします。

リリースビルドはアドホック署名であり Apple Developer の公証を受けていないため、初回起動時に Gatekeeper によるブロックが発生します。以下のいずれかの方法で許可してください。

- **システム設定 > プライバシーとセキュリティ** を開き、armari の通知横にある **このまま開く** をクリックします。
- またはターミナルで次を実行します。

```sh
xattr -dr com.apple.quarantine /Applications/armari.app
```

手動インストール後に CLI を利用するには、`/Applications/armari.app/Contents/MacOS` を `PATH` に追加するか、`~/.local/bin` へシンボリックリンクを作成してください。

## Linux ヘッドレスバイナリ

1. [GitHub Releases](https://github.com/signalridge/armari/releases) から `armari_<version>_linux_amd64.tar.gz` または `armari_<version>_linux_arm64.tar.gz` と `SHA256SUMS` を取得します。
2. チェックサムを検証して配置します。

```sh
sha256sum -c SHA256SUMS --ignore-missing
tar xzf armari_<version>_linux_amd64.tar.gz
install -m 755 armari_<version>_linux_amd64/armari /usr/local/bin/armari
armari --version
```

Linux 版アーカイブには CLI、ヘッドレスサーバー（`armari serve`）、MCP サーバー（`armari mcp`）、内蔵 Web UI がすべて含まれます。

## コンテナイメージ（GHCR）

GitHub Container Registry 上にマルチアーキテクチャ（`linux/amd64`、`linux/arm64`）の非 root イメージ（`65532:65532`）が公開されています。

```sh
docker pull ghcr.io/signalridge/armari:latest
```

このイメージは `/var/lib/armari` をローカルロック可能なボリュームにマウントする前提で、`ARMARI_DATA_DIR=/var/lib/armari/data` と `ARMARI_LIBRARY_DIR=/var/lib/armari/library` を設定しています。初期化手順や systemd / Compose 構成は[ヘッドレスサーバー](../integrate/server.md)を参照してください。

## ソースからのビルド

必要なツール:

- Go 1.27 以降（完全ピュア Go、`CGO_ENABLED=0`）
- [Bun](https://bun.sh)（フロントエンド依存関係、型チェック、`mygo-cli` によるデスクトップパッケージング用）

```sh
git clone https://github.com/signalridge/armari
cd armari
bun install --frozen-lockfile
```

macOS デスクトップアプリ（`build/darwin-<arch>/armari.app`、例: `build/darwin-arm64/armari.app`）またはヘッドレスバイナリ（`build/armari`）をビルドします。

```sh
make build            # デスクトップアプリを build/ に出力
make build-headless   # 内蔵 Web UI 付きのヘッドレスバイナリ build/armari を出力
```

## 初回セットアップ

デスクトップ版では、`armari.app` を初めて起動するとセットアップウィザードが開き、既定の通信モード、ライブラリ名、添付ファイルの保存先（既定は `~/armari`）を設定します。

ヘッドレス Linux や CLI のみで使う場合は、`armari serve` を起動する前にライブラリを初期化します。

```sh
armari library init
armari doctor
```

シェル補完スクリプトを出力するには、利用中のシェルに合わせて実行してください。

```sh
armari completion zsh > ~/.zfunc/_armari
armari completion bash > ~/.local/share/bash-completion/completions/armari
armari completion fish > ~/.config/fish/completions/armari.fish
```

続いて[クイックスタート](quickstart.md)で最初の論文を取り込みます。
