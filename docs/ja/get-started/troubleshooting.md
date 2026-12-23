# トラブルシューティング

起動エラー、データベースのロック問題、`config.toml` の警告、埋め込みモデルの未取得、PDF 表示の不具合などを診断します。

## まずは armari doctor を実行する

ターミナルで `armari doctor` を実行すると、デーモンの起動や OS キーチェーンのロック解除を行わずに、`config.toml`、シークレットバックエンド、データディレクトリのファイルシステム、DB ファイル、デーモン状態、ライブラリ紐付け、AI/埋め込みモデルを点検します。

```sh
armari doctor
armari doctor --json
```

| チェック項目 | ステータス | 内容 |
|---|---|---|
| `config` | `warn` / `fail` | TOML 構文エラー、セキュリティ設定の不正、未知のキー、または現ビルドより新しい `config_version` |
| `secrets` | `fail` | `plaintext_file` の欠落、またはパーミッション不備（ディレクトリ `0700`、ファイル `0600` が必須） |
| `data_dir` | `fail` | データディレクトリが存在しない、読み取れない、またはネットワークマウント（NFS/SMB/CIFS/9p/sshfs）上にある |
| `databases` | `warn` / `fail` | `armari.db` または `device.db` が欠落・空である（`armari library init` が必要） |
| `daemon` | `warn` / `fail` | 常駐デーモンが停止している、または起動中だが `/readyz` が未準備 |
| `library_open` | `fail` | DB 内の `library_uuid` と `device.db` のバインディングが一致しない |
| `library_cloud_sync` | `warn` | 添付ディレクトリが iCloud Drive または OneDrive 配下にある |
| `embedding` / `ai_*` | `warn` / `fail` | 内蔵モデル未ダウンロード、チェックサム不一致、またはループバック以外の AI URL が `https://` でない |

## インストールと起動時の問題

### macOS で「壊れているため開けません」または「開発元を検証できません」と表示される

手動ダウンロードした zip はアドホック署名で公証がないため、隔離フラグを外してください。

```sh
xattr -dr com.apple.quarantine /Applications/armari.app
```

または **システム設定 > プライバシーとセキュリティ** の **このまま開く** を押します。

### 古い macOS でデスクトップ画面が崩れる・真っ白になる

armari は macOS 13 Ventura 以降かつ Safari/WebKit 16.2 以降を前提としています。それより古い環境では CSS の `:has`、`@container`、`color-mix` が動作しません。

### 起動時のスキーマ不一致エラー（`schemaMismatch`）

データベースの `schema_version` が現在のビルドより新しい場合（armari をアップグレードしてください）、またはスキーマ指紋がない・未知の形式である場合（プレリリース版のテスト DB など）は開かずに停止します。互換性のある古いデータベースは、DB ファイルの横に `*.pre-v<N>-to-v<M>.bak` のバックアップを作成したうえで自動的に前方マイグレーションされます。

### アップグレード後の再索引

スキーマ変更を伴うアップグレード（0.2 の論文単位インデックス移行など）では、移行前バックアップ（`armari.db.pre-v*-to-v*.bak`）を作成し、古い派生テーブルを削除してバックグラウンドで全文検索と論文ベクトルを再構築します。再構築中は検索結果に `indexBuilding` または `semanticUnavailable` の警告が出ることがありますが、完了すると自動的に消えます。大規模なライブラリでは、デーモンを停止して並列のオフライン再構築を実行できます。

```sh
armari daemon stop
armari index rebuild --offline --workers 4
```

### データディレクトリがネットワークファイルシステムと判定された

SQLite の破損を防ぐため、NFS、SMB、CIFS、9p、Ceph、AFS、sshfs 上のデータディレクトリは拒否されます。`--data` または `ARMARI_DATA_DIR` でデータディレクトリをローカルディスクへ移し、PDF 添付フォルダ（`--library-dir`）のみ共有ストレージに置く運用を推奨します。リスクを承知で強制許可する場合は、`armari library init`・`armari serve`・`armari doctor` に `--allow-network-fs` を渡してください。

## 設定とデーモン

### config.toml の警告や一部機能の無効化

- **構文エラーまたは不正な `config_version`**: ディスク上のファイルは変更せず、内蔵既定値（セキュリティ系機能はすべて無効）で起動します。ファイルを修正して `armari setting reload` を実行するか再起動してください。
- **セキュリティ設定セクションのエラー**（`privacy`、`secrets`、`mcp.tools`、`mcp.http_*`、`remote`）: 問題のある機能のみが無効化され、他のセクションは通常通り読み込まれます。
- **現ビルドより新しい `config_version`**: 既知フィールドのみ読み取り専用で読み込み、設定ファイルの上書きによる新設定の消失を防ぐため設定変更を拒否します。

### デーモンが応答しない・再起動できない

状態を確認し、`<dataDir>/logs/` のログを確認してください。

```sh
armari daemon status --json
armari daemon restart
```

macOS デスクトップアプリが動作中に `armari daemon stop` または `armari daemon restart` を実行すると拒否されます。その場合はメニューバーまたは `Cmd+Q` でアプリを終了してください。

## 検索・モデル・PDF リーダー

### セマンティック検索がキーワード検索のみにフォールバックする（`semanticUnavailable`）

ハイブリッド検索には有効な埋め込みモデルが必要です。既定の `builtin` `fast` プロファイルを使う場合は、オンライン時にモデルを一度取得するかオフラインからインポートしてください。

```sh
armari embed status
armari embed fetch fast
```

整合性検証で `verified: false` となった場合は、完全検証または再取得を行います。

```sh
armari embed verify --full
```

### PDF リーダーで日本語などの CJK 文字が抜ける

PDF に埋め込まれていない CJK フォント（`shiftjis`、`gb2312`、`big5`、`hangeul`）が使われている場合、armari は OS のフォントディレクトリから代替フォントを読み込みます。不足している文字セットの警告バナーが出た場合は、対応するシステムフォント（Linux なら `fonts-noto-cjk` など）をインストールしてドキュメントを開き直してください。

## ログと不具合の報告

ローテーションされるデーモン・MCP・パーサーのログは `<dataDir>/logs/` に保存されます（[ファイルとディレクトリ](../reference/files.md)を参照）。一時的に詳細なデバッグログを取るには次を実行します。

```sh
armari config set logging.level=debug
```

ログを共有する際は、抄録・ノート・PDF 本文が含まれないよう `logging.include_content = false`（既定値）のままにしてください。[GitHub Issues](https://github.com/signalridge/armari/issues) へ報告する際は、`armari doctor --json` の出力、関連ログ、OS バージョンを添えてください。
