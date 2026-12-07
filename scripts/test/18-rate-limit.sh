#!/usr/bin/env bash
# Test 18: 429 Too Many Requests from the origin (fork addition, internal/ratelimit)
#
# .env.ci: RATELIMIT_RETRY_DEFAULT=90s, RATELIMIT_RETRY_HOSTS=octet-origin=45s
# The octet-origin service returns 429 for /18*-429*.png (scripts/test/origin-nginx.conf).
#
# 18a: httpbin /status/429（ルールなし・Retry-After なし）→ 429, L1=MISS, ORI=ERR, max-age=90, Retry-After: 90
# 18b: octet-origin（ルール 45s・Retry-After なし）      → 429, max-age=45, Retry-After: 45
# 18c: octet-origin, Retry-After: 5（ルールより短い）   → 429, max-age=5
# 18d: octet-origin, Retry-After: 3600（ルールより長い）→ 429, max-age=45（ルールが上限）
# 18e: 18b と同じ URL の 2 回目                         → 429, L1=HIT/NEGATIVE4XX, max-age=1..45, nmdFetch;dur=0
# 18f: octet-origin + fallback                          → 200, L1=MISS, ORI=ERR, L1=FALLBACK, max-age=45, Retry-After なし
source "$(dirname "$0")/lib.sh"

HTTPBIN_429="http://httpbin/status/429"
OCTET_BASE="http://octet-origin"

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
  check_429 "${OCTET_BASE}/18c-429-retry-after-5.png" "L1=MISS, ORI=ERR" "max-age=5" "5"
}

test_long_retry_after_capped() {
  check_429 "${OCTET_BASE}/18d-429-retry-after-3600.png" "L1=MISS, ORI=ERR" "max-age=45" "45"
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

  assert_http_status "429"                       "$RESP_STATUS" "HTTP status"   || ok=1
  assert_eq          "L1=HIT/NEGATIVE4XX"        "$nc"          "Nmd-Cache"     || ok=1
  # The time left on the entry: 45 at most, never 0.
  assert_match       '^max-age=([1-9]|[1-3][0-9]|4[0-5])$' "$cc" "Cache-Control (time left)" || ok=1
  assert_server_timing_fetch_zero                "$st"          "Server-Timing fetch" || ok=1
  return $ok
}

test_fallback() {
  local encoded url
  encoded=$(encode_url "${OCTET_BASE}/18f-429.png")
  url=$(proxy_url "image.webp" "$encoded" "emoji" "fallback")
  get_response "$url"

  local ok=0 ct nc cc
  ct=$(extract_header "content-type"  "$RESP_HEADERS")
  nc=$(extract_header "nmd-cache"     "$RESP_HEADERS")
  cc=$(extract_header "cache-control" "$RESP_HEADERS")

  assert_http_status   "200"                            "$RESP_STATUS"  "HTTP status"   || ok=1
  assert_match         "^image/"                        "$ct"           "Content-Type"  || ok=1
  assert_eq            "L1=MISS, ORI=ERR, L1=FALLBACK"  "$nc"           "Nmd-Cache"     || ok=1
  assert_eq            "max-age=45"                     "$cc"           "Cache-Control" || ok=1
  assert_header_absent "retry-after"                    "$RESP_HEADERS" "Retry-After absent (200)" || ok=1
  return $ok
}

run_test "18a: 429 without a host rule → RATELIMIT_RETRY_DEFAULT"   test_default
run_test "18b: 429 with a host rule → the rule"                      test_host_rule
run_test "18c: Retry-After shorter than the rule → Retry-After"      test_short_retry_after
run_test "18d: Retry-After longer than the rule → capped by the rule" test_long_retry_after_capped
run_test "18e: 2nd request → negative cache, max-age = time left"    test_negative_cache_hit
run_test "18f: 429 with ?fallback → dummy image for the same time"   test_fallback
print_summary
