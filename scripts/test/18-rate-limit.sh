#!/usr/bin/env bash
# Test 18: 429 Too Many Requests from the origin (fork addition, internal/ratelimit)
#
# .env.ci: RATELIMIT_RETRY_DEFAULT=90s, RATELIMIT_RETRY_HOSTS=octet-origin=45s
# The octet-origin service returns 429 for /18*-429*.png (scripts/test/origin-nginx.conf).
# A 429 opens a window for its host (RATELIMIT_HOST_BACKOFF, default on), so each
# case that must reach the origin uses its own host name (aliases of octet-origin
# in docker-compose.yml; the rule for octet-origin covers its subdomains).
#
# 18a: httpbin /status/429（ルールなし・Retry-After なし）      → 429, L1=MISS, ORI=ERR, max-age=90, Retry-After: 90
# 18b: octet-origin（ルール 45s・Retry-After なし）            → 429, max-age=45, Retry-After: 45
# 18c: ra5.octet-origin, Retry-After: 5（ルールより短い）      → 429, max-age=5
# 18d: ra3600.octet-origin, Retry-After: 3600（ルールより長い）→ 429, max-age=45（ルールが上限）
# 18e: 18b と同じ URL の 2 回目                                → 429, L1=HIT/NEGATIVE4XX, max-age=1..45, nmdFetch;dur=0
# 18f: fb.octet-origin + fallback                              → 200, L1=MISS, ORI=ERR, L1=FALLBACK, max-age=45, Retry-After なし
# 18g: octet-origin のふつうの画像（18b の窓の中）              → 429, L1=MISS, L1=DENY/RATELIMIT, max-age=1..45, オリジンに送らない
# 18h: 同上 + fallback                                         → 200, L1=MISS, L1=DENY/RATELIMIT, L1=FALLBACK, max-age=1..45
# 18i: 別のホスト（origin）のふつうの画像                       → 200（窓の影響を受けない）
source "$(dirname "$0")/lib.sh"

HTTPBIN_429="http://httpbin/status/429"
OCTET_BASE="http://octet-origin"
MAXAGE_1_45='^max-age=([1-9]|[1-3][0-9]|4[0-5])$'

check_429() {
  local origin="$1" want_nc="$2" want_cc="$3" want_ra="$4"
  local encoded url
  encoded=$(encode_url "$origin")
  url=$(proxy_url "image.webp" "$encoded" "avatar")
  get_response "$url"

  local ok=0 nc cc ra st
  nc=$(extract_header "nmd-cache"     "$RESP_HEADERS")
  cc=$(extract_header "cache-control" "$RESP_HEADERS")
  ra=$(extract_header "retry-after"   "$RESP_HEADERS")
  st=$(extract_header "server-timing" "$RESP_HEADERS")

  assert_http_status "429"      "$RESP_STATUS" "HTTP status"   || ok=1
  assert_eq          "$want_nc" "$nc"          "Nmd-Cache"     || ok=1
  assert_eq          "$want_cc" "$cc"          "Cache-Control" || ok=1
  assert_eq          "$want_ra" "$ra"          "Retry-After"   || ok=1
  assert_server_timing_fetch_positive "$st"    "Server-Timing fetch" || ok=1
  return $ok
}

test_default() {
  check_429 "$HTTPBIN_429" "L1=MISS, ORI=ERR" "max-age=90" "90"
}

test_host_rule() {
  check_429 "${OCTET_BASE}/18b-429.png" "L1=MISS, ORI=ERR" "max-age=45" "45"
}

test_short_retry_after() {
  check_429 "http://ra5.octet-origin/18c-429-retry-after-5.png" "L1=MISS, ORI=ERR" "max-age=5" "5"
}

test_long_retry_after_capped() {
  check_429 "http://ra3600.octet-origin/18d-429-retry-after-3600.png" "L1=MISS, ORI=ERR" "max-age=45" "45"
}

test_negative_cache_hit() {
  local encoded url
  encoded=$(encode_url "${OCTET_BASE}/18b-429.png")
  url=$(proxy_url "image.webp" "$encoded" "avatar")
  get_response "$url"

  local ok=0 nc cc st
  nc=$(extract_header "nmd-cache"     "$RESP_HEADERS")
  cc=$(extract_header "cache-control" "$RESP_HEADERS")
  st=$(extract_header "server-timing" "$RESP_HEADERS")

  assert_http_status "429"                "$RESP_STATUS" "HTTP status"   || ok=1
  assert_eq          "L1=HIT/NEGATIVE4XX" "$nc"          "Nmd-Cache"     || ok=1
  # The time left on the entry: 45 at most, never 0.
  assert_match       "$MAXAGE_1_45"       "$cc"          "Cache-Control (time left)" || ok=1
  assert_server_timing_fetch_zero         "$st"          "Server-Timing fetch" || ok=1
  return $ok
}

test_fallback() {
  local encoded url
  encoded=$(encode_url "http://fb.octet-origin/18f-429.png")
  url=$(proxy_url "image.webp" "$encoded" "emoji" "fallback")
  get_response "$url"

  local ok=0 ct nc cc
  ct=$(extract_header "content-type"  "$RESP_HEADERS")
  nc=$(extract_header "nmd-cache"     "$RESP_HEADERS")
  cc=$(extract_header "cache-control" "$RESP_HEADERS")

  assert_http_status   "200"                           "$RESP_STATUS"  "HTTP status"   || ok=1
  assert_match         "^image/"                       "$ct"           "Content-Type"  || ok=1
  assert_eq            "L1=MISS, ORI=ERR, L1=FALLBACK" "$nc"           "Nmd-Cache"     || ok=1
  assert_eq            "max-age=45"                    "$cc"           "Cache-Control" || ok=1
  assert_header_absent "retry-after"                   "$RESP_HEADERS" "Retry-After absent (200)" || ok=1
  return $ok
}

test_host_window() {
  local encoded url
  # A normal image of octet-origin, never requested before: inside 18b's window.
  encoded=$(encode_url "${OCTET_BASE}/test-small.png")
  url=$(proxy_url "18g.webp" "$encoded" "preview")
  get_response "$url"

  local ok=0 nc cc ra st
  nc=$(extract_header "nmd-cache"     "$RESP_HEADERS")
  cc=$(extract_header "cache-control" "$RESP_HEADERS")
  ra=$(extract_header "retry-after"   "$RESP_HEADERS")
  st=$(extract_header "server-timing" "$RESP_HEADERS")

  assert_http_status "429"                         "$RESP_STATUS" "HTTP status"   || ok=1
  assert_eq          "L1=MISS, L1=DENY/RATELIMIT"  "$nc"          "Nmd-Cache"     || ok=1
  assert_match       "$MAXAGE_1_45"                "$cc"          "Cache-Control (time left)" || ok=1
  assert_match       '^([1-9]|[1-3][0-9]|4[0-5])$' "$ra"          "Retry-After (time left)"   || ok=1
  assert_server_timing_fetch_zero                  "$st"          "Server-Timing fetch (not sent)" || ok=1
  return $ok
}

test_host_window_fallback() {
  local encoded url
  encoded=$(encode_url "${OCTET_BASE}/test-small.png")
  url=$(proxy_url "18h.webp" "$encoded" "emoji" "fallback")
  get_response "$url"

  local ok=0 nc cc
  nc=$(extract_header "nmd-cache"     "$RESP_HEADERS")
  cc=$(extract_header "cache-control" "$RESP_HEADERS")

  assert_http_status "200"                                       "$RESP_STATUS" "HTTP status" || ok=1
  assert_eq          "L1=MISS, L1=DENY/RATELIMIT, L1=FALLBACK"   "$nc"          "Nmd-Cache"   || ok=1
  assert_match       "$MAXAGE_1_45"                              "$cc"          "Cache-Control (time left)" || ok=1
  return $ok
}

test_other_host() {
  local encoded url
  encoded=$(encode_url "${ORIGIN_BASE}/test-small.png")
  url=$(proxy_url "18i.webp" "$encoded" "preview")
  get_response "$url"
  assert_http_status "200" "$RESP_STATUS" "HTTP status (another host)"
}

run_test "18a: 429 without a host rule → RATELIMIT_RETRY_DEFAULT"    test_default
run_test "18b: 429 with a host rule → the rule"                       test_host_rule
run_test "18c: Retry-After shorter than the rule → Retry-After"       test_short_retry_after
run_test "18d: Retry-After longer than the rule → capped by the rule" test_long_retry_after_capped
run_test "18e: 2nd request → negative cache, max-age = time left"     test_negative_cache_hit
run_test "18f: 429 with ?fallback → dummy image for the same time"    test_fallback
run_test "18g: other URL of the host in its window → not sent, 429"   test_host_window
run_test "18h: same with ?fallback → dummy image"                     test_host_window_fallback
run_test "18i: another host is not affected"                          test_other_host
print_summary
