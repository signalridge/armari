# ヘッドレスサーバー

Linux サーバーやコンテナ上で `armari serve` を実行すると、ローカル Unix ソケット、任意のループバック MCP/HTTP リスナー、OAuth 2.1 と WebAuthn パスキー付きのリモート HTTPS エンドポイント、内蔵 Web UI を常時稼働させられます。

## ローカルデーモンとリモートサーバー

<img src="../../assets/diagrams/server-topology-dark.svg#gh-dark-mode-only" alt="armari ヘッドレスサーバー構成：ローカル daemon.sock UDS、ループバック 127.0.0.1:43115 HTTP/MCP、OAuth 2.1・パスキー・PAT 対応のリモート HTTPS リスナー">
<img src="../../assets/diagrams/server-topology-light.svg#gh-light-mode-only" alt="armari ヘッドレスサーバー構成：ローカル daemon.sock UDS、ループバック 127.0.0.1:43115 HTTP/MCP、OAuth 2.1・パスキー・PAT 対応のリモート HTTPS リスナー">

- **ローカル常駐デーモン（`armari serve` / `armari daemon start`）**: `<dataDir>/daemon.sock` でローカル CLI と `armari mcp` を受け付けます。`[mcp] http_enabled = true` のときは `127.0.0.1:43115` でも Streamable HTTP を待ち受けます。
- **リモート HTTPS サーバー（`[remote] enabled = true`）**: `remote.listen` で指定したアドレス上で `/api/v1/*`、`/mcp`、OAuth 2.1 エンドポイント、および（任意で）Web UI を公開します。ネイティブ TLS とリバースプロキシ背後の両構成に対応します。

SQLite のデータディレクトリはローカルファイルシステム（`ext4`、`xfs`、APFS）に配置してください。NFS や SMB 上での WAL ロックは破損の原因となるため、`armari serve` は `--allow-network-fs` を明示しない限り起動を拒否します。

## リモートアクセスの設定

`config.toml` に `[remote]` セクションを追加します（`[remote]` 配下の変更には再起動が必要です）。

```toml
[remote]
enabled = true
listen = "127.0.0.1:8443"
public_url = "https://armari.example.com"
trusted_proxies = ["127.0.0.1/32", "::1/128"]
web_ui_enabled = true
allow_dynamic_registration = false
```

- **Caddy や Nginx の背後に置く場合**: `listen = "127.0.0.1:8443"` とし、`tls_cert` / `tls_key` は空のままにして、`trusted_proxies` にプロキシの CIDR を設定します。プロキシ側で HTTPS 終端し、`Host`・`X-Forwarded-For`・`X-Forwarded-Proto` を転送してください。
- **直接 TLS 終端する場合**: `listen = "0.0.0.0:8443"` として `tls_cert = "/path/to/fullchain.pem"` と `tls_key = "/path/to/privkey.pem"` を指定します。
- **`public_url` の制約**: パスを含まないオリジンのみ指定可能で、ループバック（`localhost` / `127.0.0.1` / `::1`）以外は `https://` が必須です。
- **通信モードの前提条件**: 新規作成したライブラリは既定で `offline` モードになります。すべてのライブラリが `offline` の場合、`armari serve` はリモートリスナーの起動をスキップします。少なくとも 1 つのライブラリを `no_upstream`（または `identifiers_only` / `identifiers_and_title`）に変更してください:

```sh
armari privacy set --library-network-mode no_upstream
```

## リモートクライアント認証

リモート接続には暗黙のローカルオーナー権限は付与されません。スコープ付き認証情報で許可します。

- **個人アクセストークン（`armp_...`）**: ライブラリ単位のスコープ、有効期限、任意の MCP ツール許可リストを指定してトークンを発行します。

```sh
armari token create \
  --label "laptop-claude" \
  --scopes armari:read,armari:content \
  --ttl-days 90 \
  --json
```

表示された `armp_` トークンはその場で保管してください（DB にはハッシュのみ保存されます）。`armari token list`、`armari token issue`（既存 PAT からの短命トークン派生）、`armari token revoke` で管理できます。

- **OAuth 2.1 クライアント**: `armari oauth-client create` で PKCE 公開クライアントや機密クライアントを事前登録できます。DCR / CIMD を使う場合は `allow_dynamic_registration = true` を設定します。
- **Web UI パスキー**: ブラウザから WebAuthn パスキーでサインインでき、`armari passkey list` / `armari passkey revoke` で確認・削除できます。

## systemd での運用

リポジトリにシステム単位用 `deploy/armari.service` とユーザー単位用 `deploy/armari.user.service` が同梱されています。

```sh
# システムサービスとしてのセットアップ例
sudo useradd --system --home-dir /var/lib/armari --create-home armari
sudo -u armari ARMARI_DATA_DIR=/var/lib/armari armari library init --library-dir /var/lib/armari/library
sudo cp deploy/armari.service /etc/systemd/system/armari.service
sudo systemctl enable --now armari
```

API キー等は `LoadCredential=llm_api_key:/etc/armari/llm.key`（`$CREDENTIALS_DIRECTORY` 経由で自動認識）または `ARMARI_SECRET_*` 環境変数で渡せます。

監視スクリプトやヘルスチェックでは、別プロセスを起動せずに応答を確認できます：

```sh
armari healthcheck --json
```

## Docker での運用

`Dockerfile` は `CGO_ENABLED=0` で静的マルチステージイメージを構築し、非 root の `USER 65532:65532` で実行されます。既定で `ARMARI_DATA_DIR=/var/lib/armari/data`、`ARMARI_LIBRARY_DIR=/var/lib/armari/library` および永続ボリューム `/var/lib/armari` が設定されます（`/config` ボリュームはありません）。ヘッドレスモードのシークレットは既定で `headless_readonly` となり、`ARMARI_SECRET_*` 環境変数（または `$CREDENTIALS_DIRECTORY`）を参照します。`config.toml` をカスタマイズする場合は任意の場所へマウントして `ARMARI_CONFIG` で指定してください。

UID/GID `65532:65532` が書き込み可能なホストディレクトリを準備して初回初期化を行い、読み取り専用ルートファイルシステムで起動します。

```sh
mkdir -p ./armari-vol/data ./armari-vol/library
sudo chown -R 65532:65532 ./armari-vol

docker run --rm --read-only --tmpfs /tmp \
  -v "$(pwd)/armari-vol:/var/lib/armari" \
  ghcr.io/signalridge/armari:latest library init

docker run -d --name armari --read-only --tmpfs /tmp \
  -v "$(pwd)/armari-vol:/var/lib/armari" \
  -p 127.0.0.1:43115:43115 \
  ghcr.io/signalridge/armari:latest serve --http-listen 0.0.0.0:43115
```

`deploy/compose.yaml` はローカルの PDF 解析サービス（`127.0.0.1` にバインドされる `grobid` と `docling-serve`）のみを定義しており、`armari` 本体のコンテナは含みません。

```sh
docker compose -f deploy/compose.yaml up -d
```

## 関連ページ

- [ストレージとシークレット](../configure/storage-and-secrets.md): `headless_readonly` と `plaintext_file` バックエンドの詳細。
- [環境変数リファレンス](../reference/environment.md): `ARMARI_SERVE_LISTEN`、`ARMARI_DRAIN`、`ARMARI_SECRET_*` の仕様。
- [設定リファレンス](../configure/settings.md): `[remote]` と `[mcp]` の全キー一覧。
