#!/usr/bin/env bash
# Test 19: ?url= pointing at our own proxies is unwrapped (fork addition, internal/unwrap)
#
# .env.ci: UNWRAP_PROXY_HOSTS=tenant.test, CDN_NAME=ci-delivery.piyo.me
# The outer hosts are never contacted, so they need not exist.
#
# 19a: url=http://tenant.test/proxy/avatar.webp?url=<画像>&avatar=1 と static=1
#      → 200 image/webp, L1=MISS, ORI=200, Nmd-Cache-Key の v=avatar-static（内側と外側のフラグを合わせる）
# 19b: url=https://ci-delivery.piyo.me/?url=<画像>&emoji=1（共有プロキシ自身）
#      → 200 image/webp, v=emoji
# 19c: tenant.test の /proxy/ 以外（/files/…）は外さない → 取りに行って失敗（DNS）→ 502
source "$(dirname "$0")/lib.sh"

SELF="${CDN_NAME:-ci-delivery.piyo.me}"
IMG="${ORIGIN_BASE}/test-image.png"

test_tenant_proxy() {
  local inner outer url
  inner="http://tenant.test/proxy/avatar.webp?url=$(encode_url "$IMG")&avatar=1"
  outer=$(encode_url "$inner")
  url=$(proxy_url "static.webp" "$outer" "static=1")
  get_response "$url"

  local ok=0 ct nc ck
  ct=$(extract_header "content-type"  "$RESP_HEADERS")
  nc=$(extract_header "nmd-cache"     "$RESP_HEADERS")
  ck=$(extract_header "nmd-cache-key" "$RESP_HEADERS")
  assert_http_status "200"                                 "$RESP_STATUS" "HTTP status"  || ok=1
  assert_eq          "image/webp"                          "$ct"          "Content-Type" || ok=1
  assert_eq          "L1=MISS, ORI=200"                    "$nc"          "Nmd-Cache"    || ok=1
  assert_match       "^[0-9a-f]{64}, v=avatar-static, c=y$" "$ck"         "Nmd-Cache-Key (avatar + static)" || ok=1
  return $ok
}

test_self() {
  local inner outer url
  inner="https://${SELF}/?url=$(encode_url "$IMG")&emoji=1"
  outer=$(encode_url "$inner")
  url=$(proxy_url "image.webp" "$outer")
  get_response "$url"

  local ok=0 ct ck
  ct=$(extract_header "content-type"  "$RESP_HEADERS")
  ck=$(extract_header "nmd-cache-key" "$RESP_HEADERS")
  assert_http_status "200"                          "$RESP_STATUS" "HTTP status"  || ok=1
  assert_eq          "image/webp"                   "$ct"          "Content-Type" || ok=1
  assert_match       "^[0-9a-f]{64}, v=emoji, c=y$" "$ck"          "Nmd-Cache-Key (emoji)" || ok=1
  return $ok
}

test_not_proxy_path() {
  local url
  url=$(proxy_url "image.webp" "$(encode_url "http://tenant.test/files/19c.png")" "preview")
  get_response "$url"
  local nc
  nc=$(extract_header "nmd-cache" "$RESP_HEADERS")
  local ok=0
  assert_http_status "502"                  "$RESP_STATUS" "HTTP status (fetched, DNS fails)" || ok=1
  assert_eq          "L1=MISS, ORI=TIMEOUT" "$nc"          "Nmd-Cache"                         || ok=1
  return $ok
}

run_test "19a: tenant /proxy/ URL wrapped for static → original fetched as a still avatar" test_tenant_proxy
run_test "19b: the shared proxy itself in ?url= → unwrapped"                                test_self
run_test "19c: a tenant URL outside /proxy/ is not unwrapped"                                test_not_proxy_path
print_summary
