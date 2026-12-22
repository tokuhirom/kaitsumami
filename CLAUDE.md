# CLAUDE.md

kaitsumami の開発に関する指示。使い方と設定は README.md を参照。

## 構成

- `cmd/kaitsumami` … 起動とサブコマンド
- `internal/worker` … フィードの巡回と、取得 → 分割 → 文字起こし → 要約の流れ
- `internal/ai` … OpenAI 互換 API のクライアント。`Transcriber` と `Chatter` が差し替え口
- `internal/transcript` … 文字起こしの繰り返しを縮める。DB には元の文を残し、要約の前と表示のときだけ使う
- `internal/directory` … 番組検索。`Directory` が差し替え口
- `internal/safehttp` … フィードと音声の取得（SSRF 対策込み）
- `internal/web` … 画面と RSS。JavaScript は使わない
- `internal/remotebackup`, `internal/restore`, `internal/safehttp/dialer.go` と store の一部は feedla からのコピー。
  片方で見つけたバグは、もう片方も確かめること

## 守ること

- **同じ音声に二度お金を払わない。** 文字起こしは1区切りごとに保存する。GUID が変わったフィードで
  再処理が始まらないことも含めて、`internal/worker` のテストで守っている。
- **課金されうる API 呼び出しは必ず `ai.AttemptFunc` に報告する。** 費用の推定と月の上限はこれだけが頼り。
- **フィード由来の URL は `internal/safehttp` で取る。** 音声は `internal/audio` の `inputArgs` を付けずに
  ffmpeg に渡さない（プレイリストを装ったファイルに手元のファイルを読まれる）。
- **認証なしで返すのは、秘密の URL の RSS と `/healthz` だけ。** ほかは全部、Basic 認証と CSRF 対策の内側の mux に置く。
  足したら `internal/web/web_test.go` の `guarded` にも加えること。状態を変えるものは POST にする。
- **1つの番組の RSS の URL から、ほかの番組の URL がわかってはいけない。** `web.FeedPath` が DB の鍵から HMAC で作る。
  鍵そのものを URL や RSS の中に書かないこと。
- **RSS の秘密の URL とパスワードをログ、GUID、エラーメッセージに書かない。**
- フィードと LLM の出力は信用しない。画面では必ずエスケープする。
- コード・テスト・コミットメッセージに、特定の番組名や個別のフィード URL を書かない。`example.com` を使う。

## テスト

- `make test` と `make lint`。音声のテストには ffmpeg が要る（無いと skip される）。
- 外部サービスはすべて `internal/fakes` の偽物で試す。本物の API を叩くテストは書かない。

## リリース

- tagpr のリリース PR(`tagpr-from-*`)をマージすると、`tagpr.yml` が `release.yml` を呼び、GoReleaser が GitHub Releases と
  ghcr.io に出す。タグを手で打たないこと。
- `GITHUB_TOKEN` で作られた PR やタグは別のワークフローを起動しない。そのため、リリース PR の ci は `workflow_dispatch` で、
  release は `workflow_call` で起動している。
- イメージの中身を変えたら、CI の `release-check` がリリースと同じ手順で作って起動まで確かめる。
