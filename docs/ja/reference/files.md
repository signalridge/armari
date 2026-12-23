# ファイルとディレクトリ

armari は設定ファイル、SQLite のアプリ状態、ユーザー添付ファイルをそれぞれ独立したディレクトリに分けて管理します。

<img src="../../assets/diagrams/data-layout-dark.svg#gh-dark-mode-only" alt="armari のディレクトリ構成：config.toml、dataDir の SQLite・実行時ファイル、libraryDir の添付 PDF と派生キャッシュ">
<img src="../../assets/diagrams/data-layout-light.svg#gh-light-mode-only" alt="armari のディレクトリ構成：config.toml、dataDir の SQLite・実行時ファイル、libraryDir の添付 PDF と派生キャッシュ">

## OS ごとの既定パス

| 種別 | macOS | Linux | Windows |
|---|---|---|---|
| `config.toml` | `~/.config/armari/config.toml` | `${XDG_CONFIG_HOME:-~/.config}/armari/config.toml` | `%APPDATA%\armari\config.toml` |
| `dataDir` | `~/Library/Application Support/armari` | `${XDG_DATA_HOME:-~/.local/share}/armari` | `%APPDATA%\armari` |
| 既定の `libraryDir` | `~/armari` | `~/armari` | `%USERPROFILE%\armari` |

`armari library init --library <name>` で追加した名前付きライブラリの添付ディレクトリは、`--library-dir` で明示しない限り `<dataDir>/libraries/<name>/library/` になります。

## `dataDir` 内の構造

```text
dataDir/
├── device.db                 # デバイス全体のライブラリ一覧・OAuth クライアント・トークン・送信許可
├── armari.db                 # 既定ライブラリの SQLite DB（-wal / -shm を含む）
├── armari.db.pre-v1-to-v2.bak  # マイグレーション前の自動バックアップ（7 日後に削除）
├── libraries/
│   └── <name>/
│       ├── armari.db         # 名前付きライブラリの SQLite DB
│       └── library/          # 当該名前付きライブラリの既定添付ルート
├── models/                   # SHA-256 検証済みの内蔵埋め込み・リランカーモデル
├── sync/
│   └── <remote_id>/          # 分離された Git / LFS 作業ツリーまたは WebDAV 同期キャッシュ
├── parse-services/           # パーサー死活監視キャッシュおよび一時ファイル
├── backups/                  # 同期前の自動セーフティスナップショット（pre-sync-*.db）
├── logs/                     # ローテーションされるデーモン・MCP・パーサーのログ
├── daemon.sock               # 常駐デーモンの Unix ドメインソケット（--runtime-dir 指定時はそちら）
├── daemon.json               # 稼働中デーモンの検出情報（pid、version、socket）
└── armari.lock               # 単一インスタンス排他ロックファイル
```

デスクトップアプリや `armari serve` の稼働中に `*.db` ファイルを直接コピーしないでください。整合性のあるバックアップを取る場合は `armari backup <dest-dir>` を実行します。

## `libraryDir` 内の構造

```text
libraryDir/
├── papers/
│   └── <2-hex-shard>/
│       └── <paper_id>/
│           └── <filename>.pdf
└── derived/
    └── <sha256>/
        └── <parser>-<version>-<config_hash>/
            ├── doc.json      # 正規化済みの章・段落・PDF バウンディングボックス位置情報
            └── raw.*         # パーサーの生出力（TEI XML や Markdown など）
```

- **管理ファイルとリンクファイル**: 管理モードで取り込んだ PDF は `papers/<2-hex-shard>/<paper_id>/` に配置されます。リンクモードでは元の場所へ置いたままハッシュ計算と `derived/` への解析結果キャッシュのみを行います。
- **派生キャッシュのキー設計**: 解析結果はファイル SHA-256・パーサー名・バージョン・設定ハッシュの組み合わせで保存されるため、再インデックスや埋め込みモデル変更時に PDF レイアウト解析をやり直さずに済みます。
- **同期競合時の退避ファイル**: 同期時に同一引用キーやパスでハッシュの異なるファイルが衝突した場合、上書きせず `-conflict-<sha8>` を付けたファイル名で両方を残します。

## 関連ページ

- [ストレージとシークレット](../configure/storage-and-secrets.md): 添付ディレクトリの移動、バックアップ、シークレットバックエンド。
- [設定リファレンス](../configure/settings.md): `config.toml` のセクションとキー一覧。
- [CLI リファレンス](cli.md): `--config`・`--data`・`--library-dir`・`--runtime-dir` フラグ。
