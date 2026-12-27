# Media Delivery

> このリポジトリは [highemerly/next-media-delivery](https://github.com/highemerly/next-media-delivery) のフォーク（nanasphere 向け）。本家との違いと、本家の更新の取り込み方は [FORK.md](FORK.md)。

## 概要

Go言語ベースで開発された Misskey 互換メディアプロキシ

- Kubernetes用に最適化
- 階層化されたキャッシュを持ち一定期間はオリジンへのアクセスを控える

## エンドポイント仕様（Misskey互換）

```
GET /proxy/{filename}?url={encoded_url}[&emoji=1][&avatar=1][&static=1][&preview=1][&badge=1][&ogp=1][&fallback][&debug=<key>]
```

`filename` の**拡張子**が出力フォーマットを決定する。それ以外の部分は CDN キャッシュ制御のための飾り。

| 拡張子 | 出力フォーマット | 備考 |
|---|---|---|
| `.avif` | AVIF | emoji / avatar / preview のみ対応。他は WebP にフォールバック |
| それ以外（`.webp`, `.png`, `.jpg` 等） | WebP（badge のみ PNG） | デフォルト動作 |

| パラメータ | 効果 | 出力 | Misskey互換 |
|---|---|---|---|
| `url=` | プロキシ対象URL（必須） | — | ✅ |
| `emoji=1` | 絵文字用縮小。高さだけを128pxにそろえ、幅はアスペクト比に従う（Misskey の media-proxy と同じ。アスペクト比を保ったまま高さを基準に縮小する）。アニメーション画像（APNG / GIF / WebP）は原本をそのまま返す（下記参照） | 高さ128px以下 WebP または AVIF（幅は元画像の比率） / アニメーション時は原本 | ✅ |
| `avatar=1` | アバター用縮小。高さだけを320pxにそろえ、幅はアスペクト比に従う（Misskey の media-proxy と同じ）。アニメーション画像（APNG / GIF / WebP）は原本をそのまま返す（下記参照） | 高さ320px以下 WebP または AVIF（幅は元画像の比率） / アニメーション時は原本 | ✅ |
| `static=1` | アニメーション先頭フレームのみ。`emoji=1` / `avatar=1` と併用した場合は縮小しつつ静止画化する | WebP静止画（長辺2048px以下・拡大なし） | ✅ |
| `preview=1` | プレビュー用縮小 | 200×200以下 WebP または AVIF | ✅ |
| `badge=1` | Webプッシュ通知バッジ | 96×96 PNG | ✅ |
| `ogp=1` | OGカード用縮小（X/Twitter が AVIF 非対応のため WebP 化） | 幅1200px以下 WebP（縦長は例: 1200×1600）。クロップなし・アスペクト比維持・拡大なし・メタデータ除去 | ❌ 独自拡張 |
| `fallback` | エラー時にダミー画像を200で返す（変換失敗時は元画像をそのまま200で返す） | variant に応じた画像 / 元画像 | ✅ |
| `debug=<key>` | 事前共有キー（`DEBUG_KEY` 環境変数）と値が一致した場合のみ有効。オリジンの Content-Type チェックをスキップし画像以外も通す。キャッシュは行わない。`Cache-Control: no-store` を返す | — | ❌ 独自拡張 |

縮小の基準は variant ごとに違う。`preview` は 200×200、`badge` は 96×96 の枠に収める（枠の短い辺に合わせて両方の寸法を決める）。
`static` は長辺 2048px に収める（`emoji` / `avatar` と併用したときは高さ 128 / 320 が優先）。Misskey は `static.webp` をリモートファイルのサムネイル URL として使い、ノート欄の幅は約 740 CSS px（2 倍画面で約 1480px）なので、2048px あれば表示に使える画素を落とさずに済む。原寸のまま配信すると 4000×800 の写真が約 850KiB になり、タイムラインの読み込みが遅れて blurhash の仮画像が長く残る。
`emoji` と `avatar` は **高さだけ** を 128px / 320px にそろえ、幅はアスペクト比に任せる。Misskey の media-proxy（`sharp().resize({ height: 128 })`）と media-proxy-rs（`(16383, 128)`）がこの基準で、横長の絵文字・アバターの幅を削らない。
四角い枠に収める基準にすると、4000×800 の横長画像が 128×25 まで縮み、クライアントが 128px より広く描いたときにぼやける（Misskey は同じ画像を 640×128 で返す）。
どの variant も元画像が基準より小さければ拡大しない（`emoji` は高さ128px以下、`avatar` は高さ320px以下ならそのまま WebP 化する）。

レスポンスヘッダー:

| ヘッダ | 値 | 備考 |
|---|---|---|
| `Cache-Control` | エラー内容による（下記参照） | オリジンの値は無視。 |
| `Access-Control-Allow-Origin` | `*` | 固定 |
| `Content-Security-Policy` | `default-src 'none'; img-src 'self'; media-src 'self'; style-src 'unsafe-inline'` | 固定 |
| `Content-Type` | 変換後の実際のMIMEタイプ | オリジンの値を上書き |
| `Content-Disposition` | `inline; filename=...` | 元ファイル名ベース、拡張子は変換後に合わせる |
| `Last-Modified` | 変換処理を行った時刻 | 変換済みファイルの生成時刻。変換なし（rawアクセス）のみフェッチ時刻とする。いかなる場合もオリジンの値は使わない。 |
| `ETag` | `W/"<unix>-<size>"` | 弱いETag。mtime（Unix秒）とボディサイズの組み合わせ。L1 HIT・Origin fetch を問わず常に返す。 |
| `If-Modified-Since`（リクエスト） | — | L1 HIT 時のみ評価。`Last-Modified <= If-Modified-Since` なら 304 Not Modified（ボディなし）を返す。L1 MISS・Origin fetch 時は無視して常に 200 を返す。 |
| `If-None-Match`（リクエスト） | — | L1 HIT 時のみ評価。送られた ETag が一致すれば 304 Not Modified を返す。L1 MISS・Origin fetch 時は無視して常に 200 を返す。`If-None-Match` が存在する場合は `If-Modified-Since` を無視する（RFC 9110 §13.1.3）。 |
| `Age` | 削除 | オリジンの Age はプロキシ再配信時点で意味をなさない |
| `Set-Cookie` / `Server` / `X-Powered-By` / `HSTS` 等 | 削除 | オリジンのセキュリティポリシー・情報を引き継がない |
| `Nmd-Cache` | キャッシュヒット有無、エラー内容による（下記参照） | デバッグ用。常に出力。キャッシュ状況の確認用 |
| `Nmd-Cache-Key` | `<SHA256>, v=<variant>, c=<y\|n>` | デバッグ用。常に出力。purge CLI との連携用。`c=y` はキャッシュ可能、`c=n` は不可 |
| `Nmd-Info` | `NextMediaDelivery/<version>, <instance>` | デバッグ用。常に出力。バージョンとインスタンス識別子（`NMD_INSTANCE_ID` 環境変数。未設定時は `unknown`） |
| `Nmd-Original` | `s=<size>, f=<MIME>` | オリジンフェッチかつ変換が発生した場合のみ出力。変換前のオリジン画像サイズ（バイト）とMIMEタイプ。オリジンが `binary/octet-stream` 等を返した場合はマジックナンバーからの判定結果 |
| `Server-Timing` | `nmdFetch;dur=143.25, nmdConvert;dur=0.48` | デバッグ用。フェッチ時間・変換時間（ms。マイクロ秒の精度の小数で、末尾の0は省く）。L1ヒット時は両方0。フェッチ・変換したときは1ms未満でも0にならない（`0` は「していない」の意味だけに使う） |
| `Timing-Allow-Origin` | `*` | デバッグ用。クロスオリジンでも Server-Timing を参照可能にする |

レスポンスステータスコード、`Nmd-Cache`、`Cache-Control` の値:

| L1 Cache | L2 Cache | Originへ送信 | Origin 応答 | その他・説明 | Nmd-Cache | Response | Cache-Control |
|---|---|---|---|---|---|---|---|
| Y | - | N | - | L1ディスクキャッシュヒット | `L1=HIT` | 200 | `max-age=31536000, immutable` |
| Y | - | N | - | L1ヒット + If-Modified-Since 一致（未変更） | `L1=HIT` | 304 | `max-age=31536000, immutable` |
| Y | - | N | - | L1ヒット + If-None-Match 一致（未変更） | `L1=HIT` | 304 | `max-age=31536000, immutable` |
| N | Y | N | - | L2オブジェクトストレージヒット | `L1=MISS, L2=HIT` | 200 | `max-age=31536000, immutable` |
| N | N | Y | 200 | オリジンで解決 | `L1=MISS, L2=MISS, ORI=200` | 200 | `max-age=31536000, immutable` |
| N | N | Y | 200 | オリジン取得成功だが画像以外の応答（Content-Type・実バイトの両方がメディアでない） | `L1=MISS, L2=MISS, ORI=200, L1=DENY/BAD_CONTENT` | 422 | `max-age=86400` |
| N | N | Y | 410 |（fallbackなし）410 Gone | `L1=MISS, L2=MISS, ORI=ERR` | 410 | `max-age=31536000, immutable` |
| N | N | Y | 4xx (410・429以外) |（fallbackなし）オリジンエラー | `L1=MISS, L2=MISS, ORI=ERR` | オリジンの値を引き継ぐ | `max-age=1800` |
| N | N | Y | 429 |（fallbackなし）オリジンのレート制限（フォークで追加。[429 の扱い](#429-の扱いフォークで追加)） | `L1=MISS, L2=MISS, ORI=ERR` | 429（`Retry-After` 付き） | `max-age=<429 の保持時間>` |
| N | N | Y | - | オリジン応答が MAX_FILE_SIZE 超過 | `L1=MISS, L2=MISS, ORI=200` | 413 | `max-age=86400` |
| N | N | Y | 200 / 206 | variant なしの video/* ・ audio/* をストリーム（フォークで追加。[動画・音声のストリーム](#動画音声のストリームフォークで追加)） | `L1=MISS, L2=MISS, ORI=200, STREAM`（206 のときは `ORI=206`） | オリジンの値（200 / 206） | `max-age=31536000, immutable` |
| N | N | Y | 416 | ストリームで Range がファイルの範囲外（フォークで追加） | `L1=MISS, L2=MISS, ORI=416` | 416 | `no-store` |
| N | N | Y | - | ストリームでファイルの大きさ（ヘッダで分かるとき）が STREAM_MAX_FILE_SIZE 超過（フォークで追加。大きさが分からないときは、超えた時点で接続を切る） | `L1=MISS, L2=MISS, ORI=200` | 413 | `CACHE_CONTROL_4XXERROR` |
| N | N | Y | timeout | （fallbackなし）タイムアウト・ネットワークエラー | `L1=MISS, L2=MISS, ORI=TIMEOUT` | 502 | `max-age=120, must-revalidate` |
| N | N | Y | 5xx | （fallbackなし）オリジンエラー | `L1=MISS, L2=MISS, ORI=ERR` | 502 | `max-age=120, must-revalidate` |
| N | N | Y | timeout | （fallbackあり）オリジンエラー | `L1=MISS, L2=MISS, ORI=TIMEOUT, L1=FALLBACK`| 200 | `max-age=120, must-revalidate`（フォークで変更。`CACHE_CONTROL_5XXERROR`） |
| N | N | Y | 4xx (429以外) | （fallbackあり）オリジンエラー | `L1=MISS, L2=MISS, ORI=ERR, L1=FALLBACK` | 200 | `max-age=86400`（`CACHE_CONTROL_FAILOVER`） |
| N | N | Y | 429 | （fallbackあり）オリジンエラー | `L1=MISS, L2=MISS, ORI=ERR, L1=FALLBACK` | 200 | `max-age=<429 の保持時間>`（フォークで追加） |
| N | N | Y | 5xx | （fallbackあり）オリジンエラー | `L1=MISS, L2=MISS, ORI=ERR, L1=FALLBACK` | 200 | `max-age=120, must-revalidate`（フォークで変更。`CACHE_CONTROL_5XXERROR`） |
| N | N | Y | 200 | （fallbackなし）変換失敗（デコード不可等） | `L1=MISS, L2=MISS, ORI=200, ORI=ERR` | 502 | `max-age=120, must-revalidate` |
| N | N | Y | 200 | （fallbackあり）変換失敗時は元画像をそのまま返す | `L1=MISS, L2=MISS, ORI=200, L1=FALLBACK` | 200 | `max-age=86400` |
| Y (Negative/410) | - | N | - | L1 Negativeヒット（410） | `L1=HIT/NEGATIVE4XX` | 410 | `max-age=31536000, immutable` |
| Y (Negative/4xx) | - | N | - | L1 Negativeヒット（4xx、410・429以外） | `L1=HIT/NEGATIVE4XX` | オリジンの値を引き継ぐ | `max-age=1800` |
| Y (Negative/429) | - | N | - | L1 Negativeヒット（429、フォークで追加） | `L1=HIT/NEGATIVE4XX` | 429（`Retry-After` 付き） | `max-age=<エントリの残り時間>` |
| N | N | N | - | （fallbackなし）ホストが 429 の窓の中（フォークで追加） | `L1=MISS, L2=MISS, L1=DENY/RATELIMIT` | 429（`Retry-After` 付き） | `max-age=<窓の残り時間>` |
| N | N | N | - | （fallbackあり）ホストが 429 の窓の中（フォークで追加） | `L1=MISS, L2=MISS, L1=DENY/RATELIMIT, L1=FALLBACK` | 200 | `max-age=<窓の残り時間>` |
| Y (Negative/5xx) | - | N | - | L1 Negativeヒット（5xx） | `L1=HIT/NEGATIVE5XX` | 502 | `max-age=120, must-revalidate` |
| - | - | N | - | リクエストをブロック（IPブロック・スキームNG・CDN-Loop等） | `L1=DENY/BAD_REQ` | 403 (CDN-Loopのみ508) | `max-age=86400` |
| - | - | N | - | ブラックリストによるリクエストブロック | `L1=DENY/BAD_DOMAIN` | 403 | `max-age=86400` |
| - | - | N | - | Circuit Breaker によるドメインを遮断 | `L1=DENY/WAIT` | 503（`Retry-After` 付き） | `max-age=<OPEN の残り時間>`（フォークで変更。本家は `max-age=1800` 固定） |
| - | - | N | - | （fallbackあり）Circuit Breaker によるドメインを遮断（フォークで追加） | `L1=DENY/WAIT, L1=FALLBACK` | 200 | `max-age=<OPEN の残り時間>` |

`Nmd-Cache` は 経路を `L1=結果, L2=結果, ORI` の形式で表すデバック用。L2無効時（`S3_ENABLED=false`）は L2 を省略。

L2省略例：
```
L1=MISS, ORI
L1=MISS, ORI, L1=FALLBACK
```

`Cache-Control` は、オリジンからの応答に依らず、一律で長いTTL＋immutableで設定する。ただしCDNをフロントに置いた場合も考慮するため、エラー系応答は短いTTL＋immutableなしで返す。表のmax-ageの値はデフォルト値で、実際には環境変数で設定変更可能とする。

### 429 の扱い（フォークで追加）

オリジンが 429 Too Many Requests を返したときは、ほかの 4xx と分けて、ホストごとの短い時間だけ覚える。
覚える時間（以下「429 の保持時間」）は、次のすべてに同じ値を使う。

- エラーの応答（429）の `Cache-Control: max-age` と `Retry-After`。CDN のエッジとブラウザーにも同じ時間しか残らない
- Negative Cache の保持時間（`NEGATIVE_CACHE_TTL_40X` は使わない）。2 回目以降は残り時間を max-age にする
- `fallback` のダミー画像の `Cache-Control: max-age`

さらに、ホストごとの窓を開く（`RATELIMIT_HOST_BACKOFF`、既定で有効）。
あるホストが最初に 429 を返してから 429 の保持時間がたつまで、そのホストにはリクエストを 1 件も送らない。
その間に L1・L2 に無い URL を求められたら、オリジンに送らずにすぐに 429（`fallback` があればダミー画像の 200）を返し、`max-age` と `Retry-After` は窓の残り時間にする。
CDN のエッジとブラウザーは、窓が終わった時点で取り直す。
L1・L2 にある URL はふつうに返す。
窓は、すでに送っていたリクエストが窓の中で 429 を返しても延びない（最初の 429 から数える）。
ホストは、要求された URL のホストと、リダイレクトの後で 429 を返したホストの両方を止める。
窓は Pod ごとに持つ（Pod の間では共有しない）。

429 は Circuit Breaker の失敗に数えない（Circuit Breaker の遮断とは別の仕組み）。

429 の保持時間の決め方。

1. ホストの設定値を決める。`RATELIMIT_RETRY_HOSTS` に当てはまるルールがあればその値、無ければ `RATELIMIT_RETRY_DEFAULT`（既定 `60s`）。
   ホストは、リダイレクトの後で 429 を返したホストを先に見て、ルールが無ければ要求された URL のホストを見る。
2. オリジンが `Retry-After`（秒数か HTTP の日時）を返していれば、それと設定値の短いほう。無ければ設定値。設定値は上限と既定を兼ねる。
3. 1 秒より短ければ 1 秒にする。

`RATELIMIT_RETRY_HOSTS` は `ホスト=時間` をカンマで区切って並べる。時間は Go の書き方（`60s`・`2m`）か秒数（`60`）。

- `example.com` は example.com とそのサブドメインに当たる（ブラックリストと同じ）
- `*.example.com` はサブドメインだけに当たる
- 1 つのホストに複数のルールが当たるときは、長い（細かい）ほうを使う
- 大文字小文字と末尾のドットは無視する。書き方が誤っていれば起動しない

```
RATELIMIT_RETRY_DEFAULT=120s
RATELIMIT_RETRY_HOSTS=misskey.io=60s,misskeyusercontent.com=60s
```

### 自分たちのプロキシを指す URL（フォークで追加）

Misskey は、リモートのアバターなどの URL を、自分の `/proxy/` を通した形（`https://<テナント>/proxy/avatar.webp?url=<元画像>&avatar=1`）で保存していることがある。
クライアントは別の形（静止画など）が要るとき、それをもう一度包んで `?url=<その URL>&static=1` のように求める。
テナントの `/proxy/` はこのプロキシへリダイレクトするので、そのまま取りに行くと自分自身を取ることになり、拒否される（403）。

そこで、`?url=` が次のどれかを指しているときは、中の `url` を取り出し、各段の variant のフラグ（`emoji`・`avatar`・`preview`・`badge`・`static`・`ogp`）を合わせて、元画像を直接取る。

- `CDN_NAME` のホスト（このプロキシ自身）。パスは問わない
- `UNWRAP_PROXY_HOSTS` のホストの `/proxy/` の下。ホストはサブドメインにも当たる（`fd-sns.com` なら `pokeski.fd-sns.com` も）

入れ子は `UNWRAP_MAX_DEPTH`（既定 5）段まで外す。超えたら 403（`L1=DENY/BAD_REQ`）。
外した結果のキャッシュキーは、元画像を同じ variant で直接求めたときと同じになる（例：外側の `static=1` と内側の `avatar=1` で `avatar-static`）。

同じことは、`?url=` ではなく **オリジンからのリダイレクト**でも起きる（フォークで追加）。
テナントの `/avatar/@user@host` は、その利用者のアバターを共有プロキシ（またはテナントの `/proxy/`）へ 302 で送る。
リダイレクトをそのままたどると、共有プロキシ自身（ブラックリスト入り）に当たって 403 になっていた。

そこで、リダイレクト先が自分たちのプロキシ（`CDN_NAME` のホスト、または `UNWRAP_PROXY_HOSTS` の `/proxy/`）で `url` を持つときは、リダイレクトをたどらずに中の `url` とフラグを取り出し、元画像を直接取る。
段数は `UNWRAP_MAX_DEPTH` で区切り、超えたら 403（`L1=DENY/BAD_REQ`）。
リダイレクト先のホストがブラックリストにあっても、この判定が先に効く（プロキシへ戻るリダイレクトは「ループを外す対象」で、取得禁止のオリジンではない）。
取り出した URL は、ほかのリクエストと同じくブラックリストと SSRF の検査（接続先 IP）を通る。

### 動画・音声のストリーム（フォークで追加）

Misskey は、リモートのドライブのファイルを動画も含めて `/proxy/image.webp?url=<元の URL>`（variant なし）で配る。
これまではオリジンの本文を全部メモリに読んでから返していたので、`MAX_FILE_SIZE` を超える動画は 413 で再生できなかった。
それ以下でも、全部を取り終えるまで再生が始まらず、シーク（Range）もできなかった。

variant なしのリクエストで、オリジンの応答が video/* ・ audio/* のときは、メモリにためずに受け取ったそばからクライアントへ流す。

- 判定は応答のヘッダの時点で行う。`Content-Type` が video/* ・ audio/* ならそれを使う。image/* なら従来どおり。`binary/octet-stream` などのあいまいな型なら、本文の先頭のバイトを読み進めずに覗いて判定する（[レスポンス Content-Type チェック](#レスポンス-content-type-チェック)と同じ判定に、QuickTime の `.mov` を足したもの）
- クライアントの `Range` と `If-Range` をオリジンへ送り、オリジンの 200 / 206 と `Content-Range`・`Accept-Ranges`・`ETag`・`Last-Modified` を返す。オリジンが Range を無視して 200 を返したら、そのまま 200 で全体を返す。HEAD にも同じヘッダを返す
- クライアントがオリジンと直接やりとりすることはない。オリジンへのリクエストは画像と同じ fetcher から出る（SSRF の検査、ブラックリスト、リダイレクトの規則、`CDN-Loop`、User-Agent）
- L1・L2 には入れず、singleflight も使わない。リクエストごとにオリジンへのリクエストを 1 つ持ち、64 KiB のバッファで写すので、メモリはファイルの大きさで増えない
- `Cache-Control` は成功時と同じ（`CACHE_CONTROL_SUCCESS`）。206 にも同じ値を付ける。`Nmd-Cache-Key` は `c=n`
- 上限は `STREAM_MAX_FILE_SIZE`（既定 4GiB）。ファイル全体の大きさ（200 の `Content-Length`、206 の `Content-Range` の全体長）が超えていれば 413。大きさが分からないときは、上限を超えた時点で接続を切る。`0` でストリームを止め、従来どおり `MAX_FILE_SIZE` で読む
- 流すと決まるまで（ヘッダと、判定に使う先頭のバイトまで）は、従来どおり `REQUEST_TIMEOUT` と `FETCH_TIMEOUT` の内に収める。流し始めたら応答全体の時間の上限は付けない（長い動画は見終わるまで続く）。本文の 1 回ごとの読み込みは `FETCH_TIMEOUT` まで、クライアントへの 1 回ごとの書き込みは `WRITE_TIMEOUT` まで待つ。クライアントが切断したら、オリジンへのリクエストも止める
- シャットダウンが始まったら、流している途中の応答はすぐに打ち切る（接続を切る）。長い動画がシャットダウンの猶予（30 秒）を使い切らないように
- オリジンのエラー（4xx・5xx・429・ネットワークエラー）は画像と同じに扱う（Negative Cache・Circuit Breaker・429 の窓・fallback）。Circuit Breaker の成功は本文を最後まで受け取ったとき（HEAD はヘッダのとき）に数え、本文の途中でオリジンが止まった・切れたときは失敗に数える（クライアントの切断・シャットダウン・上限超過は数えない）。途中でオリジンが切れたら、クライアントへの接続も切る（途中で終わった本文を、正常に終わったように見せない）
- 416（Range が範囲外）は、メディアと分かっているファイルならその Range だけの話なので、Negative Cache に入れず `no-store` で返す。まだメディアと分かっていない URL（画像かもしれない）の 416 は返さず、Range なしの従来の経路で取り直す
- 複数の範囲の Range にオリジンが `multipart/byteranges` で答えたら、その `Content-Type`（境界の文字列を含む）のまま返す

流れは次のとおり。

```mermaid
flowchart TD
  A[variant なしのリクエスト] --> B{Range あり?}
  B -- あり --> C[Range を付けてオリジンへ]
  C --> D{video/* ・ audio/*?}
  D -- はい --> S[そのまま流す 200 / 206]
  D -- いいえ --> E
  B -- なし --> E[singleflight でオリジンへ]
  E --> F{ヘッダと先頭のバイトが video/* ・ audio/*?}
  F -- いいえ --> G[従来どおり読んで返す・キャッシュする]
  F -- はい --> H[読まずに閉じる]
  H --> C2[リクエストごとに Range を付けてオリジンへ]
  C2 --> S
```

Range の無いリクエストでは、判定のためにオリジンへのリクエストが 1 つ増える（ヘッダと先頭の 512 バイトまでで閉じる）。
ブラウザーは動画の再生の最初から `Range: bytes=0-` を送るので、ほとんどは Range ありの経路を通る。

`static=1` などの variant 付きのリクエスト（動画のサムネイルなど）は、従来どおり読んで変換する（`MAX_FILE_SIZE` を超えれば 413）。
ストリームの導入より前に L1 に入った動画は、L1 から 200 で返る（Range は効かない）。

### fallback 画像

`fallback` 指定時、オリジンエラー（404・タイムアウト等）の場合にダミー画像を200で返す。
variant ごとに返す画像を環境変数で上書き可能（未設定時はデフォルト）。

| variant | デフォルト | 環境変数 |
|---|---|---|
| `avatar=1` | 人型シルエット画像 | `FALLBACK_AVATAR` |
| `emoji=1` | カラーバー画像 | `FALLBACK_EMOJI` |
| `badge=1` | カラーバー画像（PNG） | `FALLBACK_BADGE` |
| その他 | カラーバー画像 | `FALLBACK_DEFAULT` |

環境変数にはファイルパスまたは base64 エンコード済み画像データを指定する。

`ogp=1` は fallback 用画像を持たず「その他」（`FALLBACK_DEFAULT`）を使う。ただし OG カード用途では変換失敗時にダミー画像より元画像の方が有用なため、`fallback` 指定時の変換失敗は元画像をそのまま返す（上記仕様表参照）。

### アニメーション画像の扱い

libvips（bimg 経由）はアニメーションの2フレーム目以降をデコードできない。bimg は各ローダに `n=-1` を渡さないため常に先頭フレームだけを読み、さらに `pngload` にはページ指定プロパティ自体が存在しないため **APNG は出力フォーマットに関係なくアニメーションを復元できない**。そのまま変換すると、アニメーション付きのカスタム絵文字やアバターが黙って静止画になる。

そこで **`emoji=1` / `avatar=1` は、入力がアニメーション画像（APNG / アニメーションGIF / アニメーションWebP）の場合は変換せず原本をそのまま返す**（Misskey の media-proxy と同じ挙動）。

| 条件 | 挙動 |
|---|---|
| `emoji=1` / `avatar=1` + アニメーション入力 | 原本をそのまま返す。`Content-Type` は入力のMIMEタイプ（`image/png` / `image/gif` / `image/webp`）。縮小もフォーマット変換もしない（`.avif` 指定時も原本を返す） |
| `emoji=1` / `avatar=1` + `static=1` | 従来通り縮小＋WebP／AVIF 変換（静止画） |
| `emoji=1` / `avatar=1` + アニメーション入力が `CONVERT_ANIM_MAX_SIZE` 超 | 原本を返さず従来通り変換（静止画）。巨大なGIFをアバターとして再配信しないための上限 |
| `preview=1` / `badge=1` / `static=1` / `ogp=1` | 常に静止画（先頭フレーム） |
| 変換なし（rawアクセス） | 従来通り原本をそのまま返す（アニメーション維持） |

アニメーション判定はコンテナのバイト列のみで行う（APNG は `acTL` チャンク、GIF は画像記述子が2個以上、WebP は `ANIM` チャンク）。デコードは行わないため追加コストはほぼない。

`emoji=1` と `emoji=1&static=1` は同じ URL でも異なるバイト列を返すため、キャッシュキーの variant は `emoji` / `emoji-static`（avatar も同様）に分かれる。

### OGカード用プリセット（`ogp=1`）

X（Twitter）は OG カード画像に AVIF 非対応（JPG / PNG / WebP / GIF のみ）。SHAMEZO のように AVIF で生成された画像を `og:image` / `twitter:image` に渡してもカードが表示されないため、`ogp=1` を付けてこのプロキシ経由で WebP 化する。

- 出力は常に WebP（`Content-Type: image/webp`）。`.avif` 拡張子を指定しても WebP になる。
- 幅の上限は 1200px。縦長画像は幅1200pxに合わせて縮小され、高さはそれに応じる（例: 3:4 なら 1200×1600）。極端な縦長でも X の上限に収めるため高さは 4096px を上限とする。
- アスペクト比維持・クロップなし。元画像が上限より小さい場合は拡大せず WebP 化のみ行う。
- EXIF 等のメタデータは除去する。
- 品質は `CONVERT_WEBP_QUALITY`（デフォルト 80）を使用。幅1200px WebP は X の 5MB 上限に十分収まる。

利用側（SHAMEZO）は数値を持たず、元画像URLを URL エンコードして `ogp=1` を付けるだけでよい:

```
/proxy/image.webp?url=<encodeURIComponent(元画像URL)>&ogp=1&fallback
```

Misskey への設定: `default.yml` に `mediaProxy: https://your-proxy.example.com` を追記するだけ。

## アーキテクチャ

Client→L1 Cache→L2 Cache→Origin 構成とする。L1・L2ともにlast-accessed TTLを採用する。L1はほぼ厳密なlast-accessed TTLとするが、並列実行などの場合にキャッシュは共有されない。また永続化せず、ディスク容量が増えてきたら直ぐにキャッシュを消すものとする。L2は疑似last-accessed TTLを採用し、90日など長いTTLを実現するようにする。

```
リクエスト
    ↓
[1] L1: ディスクキャッシュ（emptyDir）
    ヒット → （同期）レスポンス
    ミス   ↓
[2] L2: オブジェクトストレージ（S3互換）※ S3_ENABLED=true の場合のみ
    ヒット → （同期）レスポンス
            + （非同期）L1 に書き込み
    ミス   ↓
[3] オリジンフェッチ
         → （同期）レスポンス
           + （非同期）L1 に書き込み
           + （非同期）L2 に書き込み（S3_ENABLED=true の場合のみ）
```

### リクエスト処理パイプライン（handler 内の処理順序）

```
GET /proxy/{filename}?url=...&avatar=1
        │
        ▼
[middleware] REQUEST_TIMEOUT でコンテキストをラップ
[middleware] CDN-Loop ヘッダ検出（RFC 8586）→ ループなら 508
[middleware] panic recovery → 500
        │
        ▼
[handler/proxy.go]
  1.  クエリパース   → Variant（emoji/avatar/preview/badge/static/ogp/raw）+ wantFallback + debug + noAnim フラグ
      ファイル名拡張子パース → OutputFormat（.avif → AVIF、それ以外 → WebP）
      AVIF非対応 variant（badge/static/raw）の場合は WebP にフォールバック
      noAnim は `static` パラメータの有無。emoji/avatar と併用された場合に
      アニメーション原本パススルーを抑止する
  2.  スキーム検証   → http/https 以外は即 403
  3.  キャッシュキー → SHA256(url + "|" + variant + "|" + format)
      variant は emoji/avatar + noAnim の場合のみ emoji-static/avatar-static
  4.  NegativeCache  → HIT: Nmd-Cache="L1=HIT/NEGATIVE4XX|5XX"、404/503 を返す
  6.  CircuitBreaker → DENY: Nmd-Cache="L1=DENY/WAIT"、503 を返す
  7.  Blacklist      → DENY: Nmd-Cache="L1=DENY/BAD_DOMAIN"、403 を返す
                           ドメインと IP 直指定だけを見る（DNS 解決はしない。L1 HIT も毎回ここを通るため）
                           （リダイレクト先・接続先 IP は 10. のフェッチ中に検査し、同じ 403 を返す）
  8.  L1 lookup      → HIT: Nmd-Cache="L1=HIT"、AccessTracker 更新（非同期）
                           If-None-Match 一致 または If-Modified-Since >= Last-Modified → 304 Not Modified
                           （両ヘッダが同時に存在する場合は If-None-Match が優先）
                           それ以外 → 200 レスポンス
  9.  L2 lookup      → HIT: Nmd-Cache="L1=MISS, L2=HIT"
                           L1 書き込み（非同期）、AccessTracker 更新（非同期）、レスポンス
  9.7 ストリーム     → variant なしで Range 付きのリクエストは、Range を付けてオリジンへ送り、video/* ・ audio/* ならそのまま流す
                       （フォークで追加。それ以外なら 10. へ進む。10. で video/* ・ audio/* と分かったときも、ここと同じく流す）
 10.  singleflight   → 同一キーへの並列リクエストをまとめ、フェッチ・変換を 1 回だけ実行
       a. SSRF guard: TCP 接続の直前に、接続先 IP がプライベート/予約済みでないか検証（dialer の Control）
       b. fetcher.Fetch() → 取得失敗（40x/5xx）の場合:
              NegativeCache.Set + CircuitBreaker.RecordFailure
              wantFallback=true → fallback 画像で 200 返却
              wantFallback=false → 404/502 返却
       c. CircuitBreaker.RecordSuccess
       d. Content-Type チェック（`?debug` フラグなしの場合のみ）
              Content-Type が image/* / video/* / audio/* 以外の場合はレスポンスボディの
                  マジックバイトを判定し、メディアであればその判定結果を Content-Type として採用する
              判定結果もメディアでない → Nmd-Cache="...DENY/BAD_CONTENT"、422 を返す
              キャッシュは行わない（オリジンのエラーではなくプロキシ側の判断のため Negative Cache にも記録しない）
       e. converter.Convert() → variant に応じた WebP/PNG 変換（セマフォで同時実行数制限）
              emoji/avatar かつアニメーション入力（noAnim なし・サイズ上限内）の場合は
                  変換せず原本をそのまま返す
              変換失敗（デコード不可等）の場合:
                  wantFallback=true → 元画像をそのまま 200 で返却（キャッシュしない）
                  wantFallback=false → 502 返却
       f. L1 書き込み（非同期）、L2 書き込み（非同期・fire-and-forget）、AccessTracker 更新（非同期）
          共有のフェッチの中で 1 回だけ行う（待っていたリクエストが全員去っていても書く）
       g. singleflight 共有値: {data, contentType, fetchDur, convertDur}
          → 待機していた全リクエストが同じ値を受け取り、それぞれ独立してレスポンスを書く
       フェッチ・変換（a〜f）はリクエストから切り離したコンテキスト（上限 REQUEST_TIMEOUT）で動く
       （クライアントの切断・タイムアウトは、そのリクエストが待つのをやめるだけ。
         共有のフェッチは止めず、CircuitBreaker の失敗にも数えない）
 11.  response.Write() → Nmd-Cache・Server-Timing・Cache-Control・CSP 等の固定ヘッダを一括セット
                         Age/Set-Cookie/Server/X-Powered-By/HSTS 等を削除
 12.  ボディ書き込み
```


### リダイレクト追従

オリジンが 301/302 を返した場合、リダイレクト先を自動的に追いかける。ただし無限ループ防止のため最大 `FETCH_MAX_REDIRECTS` 回までとする。

## キャッシュ設計（正常系）

### L1: ディスクキャッシュ

- `CACHE_DIR` 環境変数で指定されたパスにファイルを置く
- k8s では emptyDir をマウント（Pod 再起動で消えるが意図どおりOK）
- アプリ内の cleanup goroutine が定期的に容量チェック
  - `CACHE_MAX_BYTES` 超過時、最終アクセス時刻が古いものから削除（LRU）
    - 最終アクセス時刻は AccessTracker（L1・L2 ヒット時とオリジンフェッチ成功時に更新）。記録が無いキー（Pod 再起動後など）はファイルの書き込み時刻（mtime）を使う
  - `CACHE_TARGET_BYTES` まで削除してバタつきを防止する

### L2: オブジェクトストレージ（S3互換）

- `S3_ENABLED=true` の場合のみ利用する（L1のみ運用も可とする）
- S3 互換であれば移植可能（`S3_ENDPOINT` 環境変数で切り替え）
- Lifecycle Rule でオブジェクトを自動削除（`S3_LIFECYCLE_DAYS` に合わせてバケット側の事前設定を想定）
- L2 への書き込みは必ず非同期とし、gorouting で実行。レスポンスタイムに影響しないようにする（fire-and-forget）

### L2: 共有ファイルシステム（フォークで追加、`L2_BACKEND=fs`）

S3 の代わりに、すべての Pod がマウントする共有のディレクトリ（NFS の ReadWriteMany のボリュームなど）を L2 にする。
S3 の L2 と同じ口（`internal/cache/l2` の `Store`）で、`L2_BACKEND=fs` と `L2_FS_DIR` で選ぶ。
L1 と L2 に無いときだけオリジンへ取りに行き、成功した応答だけを L2 に置く（エラー・fallback のダミー画像・変換できなかった元画像は置かない）。

- 1 つのキーは 1 つのファイル（先頭の 1 行に形式と保存した時刻、その後に本文）。置き場所はキーの先頭 2 文字・次の 2 文字の 2 段のディレクトリ。
- 書き込みは一時ファイル → rename なので、2 つの Pod が同じキーを同時に書いても、壊れたファイルは見えない。
- 読んだとき、ファイルの更新時刻が `L2_FS_TOUCH_AFTER`（既定 24 時間）より古ければ新しくする（毎回は書かない）。更新時刻が「最後に使われた時刻」になる。
- 掃除（`L2_FS_CLEAN_INTERVAL` ごと、既定 1 時間）：更新時刻が `L2_FS_TTL`（既定 90 日）より古いものを消し、合計が `L2_FS_MAX_BYTES` を超えていれば古い順に `L2_FS_TARGET_BYTES`（既定は上限の 9 割）まで消す。1 時間より古い一時ファイルも消す。ロックファイル（`.cleanup.lock`）で、同時に掃除するのは 1 つの Pod だけにする（3 周期より古いロックは、止まった Pod のものとして取り直す）。両方が掃除しても壊れない。
- NAS が遅い・止まっているとき：NFS の hard マウントでは、ファイル操作が戻らないことがある。読み書きはそれぞれ別のゴルーチンで行い、`L2_FS_READ_TIMEOUT`（既定 2 秒）・`L2_FS_WRITE_TIMEOUT`（既定 10 秒）を過ぎたら待つのをやめる（読み込みは L2 に無いものとしてオリジンへ、書き込みは捨てる）。同時に L2 を触る数は `L2_FS_MAX_INFLIGHT`（既定 16）までで、すべてが戻らない操作でふさがっているときは L2 を飛ばす。戻らない操作のゴルーチンはその数までしか溜まらない。時間切れ・飛ばした数・失敗は、30 秒に 1 回まで WARN のログに出す。
- `L2_FS_MAX_OBJECT_BYTES`（既定 32MiB）より大きいもの（動画など）は置かない。

### L2 オブジェクトの延命（擬似 last-accessed TTL）

厳密でない「最終アクセスから N 日」を以下で実現する:

- インメモリに `key → 最終アクセス時刻` マップを保持（画像データは持たない。軽量）
- アクセス時にマップを更新（syscall なし）
- L1 ヒット時、L2 アップロードから `S3_RENEW_AFTER_DAYS` 以上経過していたら非同期で L2 を再 PUT（Lifecycle をリセット）
- L1 から追い出された（= しばらくアクセスなし）エントリは延命されず、L2 も `S3_LIFECYCLE_DAYS` 日で自然消滅

**制約**: `S3_RENEW_AFTER_DAYS` < `S3_LIFECYCLE_DAYS` となるよう設定すること（デフォルト: 28 < 42）。

Pod 再起動でマップは消えるが許容範囲（再起動後もアクセスが続けば次の更新タイミングで延命される）。

### キャッシュキー

URL・variant・出力フォーマットの組み合わせで SHA-256 を取る。

```
key = SHA256(url + "|" + "avatar"       + "|" + "webp")  // avatar WebP 用
key = SHA256(url + "|" + "avatar"       + "|" + "avif")  // avatar AVIF 用
key = SHA256(url + "|" + "emoji"        + "|" + "webp")  // emoji 用
key = SHA256(url + "|" + "emoji-static" + "|" + "webp")  // emoji + static=1 用
key = SHA256(url + "|" + "raw"          + "|" + "webp")  // 無変換
```

同じ URL・variant でもフォーマットが異なれば別エントリとして保存される。

variant 文字列は `raw` / `emoji` / `avatar` / `preview` / `badge` / `static` / `ogp` に加え、`emoji-static` / `avatar-static` の9種類。`emoji` / `avatar` はアニメーション入力を原本のまま返すのに対し `emoji-static` / `avatar-static` は静止画を返すため、別エントリとして分離する必要がある（[アニメーション画像の扱い](#アニメーション画像の扱い)参照）。

### 同時リクエストの重複排除（singleflight）

同じキーに対して同時に複数リクエストが来た場合、オリジンフェッチ・変換処理を **1回だけ実行**して結果を全員に返す。
`golang.org/x/sync/singleflight` をそのまま使用。

```
t=0ms   リクエストA: L1ミス → オリジンフェッチ開始
t=10ms  リクエストB: 同じURL → Aの処理完了を待つ
t=20ms  リクエストC: 同じURL → Aの処理完了を待つ
t=200ms Aの処理完了 → A・B・C 全員に同じ結果を返す
        オリジンフェッチ1回・変換1回で済む
```

バズった投稿の画像など、キャッシュが温まる前に同時アクセスが集中するケースで特に効果がある。

共有のフェッチは、最初のリクエストのコンテキストではなく、リクエストから切り離したコンテキスト（上限 `REQUEST_TIMEOUT`、シャットダウンで取り消し）で動く。最初のリクエストのクライアントが切断しても、B・C は巻き添えで失敗せず、結果はキャッシュに書かれる。切断が「オリジンの失敗」として Circuit Breaker に数えられることもない（数えると、同じドメインへのリクエストを数回送ってすぐ切るだけで、そのドメインを遮断できてしまう）。

## キャッシュ設計（異常系）

### Negative Cache

オリジンが 40x/5xx を返した URL を記録し、TTL 内は L2 GET・オリジンフェッチをスキップして即エラーを返す。
主な目的は Mastodon アバター変更後の無効 URL など、恒久的に消失したリソースへの無駄なアクセスを削減すること。

| ステータス | TTL |
|---|---|
| 40x | 1800秒 |
| 5xx | 120秒 |

インメモリに保持（Pod 再起動で消えるが許容範囲）。

### Circuit Breaker

ドメインごとに連続失敗を追跡し、閾値を超えたら一定時間そのドメインへのリクエストを遮断する。
状態はインメモリで管理（Pod 再起動でリセット。許容範囲）。

```
CLOSED（正常）
    ↓ 連続失敗が CIRCUIT_BREAKER_THRESHOLD を超えた
OPEN（遮断中） → 即座に503を返す
    ↓ CIRCUIT_BREAKER_TIMEOUT 経過
HALF-OPEN（試行中） → リクエストを通す
    ↓ 成功              ↓ 失敗
CLOSED（復帰）      OPEN（再遮断）
```

Negative Cache との使い分け:

| | Negative Cache | Circuit Breaker |
|---|---|---|
| 対象 | 特定のURL | ドメイン全体 |
| トリガー | そのURLが40x/5xx | そのドメインへの連続失敗 |
| 用途 | 消えたコンテンツ | 落ちているサーバー |

## インメモリ状態の設計

### 状態一覧

全てのインメモリ状態はインターフェースで抽象化し、`STORE_BACKEND` 環境変数でインメモリ実装と Redis 実装を切り替え可能にする。Redis が落ちた場合はエラーを返す（フォールバックなし）。なお、Redis実装は初期は行わない。

#### AccessTracker（`map[string]time.Time`）

キャッシュキー → 最終アクセス時刻のマップ。

| 操作 | タイミング |
|---|---|
| 追加 / 更新 | L1・L2 ヒット時、オリジンフェッチ成功時 |
| 削除 | L1 cleanup goroutine がファイルを削除するとき同時に削除。定期 GC で孤立エントリ（ファイルが存在しないキー）を削除 |
| 参照 | L1 cleanup goroutine が、追い出す順（最終アクセスが古い順）を決めるとき |

Redis 実装: `SET key timestamp EX {S3_LIFECYCLE_DAYS in seconds}`。TTL を L2 Lifecycle に合わせることで GC が不要になる。

#### Negative Cache（`map[string]negativeEntry`）

```go
type negativeEntry struct {
    expireAt time.Time
    status   int  // 40x or 5xx
}
```

| 操作 | タイミング |
|---|---|
| 追加 | オリジンフェッチが 40x/5xx を返したとき |
| 削除 | 定期 GC で `expireAt` 超過エントリを削除 |

Redis 実装: `SET key status EX {TTL}`。Redis の TTL 自動削除により GC が不要になる。

#### Circuit Breaker（`map[string]circuitEntry`）

```go
type circuitEntry struct {
    state      string    // CLOSED / OPEN / HALF-OPEN
    failures   int
    lastFailed time.Time
    openUntil  time.Time
}
```

| 操作 | タイミング |
|---|---|
| 追加 | そのドメインへの初回失敗時 |
| 更新 | 失敗カウント増加・状態遷移時 |
| 削除（CLOSED復帰時） | HALF-OPEN で成功したとき即削除 |
| 削除（定期GC） | CLOSED 状態かつ `lastFailed` が一定期間以上前のエントリを削除 |

Redis 実装: エントリを JSON でシリアライズして保存。CLOSED 復帰時に DEL。定期 GC の代わりに TTL を設定して自動削除。

#### singleflight（`singleflight.Group`）

| 操作 | タイミング |
|---|---|
| 追加 | 同じキーへの2リクエスト目以降が来たとき |
| 削除 | 処理完了時に自動解放（ライブラリが管理） |

**singleflight のみ Redis 化しない。** 処理の合流はプロセス内で完結する必要があり、Redis を介すると複数 Pod 間でリクエストをブロックし合う複雑な実装になるため。複数 Pod 構成では各 Pod が独立して singleflight を持つ（同じ URL が複数 Pod に届いた場合、各 Pod で1回ずつフェッチが走る。許容範囲）。

---

### goroutine 一覧

インメモリ実装時のみ必要。Redis 実装時は TTL による自動削除で代替されるため、GC goroutine は不要になる（L1 cleanup は Redis 使用時も必要）。

| goroutine | 実行間隔 | 処理内容 | Redis時 |
|---|---|---|---|
| **L1 cleanup + AccessTracker GC** | 5分 | ディスク容量チェック・古いファイル削除・削除ファイルのTrackerエントリ削除・孤立エントリ削除 | L1 cleanup のみ実行（Tracker GC は不要） |
| **Negative Cache GC** | 5分 | `expireAt` 超過エントリを全走査して削除 | 不要 |
| **Circuit Breaker GC** | 10分 | CLOSED 状態かつ長期間アクセスのないエントリを削除 | 不要 |

L1 cleanup と Negative Cache GC は同じ間隔なので1つの goroutine にまとめてもよい。

---

### メモリ試算

| データ | 1エントリ | 最大エントリ数 | 最大サイズ |
|---|---|---|---|
| AccessTracker | ~56byte | ディスクキャッシュ数 ≈ 50,000 | ~2.7MB |
| Negative Cache | ~230byte | 実運用で数千 | ~数百KB |
| Circuit Breaker | ~100byte | 連合ドメイン数 ≈ 数千 | ~数百KB |
| singleflight | ~32byte | 同時リクエスト数のみ | 無視できる |

合計 **数MB程度**。libvips 変換バッファ（同時変換数 × 数十〜百MB）と比べると誤差レベル。

libvips は cgo 経由で C の malloc を使うため Go ヒープとは別領域。GoのマップがlibvipsにEvictされることはない。ただし Pod のメモリ上限は両方の合算なので、`CONVERT_CONCURRENCY` でピーク時の総使用量を抑える。

```yaml
# k8s resources の目安
resources:
  requests:
    memory: "256Mi"
  limits:
    memory: "1Gi"  # Goヒープ(数十MB) + libvipsバッファ(コア数×百MB) + 余裕
```

---

### AccessTracker インターフェース

アクセス時刻管理をインターフェースで抽象化し、起動時設定で切り替え可能にする。

```go
type AccessTracker interface {
    Set(key string, t time.Time) error
    Get(key string) (time.Time, bool)
    OldestFirst(limit int) ([]string, error)
}
```

| 実装 | 用途 |
|---|---|
| `MemoryTracker`（デフォルト） | 単一 Pod 構成。軽量でシンプル |
| `RedisTracker`（オプション） | 複数 Pod 構成時。アクセス記録を Pod 間で共有 |

`STORE_BACKEND=redis` 環境変数で切り替え（AccessTracker だけでなく Negative Cache・Circuit Breaker も同時に切り替わる）。Redis 使用時は AccessTracker の Set を非同期（fire-and-forget）にしてボトルネックを回避する。

## キャッシュと処理時間の計測（フォークで追加）

`METRICS_PORT=3002` を指定すると、`HOST` の指定アドレスで `GET /metrics` を Prometheus テキスト形式で返す（未設定・`0` は無効）。
認証はないため、公開用 Service や Ingress には追加せず、監視元だけが各 Pod のこのポートに接続できるようにする。
管理用の `/stats` や purge はこのポートでは使えない。

カウンターはプロセスの起動時に 0 に戻る。

| 指標 | 数えるもの |
|---|---|
| `nmd_cache_lookups_total{result="l1"}` | L1 ヒット（304 を含む） |
| `nmd_cache_lookups_total{result="l2"}` | L1 になく、L2 から本文を読み出せた回数 |
| `nmd_cache_lookups_total{result="miss"}` | L1 と有効な L2 のどちらからも取得できなかった回数（読み取りエラーを含む） |
| `nmd_cache_lookups_total{result="negative"}` | Negative Cache ヒット（fallback を返した場合も含む） |
| `nmd_l2_fs_timeouts_total` | `L2_BACKEND=fs` のときだけ出力する、L2 のファイル操作のタイムアウト数（書き込みなども含む） |

検索ごとに上の 4 種類の結果のどれかを 1 回数える。
デバッグで検索を省いた場合は数えず、リダイレクト先を再検索した場合は別に数える。
ミスは singleflight やストリーム配信の前に数えるため、オリジンへの送信数とは一致しない。
直近 5 分間のヒット率（Negative Cache を除く）は次の式で求められる。

```promql
sum(rate(nmd_cache_lookups_total{result=~"l1|l2"}[5m]))
/
sum(rate(nmd_cache_lookups_total{result=~"l1|l2|miss"}[5m]))
```

### 画像処理の所要時間

`nmd_stage_duration_seconds` は処理が終了するたびに所要秒数を記録するヒストグラム。エラーで終わった処理も含む。URL・ホスト名・キーはラベルに使わない。

| `stage` | 計測範囲 |
|---|---|
| `l2_read` | L2 の読み取り。ミスやタイムアウトも含む。L1 ヒット時と L2 無効時は計測しない |
| `fetch` | 外部からの取得。画像は本文を読み終えるまで。動画・音声の判定後に別途行うストリーム転送は含まない |
| `convert_wait` | 画像変換の空き枠を待つ時間。待機中のキャンセルも含む |
| `convert` | 枠を取得してからの検査・変換時間。待機中にキャンセルされた場合は計測しない |

同じ画像の取得を singleflight がまとめた場合、取得・変換は実行した回数だけ数える。各段階の件数と対象が異なるため、段階ごとの分位点を足しても応答時間にはならない。
各段階で直近 15 分に 3 秒を超えた回数は次の式で確認できる。

```promql
sum by (stage) (increase(nmd_stage_duration_seconds_count[15m]))
- sum by (stage) (increase(nmd_stage_duration_seconds_bucket{le="3"}[15m]))
```

`convert` の内訳は `nmd_conversions_total`（回数）と `nmd_conversion_seconds_total`（変換枠を使った秒数）で確認できる。`variant` は `raw`・`emoji`・`avatar`・`preview`・`badge`・`static`・`ogp` の7種類。通常の `raw` 配信やキャッシュヒットは変換枠を通らず、計上されない。待ち時間が長いときは、同じ時間帯に枠を長く使った処理を次の式で確認する。

```promql
sum by (variant) (increase(nmd_conversion_seconds_total[15m]))
```

`static` では先頭フレームを取り出すための一時 PNG だけ圧縮レベルを 1 にする。返す WebP の品質と `badge` の PNG 圧縮設定は変えない。

## 運用CLI

CLI は `ADMIN_PORT`（デフォルト: `3001`）で待ち受ける管理用 HTTP エンドポイントのラッパーとして実装する。
インメモリ状態（NegativeCache・CircuitBreaker 等）を外部から参照するためにエンドポイントが必要なためで、
外部露出は `ADMIN_PORT` を k8s Service に含めないことで防ぐ。

管理エンドポイント（`localhost:ADMIN_PORT` のみ）:

```
GET    /stats                 全体サマリー
GET    /stats/circuit-breaker CircuitBreaker 詳細
GET    /stats/negative-cache  NegativeCache 詳細
DELETE /cache/{key}           指定キーを L1・L2 から削除
DELETE /cache                 全キャッシュ削除
```

キャッシュキーの計算も CLI が行うので SHA256 を手動計算する必要はない。

```bash
# 特定URL・バリアントのキャッシュを削除（L1・L2両方）
# --variant: raw/emoji/avatar/preview/badge/static/ogp/emoji-static/avatar-static
media-delivery purge --url "https://example.com/image.png" --variant avatar

# 特定URLの全バリアント（上記9種 × WebP/AVIF）を削除
media-delivery purge --url "https://example.com/image.png" --all-variants

# キャッシュを全削除
media-delivery purge --all
```

`Nmd-Cache-Key` レスポンスヘッダでキャッシュキーを確認し、そのまま purge コマンドに渡すことができる。

### stats サブコマンド

インメモリ状態とディスク使用量の統計を表示する。

```bash
# 全体サマリー
media-delivery stats

# Circuit Breaker の詳細（OPEN ドメイン一覧）
media-delivery stats --circuit-breaker

# Negative Cache の詳細（エントリ一覧）
media-delivery stats --negative-cache
```

**`media-proxy stats` の出力例:**

```
=== Cache Stats ===
L1 (Disk)
  Used:      2.3 GiB / 4.0 GiB (57%)
  Files:     23,841
  Oldest:    2025-02-14 (30 days ago)

L2 (S3)
  Enabled:   true
  Endpoint:  https://...r2.cloudflarestorage.com

AccessTracker
  Entries:   23,841
  Backend:   memory

Negative Cache
  Entries:   142
  Backend:   memory

Circuit Breaker
  CLOSED:    1,204 domains
  OPEN:      3 domains
  HALF-OPEN: 0 domains
```

**`media-proxy stats --circuit-breaker` の出力例:**

```
OPEN domains (3):
  suspicious.example.com  failures=8  open_until=2026-03-16T12:34:56
  broken.fediverse.jp     failures=5  open_until=2026-03-16T12:30:00
  slow-server.social      failures=6  open_until=2026-03-16T12:31:00
```

**`media-proxy stats --negative-cache` の出力例:**

```
Negative Cache (142 entries):
  [40x] https://mastodon.social/avatars/...  expires=2026-03-17T10:00:00
  [5xx] https://broken.example.com/img/...   expires=2026-03-16T12:35:00
```

## 環境変数

| 変数 | デフォルト | 説明 |
|---|---|---|
| `HOST` | `0.0.0.0` | 受け付けるホスト名/IPアドレス（例: `127.0.0.1` でローカルのみ） |
| `PORT` | `3000` | リッスンポート |
| `CACHE_DIR` | `/cache` | ディスクキャッシュのパス |
| `CACHE_MAX_BYTES` | `4GiB` | L1 削除開始閾値 |
| `CACHE_TARGET_BYTES` | `3GiB` | L1 削除目標 |
| `CACHE_CONTROL_SUCCESS` | `max-age=31536000, immutable` | 成功時のレスポンス Cache-Control |
| `CACHE_CONTROL_4XXERROR` | `max-age=3600` | エラー（4xx）時のレスポンス Cache-Control |
| `CACHE_CONTROL_5XXERROR` | `max-age=120, must-revalidate` | エラー（5xx）時のレスポンス Cache-Control |
| `CACHE_CONTROL_FAILOVER` | `max-age=86400` | エラー時、Failover画像を200 OKで返したときのレスポンス Cache-Control |
| `CACHE_CONTROL_DENY` | `max-age=86400` | リクエストブロック時（DENY/BAD_REQ・DENY/BAD_CONTENT・DENY/BAD_DOMAIN）のレスポンス Cache-Control |
| `S3_ENABLED` | `true` | L2 オブジェクトストレージの有効/無効 |
| `S3_ENDPOINT` | — | オブジェクトストレージエンドポイント |
| `S3_BUCKET` | — | バケット名 |
| `S3_ACCESS_KEY` | — | アクセスキー |
| `S3_SECRET_KEY` | — | シークレットキー |
| `S3_LIFECYCLE_DAYS` | `42` | L2 オブジェクトの Lifecycle Rule 日数（バケット側と合わせること） |
| `S3_RENEW_AFTER_DAYS` | `28` | L2 再 PUT するまでの経過日数（`S3_LIFECYCLE_DAYS` より小さくすること） |
| `STORE_BACKEND` | `memory` | `memory` または `redis`（Negative Cache・Circuit Breaker・AccessTracker すべてに適用） |
| `REDIS_ADDR` | — | Redis ホスト:ポート（例: `localhost:6379`） |
| `REDIS_PASSWORD` | — | Redis パスワード |
| `REDIS_DB` | `0` | Redis DB 番号 |
| `ASYNC_WRITE_TIMEOUT` | `30s` | L1/L2キャッシュ書き込み・AccessTracker更新の非同期goroutineタイムアウト |
| `MAX_FILE_SIZE` | `250MiB` | オリジンフェッチの最大サイズ |
| `STREAM_MAX_FILE_SIZE` | `4GiB` | variant なしの video/* ・ audio/* をストリームで返すときの、ファイルの最大サイズ（フォークで追加）。`0` でストリームを止める |
| `FETCH_TIMEOUT` | `30s` | オリジンフェッチのタイムアウト |
| `FETCH_MAX_REDIRECTS` | `3` | オリジンフェッチ時のリダイレクト追従上限 |
| `REQUEST_TIMEOUT` | `60s` | リクエスト全体のタイムアウト（フェッチ+変換含む） |
| `WRITE_TIMEOUT` | `120s` | レスポンスの書き込みを含むリクエスト全体の上限（`http.Server.WriteTimeout`）。`REQUEST_TIMEOUT` より大きくすること（起動時に検証）。`0` で無効 |
| `FALLBACK_AVATAR` | 人型シルエット（組込） | fallback時のアバター画像（ファイルパスまたはbase64） |
| `FALLBACK_EMOJI` | カラーバー（組込） | fallback時の絵文字画像 |
| `FALLBACK_BADGE` | カラーバーPNG（組込） | fallback時のバッジ画像 |
| `FALLBACK_DEFAULT` | カラーバー（組込） | fallback時のデフォルト画像 |
| `CONVERT_CONCURRENCY` | CPU コア数 | 画像変換の同時実行数上限 |
| `CONVERT_WEBP_QUALITY` | `80` | WebP出力品質（1-100） |
| `CONVERT_PNG_COMPRESSION` | `6` | PNG圧縮レベル（0-9） |
| `CONVERT_ANIM_QUALITY` | `75` | アニメーションWebP出力品質（1-100）。※アニメーションWebP出力は未実装のため現状未使用 |
| `CONVERT_ANIM_MAX_SIZE` | `8MiB` | `emoji=1` / `avatar=1` でアニメーション原本をそのまま返す上限サイズ。超過時は従来通り静止画に変換する |
| `CONVERT_AVIF_QUALITY` | `60` | AVIF出力品質（1-100） |
| `CONVERT_AVIF_SPEED` | `6` | AVIFエンコード速度（0-8、高いほど速い・低圧縮） |
| `CONVERT_MAX_PIXELS` | `100000000` | 変換する入力の画素数（幅×高さ）の上限。超えると変換失敗として扱う。`0` で無効 |
| `NEGATIVE_CACHE_TTL_40X` | `24h` | 40x の Negative Cache TTL |
| `NEGATIVE_CACHE_TTL_5XX` | `5m` | 5xx の Negative Cache TTL |
| `LOG_LEVEL` | `INFO` | ログレベル（`DEBUG` / `INFO` / `WARN` / `ERROR`） |
| `CDN_NAME` | — | CDN-Loop ヘッダに使用する cdn-id（例: `media-proxy.example.com`）。必須 |
| `ORIGIN_ALLOWED_PRIVATE_NETWORKS` | — | オリジンフェッチ時の SSRF 許可 CIDR（通常は空） |
| `ORIGIN_BLACKLIST_DOMAINS` | — | オリジンのブロックするドメイン（カンマ区切り） |
| `ORIGIN_BLACKLIST_IPS` | — | オリジンのブロックする IP/CIDR（カンマ区切り） |
| `ORIGIN_BLACKLIST_FILE` | — | オリジンのブラックリストファイルパス（ホットリロード対応） |
| `CIRCUIT_BREAKER_ENABLED` | `true` | Circuit Breaker の有効/無効 |
| `CIRCUIT_BREAKER_THRESHOLD` | `5` | 連続失敗回数で OPEN にする閾値 |
| `CIRCUIT_BREAKER_TIMEOUT` | `5m` | OPEN 継続時間 |
| `RATELIMIT_RETRY_DEFAULT` | `60s` | 429 の保持時間の既定・上限（ルールの無いホスト）。フォークで追加。[429 の扱い](#429-の扱いフォークで追加) |
| `RATELIMIT_RETRY_HOSTS` | — | ホストごとの 429 の保持時間（`misskey.io=60s,*.example.com=2m`）。フォークで追加 |
| `RATELIMIT_HOST_BACKOFF` | `true` | 429 を返したホストに、窓の間はリクエストを送らない。フォークで追加 |
| `L2_BACKEND` | — | `fs` で共有ファイルシステムの L2 を使う。空なら本家どおり。フォークで追加 |
| `L2_FS_DIR` | — | L2 のディレクトリ（`L2_BACKEND=fs` のとき必須） |
| `L2_FS_MAX_BYTES` | `10GiB` | L2 の合計の上限（掃除で古い順に消す） |
| `L2_FS_TARGET_BYTES` | 上限の 9 割 | 上限を超えたときに消して戻す量 |
| `L2_FS_TTL` | `2160h`（90 日） | 最後に使われてからこの時間たったものを消す |
| `L2_FS_TOUCH_AFTER` | `24h` | 読んだときに更新時刻を新しくする間隔 |
| `L2_FS_READ_TIMEOUT` | `2s` | L2 の読み込みを待つ上限。過ぎたらオリジンへ |
| `L2_FS_WRITE_TIMEOUT` | `10s` | L2 の書き込みを待つ上限。過ぎたら捨てる |
| `L2_FS_MAX_INFLIGHT` | `16` | 同時に L2 を触る数の上限 |
| `L2_FS_MAX_OBJECT_BYTES` | `32MiB` | これより大きいものは L2 に置かない |
| `L2_FS_CLEAN_INTERVAL` | `1h` | 掃除の間隔 |
| `UNWRAP_PROXY_HOSTS` | — | `/proxy/` がこのプロキシへリダイレクトする Misskey のホスト（カンマ区切り、サブドメインも対象）。`?url=` がそこを指していれば中の URL を直接取る。`CDN_NAME` のホストは常に対象。フォークで追加 |
| `UNWRAP_MAX_DEPTH` | `5` | 上の入れ子を外す段数の上限。フォークで追加 |
| `FETCH_USER_AGENT` | `nanasphere-mediaproxy/{version} (+https://nanasphere.7si.app)` | オリジンへの User-Agent。`{version}` はビルドの版に置き換える。フォークで追加 |
| `DEBUG_KEY` | — | `?debug=<key>` デバッグモードの事前共有キー。未設定時は `?debug` パラメータは常に無効 |
| `NMD_INSTANCE_ID` | — | `Nmd-Info` ヘッダの `instance` フィールドに付与するインスタンス識別子（未設定時は `unknown`） |

## k8s マニフェスト構成（概要）

```yaml
# デフォルト構成（emptyDir）
volumes:
  - name: cache
    emptyDir:
      sizeLimit: 5Gi  # アプリの CACHE_MAX_BYTES より大きく設定

# PVC オプション（Pod 再起動後もキャッシュを保持したい場合）
volumes:
  - name: cache
    persistentVolumeClaim:
      claimName: media-proxy-cache
```

アプリコードは `CACHE_DIR` に読み書きするだけなので、**emptyDir → PVC の切り替えにコード変更は不要**。

### コンテナイメージ

- ベースイメージ: `debian:bookworm-slim`（libvipsのAlpine/musl相性問題を避けるため）
- マルチプラットフォーム: `amd64` / `arm64` の両方をビルド

## robots.txt

`GET /robots.txt` に対して静的レスポンスを返す。内容はバイナリに埋め込む。
`Cache-Control: public, max-age=86400`（1日）を付与する。

一般のクローラは拒否せず、AI 学習用クローラのみ全パスを Disallow する。

```
User-agent: GPTBot
Disallow: /

User-agent: ClaudeBot
Disallow: /

User-agent: Google-Extended
Disallow: /

User-agent: CCBot
Disallow: /

User-agent: FacebookBot
Disallow: /

User-agent: Applebot-Extended
Disallow: /
```

## ヘルスチェック

```
GET /healthz → 200 OK
```

k8s の liveness/readiness probe に使用。L1ディスクへの書き込み可否・S3接続確認などは行わずシンプルに200を返す（依存サービスの障害でPodが再起動ループに入るのを防ぐ）。

## セキュリティ

### レスポンス Content-Type チェック

オリジンが `image/*` / `video/*` / `audio/*` 以外の Content-Type（例: `text/html`）を返した場合、422 Unprocessable Entity を返してキャッシュも行わない。
HTML エラーページや意図しないリソースを配信・キャッシュしないための対策。

ただし Content-Type ヘッダだけでは判断しない。オブジェクトストレージ（Backblaze B2・S3 等）は実体が画像でも `binary/octet-stream` を返すことが多いため、ヘッダが非メディアの場合はレスポンスボディの先頭バイト（マジックナンバー）から MIME タイプを判定し、それが `image/*` / `video/*` / `audio/*` であれば受理する。判定できたタイプはレスポンスの `Content-Type`（変換なしの場合）および `Nmd-Original` の `f=` に使われる。

- 判定対象は PNG / JPEG / GIF / WebP / AVIF / HEIF / MP4 等。ボディが HTML・JSON・プレーンテキストの場合は判定結果もメディアにならないため、従来どおり 422 となる
- Negative Cache には記録しない（オリジンのエラーではなくプロキシ側の判断）
- `?debug=<key>` クエリパラメータを付与するとチェックをスキップし、そのまま応答する（Misskey互換外の独自拡張）。`key` が環境変数 `DEBUG_KEY` と一致した場合のみ有効（`DEBUG_KEY` が未設定の場合は常に無効）
- `debug` はContent-Typeチェックのバイパスに加え、L1/L2キャッシュの読み書きを行わない（originへ必ずフェッチする）。レスポンスには `Cache-Control: no-store` を付与する

### SSRF・不正ドメイン対策

`?url=` で任意のURLを指定できてしまうため、いくつかの対策を行う。

**URLスキームの制限**

`http://` と `https://` のみ許可。それ以外は即403。

```
file:///etc/passwd  → 403
gopher://...        → 403
ftp://...           → 403
```

**IPチェック（DNS rebinding対策含む）**

接続先の IP は、HTTP クライアントの dialer（`net.Dialer.Control`）で、TCP 接続の直前に検証する。名前の解決はふつうに Go の resolver に任せ、実際に接続しようとしている IP そのものを見るので、次のとおりになる。

- IP 直指定・名前のどちらでも、リダイレクト先でも、同じ検証を通る
- 解決と接続の間に DNS の応答を変えられても（DNS rebinding）、接続する IP を見ているので抜けられない
- 名前が複数の IP に解決された場合は、ブロック対象の IP にだけ接続しない（Happy Eyeballs による IPv4/IPv6 のフォールバックは効く）
- DNS サーバーへの問い合わせ自体（k8s ではクラスタ内のプライベート IP）は対象外

ブロックされた接続・DNS 解決の失敗は、ネットワークエラーとして 502（`ORI=TIMEOUT`）になる。

ブロック対象のアドレス帯:
- `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`（プライベート）, `100.64.0.0/10`（CGNAT）
- `127.0.0.0/8`, `::1/128`（ループバック）
- `0.0.0.0/8`, `::/128`（未指定。Linux では接続先がローカルホストになる）
- `169.254.0.0/16`, `fe80::/10`（リンクローカル・AWSメタデータ等）
- `fc00::/7`（ULA。`fd00::/8` を含む）
- `192.0.0.0/24`, `198.18.0.0/15`, `240.0.0.0/4`（予約済み）, `224.0.0.0/4`, `ff00::/8`（マルチキャスト）
- IPv4 射影アドレス（`::ffff:a.b.c.d`）は IPv4 として判定する
- NAT64 の `64:ff9b::/96` は、埋め込まれた IPv4 アドレスで判定する（プレフィックスごと止めると、DNS64 の IPv6 専用ネットワークで IPv4 のオリジンに届かなくなるため）

`ORIGIN_ALLOWED_PRIVATE_NETWORKS` 環境変数で例外CIDRを許可可能（不正な値は警告を出して無視する）。

**DNS の失敗キャッシュ（フォークで追加）**

名前解決でホストが見つからなかった場合（`net.DNSError.IsNotFound`）、同じホストへの新規接続では 60 秒間、名前解決を省く。
タイムアウトや一時的なエラーは記録しない。
画像とストリームで共有し、リダイレクトでは実際に名前解決に失敗した接続先だけを記録する。
プロセスごとに最大 1,024 ホストを保持し、上限に達すると登録順に入れ替える。
キャッシュにあるメディアは引き続き配信する。
失敗キャッシュのヒット時も通常のネットワークエラーと同じ 502 または fallback を返すが、Circuit Breaker の失敗回数は増やさない。

**ブラックリスト**

環境変数またはファイルで管理。ファイルはホットリロード対応（再起動不要）。

- ドメインは大文字小文字と末尾のドットを無視して比べ、サブドメインも対象にする（`example.com` を登録すると `cdn.example.com` も拒否する。Misskey のブロックしたインスタンスと同じ）
- IP/CIDR は、URL の IP 直指定に加えて、フェッチ時に実際に接続する IP（名前を解決した結果）にも適用する（dialer の Control。SSRF の IP チェックと同じ箇所）。リクエストの受付時（L1 を見る前）には名前を解決しないので、キャッシュヒットで DNS を待つことはない
- リダイレクト先のホストも検査する（リダイレクトでブラックリストを迂回させない）
- どの段階で拒否しても、レスポンスは 403・`L1=DENY/BAD_DOMAIN`・`CACHE_CONTROL_DENY`。Circuit Breaker の失敗には数えず、Negative Cache にも記録しない

```
ORIGIN_BLACKLIST_DOMAINS=malicious.example.com,spam.example.org
ORIGIN_BLACKLIST_IPS=1.2.3.4/32,5.6.7.0/24
ORIGIN_BLACKLIST_FILE=/etc/media-proxy/blacklist.txt
```

### リクエストヘッダの制御

オリジンへのフェッチ時はホワイトリスト方式で、明示的に許可したもの以外は転送しない。

**削除するヘッダ（オリジンに送らない）:**

| ヘッダ | 理由 |
|---|---|
| `Cookie` | オリジンへの不正アクセス・プライバシー漏洩防止 |
| `Authorization` | 同上 |
| `X-Forwarded-For` / `X-Real-IP` | クライアントIPをオリジンに漏らさない |
| `Referer` | 経由サービスをオリジンに漏らさない |

**上書きするヘッダ:**

| ヘッダ | 値 |
|---|---|
| `User-Agent` | `nanasphere-mediaproxy/<version> (+https://nanasphere.7si.app)`（フォークで変更。`FETCH_USER_AGENT` で変えられる） |
| `Accept` | `image/*, video/*, audio/*, */*;q=0.8` |
| `CDN-Loop` | 既存設計通り（後述） |

### ループ検出（CDN-Loop / RFC 8586）

RFC 8586 で標準化された `CDN-Loop` ヘッダを使用する。

**受信時の処理：**

```
受信リクエストに CDN-Loop ヘッダがある
    → 自分の cdn-id（= CDN_NAME 環境変数）が含まれている → 508 Loop Detected を返す
    → 含まれていない → 自分の cdn-id を追記してオリジンへフェッチ
受信リクエストに CDN-Loop ヘッダがない
    → CDN-Loop: {CDN_NAME} を付けてオリジンへフェッチ
```

- `CDN-Loop` はリクエスト専用ヘッダ。レスポンスには付けない
- `CDN-Loop` ヘッダはクライアントから送られてきても改ざん不可として扱う（RFC 8586 の要件）
- `CDN_NAME` 環境変数で cdn-id を設定する（例: `media-delivery.example.com`）

### その他

- レートリミット: CDN配下での運用を前提とするためプロキシ側では実装しない。必要な場合はCloud WAFで実装

## 画像変換ライブラリ

Go + bimg（libvips wrapper）を使用。

- 対応入力: JPEG, PNG, WebP, GIF, AVIF, HEIC, SVG（それ以外は変換しない。[変換に渡す入力の制限](#変換に渡す入力の制限)参照）
- 出力: WebP または AVIF（badge=1 のみ PNG 固定）
  - `.avif` 拡張子指定時: emoji / avatar / preview → AVIF 出力
  - その他: WebP 出力（従来動作）
- アニメーション: 変換を伴う variant はすべて先頭フレームのみになる（libvips の制約。[アニメーション画像の扱い](#アニメーション画像の扱い)参照）。
  emoji=1 / avatar=1 はアニメーション入力を変換せず原本のまま返すことでアニメーションを維持する
- 変換パラメータなし（rawアクセス）の場合は変換スキップ、オリジナルをそのまま返す

### 変換に渡す入力の制限

オリジンの Content-Type は `image/` などの接頭辞しか見ず、bimg はボディのマジックバイトから libvips のローダを選ぶ。Debian の `libvips42` は ImageMagick・poppler（PDF）・libtiff・OpenSlide なども使えるため、制限しないと、`image/png` と偽った PDF などをこれらのパーサーに渡せてしまう。そこで変換する variant（raw 以外。emoji/avatar のアニメーション原本パススルーも除く）では、デコードの前に次を確認する。

- 形式（マジックバイト）が JPEG / PNG / GIF / WebP / HEIF / AVIF / SVG のいずれか。それ以外（PDF・TIFF・BMP などの ImageMagick 経由の形式・不明）は libvips に渡さない
- 画素数（幅×高さ。ヘッダだけ読む）が `CONVERT_MAX_PIXELS`（既定 1億）以下。ファイルは小さいのに巨大な寸法を宣言する画像（解凍爆弾）でメモリを使い切らないため

どちらかに当たると変換失敗として扱う（fallback なし → 502、fallback あり → 元画像をそのまま 200。仕様表の「変換失敗」の行と同じ）。

フォークで追加：形式が ICO・BMP（`image/x-icon`・`image/vnd.microsoft.icon`・`image/bmp`）で 1 MiB 以下なら、変換せずに元画像をそのまま 200 で返し、キャッシュもする（`badge=1` を除く）。
URL プレビューのサイトのアイコン（favicon.ico）は、Misskey が `preview=1` を付け、`fallback` を付けずに求めるので、本家では 502 になる。ブラウザーは ICO・BMP をそのまま表示できる。

SVG は libvips では「信頼できないローダ」に分類される（`VIPS_BLOCK_UNTRUSTED` で止まる）が、カスタム絵文字に使われるため許可している。librsvg の脆弱性への対応は Debian のパッケージ更新（ベースイメージの digest 更新）に頼る。

### 変換の同時実行数制限（セマフォ）

libvips は内部でスレッドを使うが、同時に大量リクエストが来ると CPU を使い切る。
セマフォで同時実行数を制限し、1リクエストあたりの変換時間を安定させる。
デフォルトは CPU コア数。`CONVERT_CONCURRENCY` 環境変数で上書き可能。


## ログ設計

Loki への転送を前提とした JSON 構造化ログを出力する。アクセスログはリバースプロキシ側に任せるため出力しない。

### ログレベル

| レベル | 用途 |
|---|---|
| `ERROR` | 処理継続不可能なエラー（L1書き込み失敗・panic recovery等） |
| `WARN` | 処理は継続したが異常（L2への書き込み失敗） |
| `INFO` | ライフサイクルイベントや準正常系（ガベコレの成功・Circuit Breaker OPEN遷移・Negative Cacheの追加など） |
| `DEBUG` | オリジンフェッチ・変換処理の詳細（通常は無効） |

`LOG_LEVEL` 環境変数で設定（デフォルト: `INFO`）。

### ログフォーマット（フォークで変更）

```json
{
  "time": "2026-03-16T12:34:56Z",
  "level": "ERROR",
  "msg": "origin network error",
  "reason": "dns_not_found",
  "timeout": false,
  "fetch_ms": 14,
  "fallback": false
}
```

`time`・`level`・`msg` は共通。オリジンへのリクエスト、リダイレクト、変換、ストリーム配信のログには、DEBUG でも取得先 URL・ホスト名や外部エラーの原文を出さない。`net/http` のエラー本文にも URL が入ることがあるため。panic の回復時は値やリクエスト URL を省き、型を記録する。

- 取得失敗時は `reason`（例：`dns_not_found`、`tls_hostname`、`timeout`、`connection_refused`）、取得時間 `fetch_ms`（ミリ秒）、代替画像を返すかどうかを記録する。DNS の失敗キャッシュに当たった場合は DEBUG のみ。
- 429 では `retry_after`・`has_retry_after`・`ttl` と、応答したホストが最初のホストと異なるかを記録する。`retry_after`・`ttl` はナノ秒。
- 変換失敗は処理1回につき ERROR 1行。`variant`、入力サイズ（バイト）、`reason` と、非対応形式なら検出した `input_type` を残す。元画像を返したときは別途 WARN を記録する。

キャッシュキー、デバッグ時のレスポンスヘッダー、リバースプロキシのログ設定は対象外。

## 実装補足・チューニング

### Goランタイム

- **automaxprocs**: `uber-go/automaxprocs` を使用してk8sのCPU limitsを自動認識させる。未設定だとノード全体のコア数でスレッドを立ててしまう
- **GOGC**: 画像変換でメモリ使用量が激しく変動するためGCのレイテンシスパイクが起きやすい。`GOGC=200` 程度に設定してGC頻度を下げる

### HTTPサーバー（クライアント側）

- **IdleTimeout**: デフォルト無制限のため明示的に設定する（例: 60s）。アイドル接続の蓄積を防ぐ
- **ReadHeaderTimeout / ReadTimeout**: 10s / 30s（固定）。ヘッダを少しずつ送って接続を握り続けるクライアント（Slowloris）を切る。proxy・admin の両方
- **WriteTimeout**: `WRITE_TIMEOUT`（既定 120s）。リクエストのヘッダを読み終えてからレスポンスを書き終えるまでの上限。`REQUEST_TIMEOUT`（フェッチ・変換）の残りがボディの送信に使える。極端に遅く読むクライアントが、メモリ上のレスポンスのボディを握り続けないようにする。動画・音声のストリーム（フォークで追加）では、応答全体ではなく 1 回ごとの書き込みの上限として使う
- **最大同時接続数**: 大量リクエストによるgoroutine爆発を防ぐためセマフォで制限する

### HTTPクライアント（オリジン側）

- **Keep-Alive**: 有効にする。TCPハンドシェイクのオーバーヘッドを削減できる
- **アイドル接続の保持数**: 全体 200・ホストごと 32（`MaxIdleConnsPerHost`。Go の既定は 2）。大きなインスタンスのメディアのホストには同時に多くのフェッチが行くため、既定のままでは HTTP/1.1 のオリジンへの接続がバーストのたびに閉じられ、TCP・TLS のハンドシェイクをやり直すことになる
- **オリジン側の接続数制限**: レートリミット・変換セマフォで十分なため不要
- **プロキシ**: 環境変数 `HTTP_PROXY` / `HTTPS_PROXY` は使わない（常に直接つなぐ）。プロキシ経由では dialer の接続先がプロキシになり、SSRF の IP チェックがオリジンの IP を見られなくなるため

### libvips

- **内部キャッシュの無効化**: プロキシ用途では同じ画像を繰り返し変換しないためlibvips内部キャッシュは不要。メモリの無駄なので無効化する
```go
vips.Startup(&vips.Config{
    ConcurrencyLevel: concurrency,
    CacheSize:        0,
    MaxCacheMem:      0,
})
```

### 信頼性

- **graceful shutdown**: SIGTERM受信時に処理中リクエストを完走させてから終了する。非同期goroutineも `sync.WaitGroup` で追跡して完走を待つ。k8sの `terminationGracePeriodSeconds` と合わせて設定
- **panic recovery**: libvips変換でのpanicでプロセスごと落ちないよう、リクエストハンドラに `recover` を入れる
- **非同期書き込み失敗**: fire-and-forgetのL1/L2書き込みが失敗した場合はエラーログを出力する（サイレント無視しない）
- **L1書き込みエラー**: ディスクfull時など書き込みエラーが発生してもレスポンスは返す。エラーはログに記録

## 判断ログ（設計中の検討事項）

- **インメモリ LRU を使わない理由**: Pod に余分なメモリを割り当てたくない。画像データ自体はディスクに置き、アクセス時刻のみメモリに持つ設計に
- **atime/mtime に頼らない理由**: k8s の emptyDir は `noatime` / `relatime` が多く信頼できない。またアクセスのたびに `os.Chtimes()` syscall を打つのはオーバーヘッドになる
- **SQLite を使わない理由**: AccessTracker はメモリ上のマップで十分。L2 のメタデータに `uploaded_at` を持たせればファイルの対応付けも DB 不要で実現できる
- **L2 Lifecycle が「最終アクセスから」にできない理由**: S3 互換全般の制約。「作成から N 日」のみ。擬似的な延命は L1 ヒット時の再 PUT で対応（`S3_RENEW_AFTER_DAYS` < `S3_LIFECYCLE_DAYS` を維持すること。デフォルト: 28 < 42）
- **singleflight を使う理由**: キャッシュが温まる前の同時アクセスでオリジンフェッチ・変換が多重実行されるのを防ぐ。`golang.org/x/sync/singleflight` で実装コストは低い
- **Negative Cache の TTL をステータスコードで分ける理由**: 40x は恒久的消失が多いので長く、5xx は一時的障害なので短くすることで、無駄なフェッチ削減とキャッシュの鮮度を両立
- **変換あり時に変換前データを先に返さない理由**: `no-cache` で返してもブラウザ汚染は防げるが、`static=1`（アニメーション静止化）などは変換前の生ファイルを返すと動作が壊れる。変換なし（rawアクセス）は変換処理が不要なので即レスポンス可能。変換ありの遅さは singleflight + セマフォで対応
- **Circuit Breaker の HALF-OPEN を厳密にしない理由**: HALF-OPEN 中に数リクエスト通り抜けても実害はない。`sync.Mutex` による排他制御は実装コストに見合わないため省略
- **Via ではなく CDN-Loop を使う理由**: Via はループ検出専用ではなく、一部実装でVia存在時にHTTP/1.1機能が無効化されるため実用的でない。CDN-Loop（RFC 8586）はAkamai・Fastly・Cloudflare共同で策定したループ検出専用の標準ヘッダ
- **Server-Timing の desc を省略する理由**: ヘッダを短く保つため。`nmdFetch` と `nmdConvert` という名前で用途は自明
- **Server-Timing のタイミング情報が攻撃に利用されないか**: フェッチ時間・変換時間はオリジンサーバーの機密情報を含まない。処理時間のばらつきからコンテンツの推測は困難でリスクは無視できる
- **オリジンの Cache-Control を無視する理由**: Misskey公式仕様でも固定で `max-age=31536000, immutable` を返すと定められており、オリジンの指示を尊重しない設計。`no-store` を尊重するとMastodon URL無効化問題への対処ができなくなる。`no-transform` も同様に無視する
- **管理エンドポイントを別ポートに分離した理由**: インメモリ状態（NegativeCache・CircuitBreaker）はCLIから直接参照できないため、実行中プロセスへのHTTP経由アクセスが必要。別ポート（ADMIN_PORT）に分離し、k8s Serviceに含めないことで外部露出なく実現する
