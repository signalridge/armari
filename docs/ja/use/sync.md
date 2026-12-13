# マルチデバイス同期

Git（+ Git LFS）または WebDAV を用いて、書誌メタデータ、ノート、注釈、フォルダ、タグ、抽出結果の手動修正、管理用 PDF をデバイス間で同期します。

> **オプトインのプレビュー機能:** マルチデバイス同期は既定で無効化されており、環境変数 `ARMARI_FEATURE_REMOTE_SYNC=1` を設定して起動した場合のみ有効になります。未設定時はすべての `sync*` 操作が `policyDenied` を返します。

<img src="../../assets/diagrams/sync-flow-dark.svg#gh-dark-mode-only" alt="armari マルチデバイス同期のデータフロー：同期前スナップショットと非公開論文の除外、Git/LFS または WebDAV 転送、3 者マージ、ジャーナル反映">
<img src="../../assets/diagrams/sync-flow-light.svg#gh-light-mode-only" alt="armari マルチデバイス同期のデータフロー：同期前スナップショットと非公開論文の除外、Git/LFS または WebDAV 転送、3 者マージ、ジャーナル反映">

## 対応バックエンド

| バックエンド（`--kind`） | 転送方式 | 仕様と注意点 |
|---|---|---|
| `git` | 外部の `git` および `git-lfs` コマンド | `<dataDir>/sync/<remote_id>/git-repo/` に専用作業リポジトリを作成し、PDF 添付フォルダ内には `.git` を置きません |
| `huggingface` | Hugging Face データセットリポジトリ（Git + LFS） | `--hugging-face-user` と `--hugging-face-repo` を正規化し、公開・非公開設定を検証します |
| `webdav` | 内蔵 Go HTTP クライアント | 内容アドレス型ストア（`objects/<sha[:2]>/<sha256>`）、`.armari-manifest.json`、リースロックを使用。サーバー側の `ETag` 対応と事前ディレクトリ作成が必要です |

公開設定（Public）の Git / Hugging Face リポジトリに対しては既定で PDF アップロードを拒否（`ErrPublicRepoPDFRefused`）します。メタデータのみ同期したい場合は `--allow-public-metadata-only` を明示してください。

## 同期リモートの設定手順

1. `ARMARI_FEATURE_REMOTE_SYNC=1` を付けて armari または `armari serve` を起動します。
2. HTTPS の Git / Hugging Face / WebDAV リモートを使う場合は、通信モードを `identifiers_only` 以上に変更し、`purpose = "sync"` を承認します（`file://` のローカル Git リモートは `offline` / `no_upstream` でも動作します）。

```sh
armari privacy set --library-network-mode identifiers_only
armari approval grant --purpose sync --target-url https://github.com/you/armari-library.git
```

3. リモートを登録します（トークンは OS のシークレットストアに保存され、SQLite や `.git/config` には書き込まれません）。

```sh
armari sync-remote create \
  --kind git \
  --url https://github.com/you/armari-library.git \
  --branch main \
  --token "<pat>"
```

4. 同期を実行して完了を待ちます。

```sh
armari sync run --wait
```

`sync-remote create` / `update` では `--on-demand-pdf`（メタデータのみ先に同期し、必要な PDF だけ `armari sync download` で取得）、`--convert-linked-to-managed`、`--auto-sync-interval-minutes`（0 は手動、最大 43200）、`--include-private`（既定オフ）を指定できます。

## 3 者マージと競合解決

すべての同期実行前に、`<dataDir>/backups/` へ安全スナップショット（`pre-sync-*.db`、最新 3 世代保持）を保存します。

- **単一値フィールド**: 新しい `updated_at` タイムスタンプ側を採用します。
- **タグ・フォルダ・著者・注釈・抽出修正**: 集合またはキー単位でマージします。
- **ノートの同時編集**: 新しい方をアクティブのままにし、古い方の本文を `# Conflict copy (<device>)` という別ノートとして保存するため内容が失われません。
- **添付ハッシュ衝突または引用キー重複**: 両方のファイルを `-conflict-<sha8>` サフィックス付き（`role="other"`）で残し、`sync_conflicts` に記録します。

競合の確認と解決:

```sh
armari sync-conflict list
armari sync-conflict resolve --id <conflict-id> --choice kept   # または discarded
```

## プライバシーと保護仕様

- `IncludePrivate = false`（既定）の場合、プライベート論文はスナップショット、Git ツリー、WebDAV アップロードから完全に除外されます。
- WebDAV 接続では自己署名 TLS 証明書を拒否し、既存の `linked` ファイルとハッシュが食い違う場合は上書きせず `-conflict-<sha8>` として退避します。
- ファイルの反映前には SQLite へクラッシュ安全なマテリアライズジャーナルを記録します。
