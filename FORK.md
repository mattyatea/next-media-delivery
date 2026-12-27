# フォークについて

このリポジトリは [highemerly/next-media-delivery](https://github.com/highemerly/next-media-delivery) のフォーク。
nanasphere（fd-sns.com などの Misskey のテナント）の共有のメディアプロキシ `proxy.fdhost-usercontent.jp` で使う。
本家に合わせて README.md・docs/ は本家の書き方のまま残し、フォークで変えたところには「フォークで追加」「フォークで変更」と書いた。

## 本家との違い

| 何を | 本家 | このフォーク | 主なファイル |
|---|---|---|---|
| 取得・変換のログ | 取得先 URL とエラーの原文を出力する | 通信や変換の失敗理由を分類し、URL・ホスト名・外部エラーの原文は記録しない。ストリーム、転送先、panic 回復時も対象 | `internal/handler/`・`internal/converter/converter.go`・`internal/middleware/recovery.go` |
| 画像の寸法 | 画素数の検査時と縮小時にそれぞれ読み取る | 検査で得た寸法を同じリクエストの縮小処理でも使う。`CONVERT_MAX_PIXELS=0` でも縮小に必要な寸法は読み取る | `internal/converter/converter.go`・`internal/converter/size_test.go` |
| 画像の受け渡し | 取得した本文をハンドラーで再度読み込む | 取得済みの画像バイト列を共有し、ファイルシステム L2 の読み書きでも再読込を省く。動画・音声のストリームは従来どおり | `internal/fetcher/fetcher.go`・`internal/cache/l2/`・`internal/handler/proxy.go` |
| 静止画の変換 | 中間 PNG に既定の圧縮レベルを使う | `static` の中間 PNG だけ圧縮レベルを 1 にして、変換枠の占有時間を短くする。WebP の品質やバッジ用 PNG の設定は維持 | `internal/converter/converter.go` |
| キャッシュと処理時間の計測 | 管理用 `/stats` | `METRICS_PORT` を指定すると専用ポートの `/metrics` でキャッシュの各結果、L2 のタイムアウト数、L2 読み取り・外部取得・変換待ち・変換の所要時間、変換の種類別の回数と処理時間を取得できる | `internal/handler/metrics.go`・`internal/metrics/`・`internal/converter/`・`internal/server/server.go` |
| DNS でホストが見つからないとき | 新規接続のたびに名前解決する | 実際に失敗したホストの名前解決を 60 秒間省く（最大 1,024 ホスト）。一時的な失敗・タイムアウトは対象外。ヒットは Circuit Breaker の失敗に数えない | `internal/fetcher/dns.go`・`internal/fetcher/ssrf.go`・`internal/handler/proxy.go` |
| オリジンへの User-Agent | `NextMediaDelivery/<版> (+https://github.com/highemerly/media-delivery; misskey compatible media proxy; instance=<CDN_NAME>)` | `nanasphere-mediaproxy/<版> (+https://nanasphere.7si.app)`。`FETCH_USER_AGENT` で変えられる（`{version}` を版に置き換える） | `internal/fetcher/fetcher.go` |
| 429 の扱い | ほかの 4xx と同じ（Cache-Control `CACHE_CONTROL_4XXERROR`、Negative Cache `NEGATIVE_CACHE_TTL_40X`＝既定 24 時間、fallback は `CACHE_CONTROL_FAILOVER`＝既定 1 日） | ホストごとの短い時間（`RATELIMIT_RETRY_HOSTS`・`RATELIMIT_RETRY_DEFAULT`、`Retry-After` があればそれと短いほう）を、エラーの応答・Negative Cache・fallback のすべてに使う。`Retry-After` を付けて返す | `internal/ratelimit/`・`internal/handler/proxy.go` |
| 429 を返したホストへの送信 | 止めない（ほかの URL はそのまま取りに行く） | 最初の 429 から同じ時間、そのホストには送らず、キャッシュに無い URL にはすぐに 429 かダミー画像を返す（max-age は窓の残り時間）。`RATELIMIT_HOST_BACKOFF=false` で止められる | `internal/ratelimit/backoff.go`・`internal/handler/proxy.go` |
| 自分たちのプロキシを指す `?url=` | そのまま取りに行く（テナントの `/proxy/` は共有プロキシへリダイレクトするので、自分自身を取ることになり拒否される） | `CDN_NAME` のホストと `UNWRAP_PROXY_HOSTS` のホストの `/proxy/` を指していれば、中の URL を取り出し、各段の variant のフラグを合わせて元画像を直接取る（`UNWRAP_MAX_DEPTH` 段まで） | `internal/unwrap/`・`internal/handler/proxy.go`（0.） |
| 自分たちのプロキシへのリダイレクト | 自分自身はブラックリストにあるので 403（テナントの `/avatar/@user@host` → 共有プロキシの 302 がこれに当たる） | リダイレクト先が `CDN_NAME` のホストか `UNWRAP_PROXY_HOSTS` の `/proxy/` で `url` を持つなら、たどらずにその `url` とフラグを取り出して元画像を直接取る（`UNWRAP_MAX_DEPTH` 段まで。SSRF とブラックリストは最終的な取得先で判定） | `internal/fetcher/fetcher.go`・`internal/handler/proxy.go`・`internal/unwrap/unwrap.go` |
| 変換できない ICO・BMP | 変換の失敗（fallback なしは 502） | 1 MiB 以下なら元画像をそのまま 200 で返してキャッシュする（`badge=1` を除く）。URL プレビューの favicon.ico のため | `internal/handler/proxy.go`（`passthroughTypes`） |
| `emoji=1` / `avatar=1` の縮小の基準 | 四角い枠（128×128 / 320×320）に収めるので、横長の画像は幅も縮む（4000×800 → 128×25） | 高さだけを 128px / 320px にそろえ、幅はアスペクト比に従う（Misskey の media-proxy・media-proxy-rs と同じ。4000×800 → 640×128）。拡大はしない | `internal/converter/converter.go` |
| `static=1` の上限 | 原寸のまま WebP 化する | 長辺 2048px に収める（`max_pixels: 2048` だった media-proxy-rs と同じ）。`thumbnailUrl` として約 740 CSS px の枠に出すので、原寸だと数 MiB のサムネイルになり、タイムラインが遅れて blurhash の仮画像が長く残る | `internal/converter/converter.go` |
| L2 | S3 の口と NoopStore だけ（S3 は未実装） | 共有ファイルシステム（NFS）の L2（`L2_BACKEND=fs`）。一時ファイル → rename、読んだら更新時刻を新しくし、TTL と合計の上限で掃除（ロックファイルで 1 Pod だけ）。読み書きに時間の上限と同時数の上限を付け、NFS が止まってもリクエストを止めない | `internal/cache/l2/fs.go`・`internal/config/config.go`・`cmd/media-delivery/serve.go` |
| variant なしの動画・音声 | 本文を全部メモリに読んでから返す（`MAX_FILE_SIZE` を超えれば 413、Range なし） | video/* ・ audio/* はメモリにためずにストリームで返す。`Range`・`If-Range` をオリジンへ送り、200 / 206 と `Content-Range` などを返す。L1・L2・singleflight は使わない。上限は `STREAM_MAX_FILE_SIZE`（既定 4GiB、`0` で止める） | `internal/handler/stream.go`・`internal/fetcher/stream.go`・`internal/middleware/timeout.go`（`Untimed`）・`internal/response/response.go`（`WriteStreamHeaders`） |
| 5xx・ネットワークエラーのときの fallback の Cache-Control | `CACHE_CONTROL_FAILOVER`（既定 1 日） | `CACHE_CONTROL_5XXERROR`（一時的な失敗でダミー画像を長く残さない） | `internal/handler/proxy.go` |
| Circuit Breaker で遮断したときの応答 | 503、`max-age=1800` 固定。fallback は返さない | 503、max-age と `Retry-After` は OPEN の残り時間。`fallback` があればダミー画像（同じ max-age） | `internal/handler/proxy.go`・`internal/store/circuit.go` |
| オリジンの 2xx 以外の本文 | 4xx・5xx の本文も読む | 読まずに閉じる（使わないため） | `internal/fetcher/fetcher.go` |
| リリースのワークフロー | タグで本家のマニフェストのリポジトリへ版上げの PR を出す（`create-k8s-pr`） | そのジョブを外した。e2e は ghcr にログインしてから pull する（イメージが非公開でも動くように） | `.github/workflows/docker-build.yml`・`e2e.yml` |
| 版の付け方 | `vX.Y.Z`（tag-release で patch / minor / major を選ぶ） | `v<本家の版>-nanasphere.<連番>`（例 `v0.1.13-nanasphere.1`） | `.github/workflows/tag-release.yml` |

テストは `internal/ratelimit/ratelimit_test.go`・`internal/ratelimit/backoff_test.go`・`internal/unwrap/unwrap_test.go`・`internal/handler/unwrap_test.go`・`internal/handler/passthrough_test.go`・`internal/handler/l2fs_test.go`・`internal/cache/l2/fs_test.go`（止まった NFS を模したテストを含む）・`internal/handler/ratelimit_test.go`・`internal/fetcher/fork_test.go`（User-Agent・Retry-After・リダイレクト先の SSRF）・`internal/fetcher/proxyredirect_test.go`（自分たちのプロキシへのリダイレクト）・`internal/handler/proxyredirect_test.go`（リダイレクトの展開とループの上限）・`internal/converter/size_test.go`（`emoji` / `avatar` の高さ基準の縮小と、拡大しないこと）・`internal/handler/stream_test.go`・`internal/fetcher/stream_test.go`・`internal/middleware/timeout_test.go`（動画・音声のストリーム）と、インテグレーションテストの `scripts/test/18-rate-limit.sh`・`19-unwrap.sh`・`20-stream.sh`（`assets/test-video.mp4` と、`docker-compose.yml` の octet-origin の別名 `stream.octet-origin` を足した）（`.env.ci` と `scripts/test/origin-nginx.conf` に 429 を返す口を、`docker-compose.yml` の octet-origin にホスト名の別名を足した）。
`scripts/test/06-origin-headers.sh` は User-Agent の期待値を変えた。

## リリース

1. ブランチで直して push する（CI が go vet・go test・e2e を回す）。
2. main に取り込む（`gh pr create` → `gh pr merge --squash`、または手元で main に fast-forward して push）。
3. Actions の「Tag a release」を main で実行する（`gh workflow run tag-release.yml --ref main`）。
   本家の最新の版（main から辿れる `vX.Y.Z`）に `-nanasphere.<連番>` を付けたタグを打ち、イメージを `ghcr.io/mattyatea/next-media-delivery:<版>` に push し、e2e を回して GitHub Release を作る。
4. イメージのダイジェストを確かめ（`docker buildx imagetools inspect ghcr.io/mattyatea/next-media-delivery:<版>`）、infra リポジトリの `k8s/infra/media-proxy.yaml` の `image:` を `<版>@sha256:<ダイジェスト>` に書き換えてコミットする（Flux が反映する）。

## 本家の更新の取り込み方

```bash
git remote add upstream https://github.com/highemerly/next-media-delivery.git  # 初回だけ
git fetch upstream --tags
git switch main
git switch -c sync/upstream-<本家の版>
git merge upstream/main          # rebase ではなく merge（フォークのタグと履歴を保つ）
```

ぶつかりやすいところ。

- `internal/handler/proxy.go`：フォークの変更は、先頭の入れ子を外す処理（0.）・Negative Cache のヒット・Circuit Breaker の遮断・オリジンへ送る直前の 429 の窓（9.5）・`originFetch` の 2xx 以外・`handleOriginError` の fallback・末尾の `originErrorCacheControl`・`fallbackCacheControl`・`setRetryAfter` に集まっている。
  本家がエラーの扱いを変えたら、429 の分岐（`http.StatusTooManyRequests`）が先に来ることと、fallback の Cache-Control が `fallbackCacheControl` を通ることを保つ。
- `internal/fetcher/fetcher.go`：User-Agent（`DefaultUserAgent`・`UserAgent`）と、2xx 以外で `Result` に `RetryAfter`・`FinalHost` を入れるところ。ストリームのための `streamClient`・`setRequestHeaders`・`Fetch` の中の media probe（`WithMediaProbe`）。
- `internal/handler/proxy.go` のストリーム：9.7 の Range の分岐、`streamMediaError` の分岐、`originFetch` の media probe。エラーの扱いは `fetchError`・`originStatusError` にまとめてあり、`serveStream` も使う。
- `README.md`：仕様表の 429・fallback・Circuit Breaker の行、環境変数の表の `RATELIMIT_*`・`FETCH_USER_AGENT`。
- `.github/workflows/docker-build.yml`・`tag-release.yml`・`e2e.yml`：本家がワークフローを変えたら、`create-k8s-pr` を外したままにし、版の付け方を上のとおりに保つ。
- `scripts/test/06-origin-headers.sh`：User-Agent の期待値。

取り込んだら、ブランチで CI（unit と e2e）が通ることを確かめてから main に入れ、上の「リリース」で新しい版を出す。
本家の版が上がっていれば、連番は 1 から始まる（例 `v0.1.14-nanasphere.1`）。

手元で unit テストを回すときは libvips が要る。Mac では Docker で回すと楽。

```bash
docker run --rm -v "$PWD":/src -w /src golang:1.27.4-bookworm bash -c \
  'apt-get update -qq && apt-get install -y -qq --no-install-recommends libvips-dev >/dev/null && go vet ./... && go test ./...'
```

e2e は `cp .env.ci .env && docker compose up -d --wait --build && bash scripts/test/run-all.sh`。
Docker Desktop の compose のネットワークが 192.168.x.x になる環境では、`.env` の `ORIGIN_ALLOWED_PRIVATE_NETWORKS` にそのサブネットを足す（`.env.ci` は CI の 172.16.0.0/12 のまま）。
