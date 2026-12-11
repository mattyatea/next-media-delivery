#!/usr/bin/env bash
# Test 20: video / audio without a variant are streamed (fork addition, internal/handler/stream.go)
#
# assets/test-video.mp4 is a 256 KiB file with an MP4 ftyp header (not a real
# video; the proxy only looks at the Content-Type and the first bytes).
# The origin (nginx) serves it as video/mp4 and supports Range; octet-origin
# serves it as binary/octet-stream.
#
# 20a: GET（Range なし）→ 200, video/mp4, Content-Length 262144, Accept-Ranges: bytes,
#      Nmd-Cache "L1=MISS, ORI=200, STREAM", Cache-Control は成功時と同じ, Nmd-Cache-Key c=n。本文はファイルと一致
# 20b: Range: bytes=100000-100999 → 206, Content-Range "bytes 100000-100999/262144", 本文はファイルの同じ範囲
# 20c: HEAD + Range → 206, Content-Length 1000
# 20d: binary/octet-stream の MP4 → 先頭バイトから video/mp4 と判定してストリーム
# 20e: ファイルの末尾より後ろの Range → 416（Cache-Control: no-store）。そのあとも普通に再生できる（Negative Cache に入らない）
# 20f: 画像は従来どおり（L1 に入る。Nmd-Cache に STREAM が付かない）
source "$(dirname "$0")/lib.sh"

VIDEO_FILE="$(dirname "$0")/../../assets/test-video.mp4"
VIDEO_SIZE=262144
# 18-rate-limit.sh が octet-origin を 429 の窓に入れるので、別名（docker-compose.yml）を使う
OCTET_BASE="${OCTET_BASE_STREAM:-http://stream.octet-origin}"

test_full_get() {
  local url tmp hdr
  url=$(proxy_url "image.webp" "$(encode_url "${ORIGIN_BASE}/test-video.mp4")")
  tmp=$(mktemp); hdr=$(mktemp)
  RESP_STATUS=$(curl -s -D "$hdr" -o "$tmp" -w "%{http_code}" "$url")
  RESP_HEADERS=$(tr -d '\r' < "$hdr")

  local ok=0 ct cl ar nc cc ck
  ct=$(extract_header "content-type"   "$RESP_HEADERS")
  cl=$(extract_header "content-length" "$RESP_HEADERS")
  ar=$(extract_header "accept-ranges"  "$RESP_HEADERS")
  nc=$(extract_header "nmd-cache"      "$RESP_HEADERS")
  cc=$(extract_header "cache-control"  "$RESP_HEADERS")
  ck=$(extract_header "nmd-cache-key"  "$RESP_HEADERS")
  assert_http_status "200"                          "$RESP_STATUS" "HTTP status"    || ok=1
  assert_eq          "video/mp4"                    "$ct"          "Content-Type"   || ok=1
  assert_eq          "$VIDEO_SIZE"                  "$cl"          "Content-Length" || ok=1
  assert_eq          "bytes"                        "$ar"          "Accept-Ranges"  || ok=1
  assert_eq          "L1=MISS, ORI=200, STREAM"     "$nc"          "Nmd-Cache"      || ok=1
  assert_eq          "max-age=31536000, immutable"  "$cc"          "Cache-Control"  || ok=1
  assert_match       "^[0-9a-f]{64}, v=raw, c=n$"   "$ck"          "Nmd-Cache-Key"  || ok=1
  assert_server_timing_fetch_positive "$(extract_header "server-timing" "$RESP_HEADERS")" "Server-Timing" || ok=1
  if cmp -s "$tmp" "$VIDEO_FILE"; then
    echo "  [OK] body matches the file"
  else
    echo "  [FAIL] body differs from the file"; ok=1
  fi
  rm -f "$tmp" "$hdr"
  return $ok
}

test_range() {
  local url tmp hdr want
  url=$(proxy_url "image.webp" "$(encode_url "${ORIGIN_BASE}/test-video.mp4")")
  tmp=$(mktemp); hdr=$(mktemp); want=$(mktemp)
  RESP_STATUS=$(curl -s -r 100000-100999 -D "$hdr" -o "$tmp" -w "%{http_code}" "$url")
  RESP_HEADERS=$(tr -d '\r' < "$hdr")
  dd if="$VIDEO_FILE" of="$want" bs=1000 skip=100 count=1 2>/dev/null

  local ok=0 cr cl nc
  cr=$(extract_header "content-range"  "$RESP_HEADERS")
  cl=$(extract_header "content-length" "$RESP_HEADERS")
  nc=$(extract_header "nmd-cache"      "$RESP_HEADERS")
  assert_http_status "206"                                "$RESP_STATUS" "HTTP status"    || ok=1
  assert_eq          "bytes 100000-100999/${VIDEO_SIZE}"  "$cr"          "Content-Range"  || ok=1
  assert_eq          "1000"                               "$cl"          "Content-Length" || ok=1
  assert_eq          "L1=MISS, ORI=206, STREAM"           "$nc"          "Nmd-Cache"      || ok=1
  assert_eq          "max-age=31536000, immutable"        "$(extract_header "cache-control" "$RESP_HEADERS")" "Cache-Control" || ok=1
  assert_server_timing_fetch_positive "$(extract_header "server-timing" "$RESP_HEADERS")" "Server-Timing" || ok=1
  if cmp -s "$tmp" "$want"; then
    echo "  [OK] range body matches the file"
  else
    echo "  [FAIL] range body differs from the file"; ok=1
  fi
  rm -f "$tmp" "$hdr" "$want"
  return $ok
}

test_head_range() {
  local url
  url=$(proxy_url "image.webp" "$(encode_url "${ORIGIN_BASE}/test-video.mp4")")
  get_response_with_header "$url" "Range" "bytes=0-999"

  local ok=0 cl cr
  cl=$(extract_header "content-length" "$RESP_HEADERS")
  cr=$(extract_header "content-range"  "$RESP_HEADERS")
  assert_http_status "206"                       "$RESP_STATUS" "HTTP status"    || ok=1
  assert_eq          "1000"                      "$cl"          "Content-Length" || ok=1
  assert_eq          "bytes 0-999/${VIDEO_SIZE}" "$cr"          "Content-Range"  || ok=1
  return $ok
}

test_octet_stream() {
  local url
  url=$(proxy_url "image.webp" "$(encode_url "${OCTET_BASE}/test-video.mp4")")
  get_response "$url"

  local ok=0 ct nc
  ct=$(extract_header "content-type" "$RESP_HEADERS")
  nc=$(extract_header "nmd-cache"    "$RESP_HEADERS")
  assert_http_status "200"                      "$RESP_STATUS" "HTTP status"  || ok=1
  assert_eq          "video/mp4"                "$ct"          "Content-Type (sniffed)" || ok=1
  assert_eq          "L1=MISS, ORI=200, STREAM" "$nc"          "Nmd-Cache"    || ok=1
  return $ok
}

test_unsatisfiable_range() {
  local url
  url=$(proxy_url "image.webp" "$(encode_url "${ORIGIN_BASE}/test-video.mp4?20e")")
  get_response_with_header "$url" "Range" "bytes=999999-"

  local ok=0 cc
  cc=$(extract_header "cache-control" "$RESP_HEADERS")
  assert_http_status "416"      "$RESP_STATUS" "HTTP status"   || ok=1
  assert_eq          "no-store" "$cc"          "Cache-Control" || ok=1
  assert_eq          "L1=MISS, ORI=416" "$(extract_header "nmd-cache" "$RESP_HEADERS")" "Nmd-Cache" || ok=1

  get_response "$url"
  assert_http_status "200" "$RESP_STATUS" "HTTP status (after the 416)" || ok=1
  return $ok
}

test_image_unchanged() {
  local url nc ck
  url=$(proxy_url "image.webp" "$(encode_url "${ORIGIN_BASE}/test-image.png?20f")")
  get_response "$url"
  nc=$(extract_header "nmd-cache"     "$RESP_HEADERS")
  ck=$(extract_header "nmd-cache-key" "$RESP_HEADERS")

  local ok=0
  assert_http_status "200"                        "$RESP_STATUS" "HTTP status"   || ok=1
  assert_eq          "L1=MISS, ORI=200"           "$nc"          "Nmd-Cache"     || ok=1
  assert_match       "^[0-9a-f]{64}, v=raw, c=y$" "$ck"          "Nmd-Cache-Key" || ok=1
  sleep 0.5
  get_response "$url"
  nc=$(extract_header "nmd-cache" "$RESP_HEADERS")
  assert_eq          "L1=HIT"                     "$nc"          "Nmd-Cache (2nd)" || ok=1
  return $ok
}

run_test "20a: video/mp4 → ストリーム (200)" test_full_get
run_test "20b: Range → オリジンへ転送して 206" test_range
run_test "20c: HEAD + Range → 206" test_head_range
run_test "20d: binary/octet-stream の MP4 → スニッフィングしてストリーム" test_octet_stream
run_test "20e: 範囲外の Range → 416（覚えない）" test_unsatisfiable_range
run_test "20f: 画像は従来どおりキャッシュする" test_image_unchanged
print_summary
