# kaitsumami

忙しい人のための、自分用ポッドキャスト要約サーバー。

登録した番組の新しい回を見つけて文字起こしし、30行ほどの日本語の要約にして、番組ごとの RSS で配ります。
要約は RSS の本文だけで読めます。全文の文字起こしは、各記事のリンク先(要パスワード)にあります。

- **番組の登録:** Web 画面で番組名から検索するか、サイトやフィードの URL を貼ります。OPML の書き出しと取り込みもできます。
- **海外の番組:** 要約はいつも日本語です。全文は原語のまま別ページに置くので、ブラウザの翻訳で読めます。
- **費用:** 推定額を、回ごと・番組ごと・月ごとに表示します。月の上限に達すると止まります。
- **バックアップ:** DB と番組リストを S3 互換ストレージに置き、DB がなければ起動時に自動で戻します。

Go のバイナリ1つと SQLite、それに ffmpeg で動きます。

## 動かす

必要なものは、ffmpeg(ffprobe も)と、さくらの AI Engine の API キーです。

```sh
go build -o kaitsumami ./cmd/kaitsumami
export KT_AI_API_KEY=...            # さくらの AI Engine のトークン
export KT_ADMIN_PASSWORD=...         # 画面に入るパスワード。自分で決めた長いもの
export KT_BASE_URL=https://kaitsumami.example.com
./kaitsumami serve
```

`KT_BASE_URL` の URL をブラウザで開くと、ユーザー名(既定は `admin`)とパスワードを聞かれます。「追加」から番組を登録してください。

RSS リーダーに入れる URL は番組ごとにあり、番組のページと一覧に出ます。
`./kaitsumami url` でも、全部の URL を表示できます(同じ環境変数で動かしてください)。

### Docker

リリースごとに、ffmpeg 入りのイメージ(linux/amd64 と linux/arm64)を `ghcr.io/tokuhirom/kaitsumami` に置いています。

```sh
docker run -d --name kaitsumami -p 127.0.0.1:8090:8090 -v kaitsumami:/data \
  -e KT_AI_API_KEY -e KT_ADMIN_PASSWORD -e KT_BASE_URL=https://kaitsumami.example.com \
  ghcr.io/tokuhirom/kaitsumami:latest
```

番組ごとの RSS の URL は `docker exec kaitsumami kaitsumami url` でも表示できます。

タグは `latest` か、`2026.1222.0` のようなバージョンです。DB とバックアップは `/data` に入ります。

### API キーなしで試す

番組・AI API・番組検索・S3 の偽物が付いています。画面と流れだけを確かめたいときに使います。
要約の中身は決まった文です。

```sh
go run ./tools/fakeserver    # 127.0.0.1:8099
```

```sh
KT_AI_BASE_URL=http://127.0.0.1:8099/v1 KT_DIRECTORY_BASE_URL=http://127.0.0.1:8099 \
KT_ALLOW_PRIVATE_NETWORKS=true KT_DB_PATH=demo.db KT_ADMIN_PASSWORD="$(openssl rand -hex 8 | tee /dev/stderr)" \
go run ./cmd/kaitsumami serve
```

最初に表示される16文字がパスワード(ユーザー名は `admin`)です。`http://127.0.0.1:8090` を開きます。

## アクセス制限

- **RSS** は番組ごとに `/podcasts/<番号>/<推測できない文字列>/feed.xml` にあり、この URL だけで守ります。RSS リーダーで読めるように、
  パスワードは聞きません。URL を知っている人は、誰でもその番組の要約を読めます。文字列は番組ごとに違うので、ほかの番組の URL は
  わかりません。
- **それ以外の画面**(トップ、要約、全文、番組の登録、費用など)は普通の URL で、Basic 認証が要ります。
  `KT_ADMIN_PASSWORD` を設定していないと、どの画面も開きません。
- `/healthz` は死活監視用で、認証はありません。返すのは `ok` だけです。

バージョンは各ページの下に、稼働時間は「状況」に出ます。

注意すること:

- Basic 認証のパスワードは暗号化されずに流れるので、必ず HTTPS で公開してください。試行回数の制限はないので、長いパスワードにしてください。
- 登録や設定の変更は、同じサイトの画面から送られたものだけを受け付けます(CSRF 対策)。`Host` を書き換えるリバースプロキシを
  使うときは、`KT_BASE_URL` を設定してください。
- RSS の URL の元になる鍵は DB に入っていて、バックアップから戻しても変わりません。バックアップの置き場所も非公開にしてください。
- RSS の URL が漏れたら `kaitsumami rotate-url` で作り直します。サーバーの再起動は要りません。全部の番組の URL が変わるので、
  RSS リーダーの登録は入れ直しです。
- 全レスポンスに `Referrer-Policy: same-origin` と `X-Robots-Tag: noindex, nofollow` を付けています。
  RSS の URL は、リバースプロキシのアクセスログには残ります。

## 費用

[さくらの AI Engine の料金表](https://ai.sakura.ad.jp/sakura-ai/ai-engine/)(税込、2026-12-21 に確認)を既定の単価にしています。

| | 単価 | 無料枠 |
|---|---|---|
| 文字起こし `whisper-large-v3-turbo` | 0.5円 / 60秒 | 月50リクエスト |
| 要約 `gpt-oss-120b` | 入力 0.15円、出力 0.75円 / 1万トークン | 月3,000リクエスト(チャット全体) |

ほとんどが文字起こしの分です。1時間の回で約30円、4時間で約120円になります。

画面の金額は、送った音声の長さとトークン数に単価を掛けた**推定**です。

- 無料枠は差し引いていません。実際の請求はこれより安いことがあります。
- 音声は1リクエストごとに分単位で切り上げ、トークンは端数のまま計算しています。料金表の「最小単位ごと」がどこで切り上がるかは
  確認できていないので、トークンの分は少しずれるかもしれません。
- 応答が返らなかったリクエスト(タイムアウトなど)も、請求されうるので数えます。API がエラーを返したものは数えません。
- 単価は呼び出しごとに記録するので、後で変えても過去の金額は変わりません。

かかりすぎないように、次のようにしています。

- 自動で処理するのは、番組ごとに最新の3本だけです。過去の回は画面から1本ずつ始められます。
- 4時間を超える回は自動では処理しません。
- 今月の推定額が1,500円に達すると、翌月まで止まります。
- 文字起こしは25分ごとに保存します。途中で失敗しても、続きから始めます。
- 要約だけを作り直すときは、保存した文字起こしを使います。

## 設定

すべて環境変数です。

| 変数 | 既定 | 説明 |
|---|---|---|
| `KT_AI_API_KEY` | (なし) | AI API のキー。ないと、番組の登録だけができる状態で起動します。 |
| `KT_ADMIN_PASSWORD` | (なし) | 画面に入る Basic 認証のパスワード。ないと、RSS 以外は閉じたままです。 |
| `KT_ADMIN_USER` | `admin` | Basic 認証のユーザー名。`:` は使えません。 |
| `KT_BASE_URL` | (なし) | 公開する URL の先頭。例: `https://kaitsumami.example.com`。ないときはリクエストから組み立てます。 |
| `KT_LISTEN` | `127.0.0.1:8090` | 待ち受けるアドレス。`serve --listen` が優先です。 |
| `KT_DB_PATH` | `kaitsumami.db` | SQLite のファイル。 |
| `KT_WORK_DIR` | `work` | 音声を一時的に置く場所。1本終わるごとに消します。 |
| `KT_SCAN_INTERVAL` | `1h` | 新着を確認する間隔。 |
| `KT_LATEST_EPISODES` | `3` | 番組ごとに自動で処理する最新の本数。`0` なら手動だけ。 |
| `KT_MAX_EPISODE_MINUTES` | `240` | これより長い回は自動で処理しません。`0` で無制限。 |
| `KT_MONTHLY_BUDGET_YEN` | `1500` | 月の推定額の上限(手動で始めた回も含む)。`0` で無制限。 |
| `KT_MAX_AUDIO_MB` | `500` | 音声ファイルの大きさの上限。 |
| `KT_SUMMARY_LINES` | `30` | 要約の行数の目安。 |
| `KT_CHUNK_MINUTES` | `25` | 1回に送る音声の長さ(1〜29)。短くすると無料枠のリクエスト数を多く使います。 |
| `KT_SECTION_CHARS` | `8000` | 長い文字起こしを区間ごとに要約するときの、1区間の文字数。 |
| `KT_AI_BASE_URL` | `https://api.ai.sakura.ad.jp/v1` | OpenAI 互換 API の URL。 |
| `KT_CHAT_MODEL` | `gpt-oss-120b` | 要約に使うモデル。 |
| `KT_CHAT_REASONING_EFFORT` | `low` | `reasoning_effort` の値。`off` で送りません。 |
| `KT_TRANSCRIBE_BASE_URL` | `KT_AI_BASE_URL` と同じ | 文字起こしだけ別の OpenAI 互換サーバーにするとき。 |
| `KT_TRANSCRIBE_API_KEY` | 同じサーバーなら `KT_AI_API_KEY` | 別のサーバーには `KT_AI_API_KEY` を送りません。 |
| `KT_TRANSCRIBE_MODEL` | `whisper-large-v3-turbo` | 文字起こしに使うモデル。 |
| `KT_TRANSCRIBE_RESPONSE_FORMAT` | (送らない) | 時刻を返せるサーバーなら `verbose_json`。時刻は DB に保存します(画面ではまだ使っていません)。 |
| `KT_PRICE_AUDIO_PER_MINUTE` | さくらの料金表 | 文字起こし1分の単価(円)。 |
| `KT_PRICE_CHAT_INPUT_PER_10K` / `KT_PRICE_CHAT_OUTPUT_PER_10K` | さくらの料金表 | 1万トークンの単価(円)。 |
| `KT_DIRECTORY_COUNTRY` | `JP` | 番組検索に使う Apple Podcasts の国。 |
| `KT_DIRECTORY_BASE_URL` | `https://itunes.apple.com` | 番組検索の API。 |
| `KT_USER_AGENT` | `kaitsumami/0.1` | フィードと音声を取るときの User-Agent。 |
| `KT_ALLOW_PRIVATE_NETWORKS` | `false` | フィードと音声の取得で内部アドレスを許します。手元での試験用です。 |
| `KT_BACKUP_*` | | 下の「バックアップ」を参照。 |

## バックアップ

feedla の `FR_BACKUP_*` と同じ形です。prefix は分けてあるので、同じバケットを使えます。

| 変数 | 既定 | 説明 |
|---|---|---|
| `KT_BACKUP_DIR` | (なし) | 手元の置き場所。設定するとバックアップが有効になります。 |
| `KT_BACKUP_GENERATIONS` | `7` | 手元に残す世代数。 |
| `KT_BACKUP_REMOTE_ENDPOINT` | (なし) | S3 互換ストレージ。例: `https://s3.isk01.sakurastorage.jp`。`KT_BACKUP_DIR` も必要です。 |
| `KT_BACKUP_REMOTE_REGION` | `jp-north-1` | リージョン。 |
| `KT_BACKUP_REMOTE_BUCKET` | (なし) | バケット。 |
| `KT_BACKUP_REMOTE_ACCESS_KEY` / `KT_BACKUP_REMOTE_SECRET_KEY` | (なし) | キー。 |
| `KT_BACKUP_REMOTE_PREFIX` | `kaitsumami/` | オブジェクトキーの prefix。 |
| `KT_BACKUP_REMOTE_GENERATIONS` | `5` | ストレージに残す世代数。 |

- 1日1回と、番組を登録・解除した1分後に、`kaitsumami-YYYYMMDD.db` と `.opml` を保存します。OPML に入るのは番組の元のフィードで、
  要約の RSS の URL は入りません。
- `KT_DB_PATH` のファイルがない状態で `serve` すると、手元とストレージのうち新しいほうから戻します。
- 番組が一度も登録されていない DB は保存しません。空の DB で良いバックアップを上書きしないためです。
- `kaitsumami backup` ですぐに保存、`kaitsumami backup <file>` で好きな場所に書き出します。

## まだ確かめていないこと

開発環境に API キーと外部への接続がなかったので、次は偽のサーバーでだけ試しています。

- さくらの AI Engine での文字起こしと要約。要約の読みやすさと、`gpt-oss-120b` が `reasoning_effort` を受け付けるかを含みます。
- Apple の検索 API(iTunes Search API)。フィードの URL が入る `feedUrl` は、Apple の説明ページには載っていません。
- さくらのオブジェクトストレージへの保存と復元。
- 実際の番組のフィードと音声。
- ブラウザでの見た目。

## いまの制約

- さくらの AI Engine は時刻を返さないので、全文は25分ごとの区切りで表示します。区切りの境目の言葉は欠けることがあります。
- 文字起こしの清書はしていません。ただし「うんうんうん…」のように同じ言葉が5回以上(1文字なら10回以上)続くところは、認識の誤りが多いので、
  全文の表示と要約の前に「うんうん…」と縮めます。DB の文字起こしは元のままです。前の版で作った要約は「要約だけ作り直す」で直せます。
- Spotify だけで配信している番組は、フィードがないので扱えません。

## リリース

[tagpr](https://github.com/Songmu/tagpr) で管理しています。main に変更が入るとリリース用の PR ができ、
それをマージするとタグが付き、GoReleaser がバイナリを GitHub Releases に、イメージを ghcr.io に出します。
失敗したときは、release ワークフローをタグ名を指定して手動で動かします。

## ライセンス

[MIT License](LICENSE)

ghcr.io のイメージには Alpine Linux のパッケージ(ffmpeg など)も入っています。それらには、それぞれのライセンスが適用されます。
