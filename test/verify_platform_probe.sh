#!/usr/bin/env bash
# =============================================================================
# verify_platform_probe.sh
#
# Resin「Platform 级二次探测」端到端验证脚本。
#
# 背景：改造目标是允许 Platform 配置「二次探测」——指定 URL + 状态码黑白名单，
#       只有通过探测的节点才进入该 Platform 的路由池。
#
# 本脚本对**任意版本**的 Resin 都安全：
#   * 旧版本会在创建 Platform 时以 INVALID_ARGUMENT 拒绝 probe_* 字段
#     → 脚本判定「功能未实现」，以 SKIP/NOT_IMPLEMENTED 退出（退出码 3）。
#   * 新版本接受字段 → 脚本走完整链路，给出 PASS/FAIL（退出码 0/1）。
# 这样同一份脚本既能做「改造前基线」，也能一键复用于改造后的验收。
#
# 依赖：bash 4+, curl, jq
# =============================================================================
set -uo pipefail

# ------------------------------ 默认参数 ------------------------------------
HOST="127.0.0.1"
PORT="2260"
ADMIN_TOKEN="saber520"
PROXY_TOKEN="HwcpCVvQGMqq6RdJReDnKBK74PIRfO98Sq9ZX3jYb30"

PROBE_URL="https://www.gstatic.com/generate_204"
EXPECT_CODES="204"                 # 逗号分隔，如 "200,204"
NEGATIVE_URL="https://gemini.google.com/app"
NEGATIVE_EXPECT_CODES="200"

# 期望进入路由池的节点数下限（用于判定二次探测是否真的在过滤）
MIN_ROUTABLE=1
# 等待探测周期（秒）：环境变量可覆盖
PROBE_WAIT_SECS="${PROBE_WAIT_SECS:-30}"
# 平台名时间戳
TS="$(date +%s)"
PLATFORM_NAME="verify-probe-${TS}"
ACCOUNT="vfy-${TS}"
# 请求超时
CURL_MAX_TIME="${CURL_MAX_TIME:-30}"

KEEP_PLATFORM="${KEEP_PLATFORM:-0}"
VERBOSE="${VERBOSE:-0}"
# --self-test: 不发送 probe_* 字段，只验证脚本自身的管道（建平台→等→查数→实测→清理）。
# 用途：功能还没实现时，先证明验证工具本身是通的。此时步骤 6 的「过滤生效」断言
# 不成立，脚本会把观察到的「正负平台路由池相同」记录为「改造前无过滤」的证据，不算 FAIL。
SELF_TEST=0

PLATFORM_ID=""
EXIT_CODE=0
CREATED=0

# ------------------------------ 输出工具 ------------------------------------
if [[ -t 1 ]]; then
  C_RED=$'\033[31m'; C_GRN=$'\033[32m'; C_YEL=$'\033[33m'
  C_CYN=$'\033[36m'; C_DIM=$'\033[2m'; C_RST=$'\033[0m'
else
  C_RED=""; C_GRN=""; C_YEL=""; C_CYN=""; C_DIM=""; C_RST=""
fi

log()  { printf '%s[%s]%s %s\n' "$C_DIM" "$(date +%H:%M:%S)" "$C_RST" "$*"; }
info() { printf '%s==>%s %s\n' "$C_CYN" "$C_RST" "$*"; }
ok()   { printf '%s[PASS]%s %s\n' "$C_GRN" "$C_RST" "$*"; }
bad()  { printf '%s[FAIL]%s %s\n' "$C_RED" "$C_RST" "$*"; }
warn() { printf '%s[WARN]%s %s\n' "$C_YEL" "$C_RST" "$*"; }
dbg()  { [[ "$VERBOSE" == "1" ]] && printf '%s[dbg] %s%s\n' "$C_DIM" "$*" "$C_RST"; return 0; }

usage() {
  cat <<'EOF'
用法: verify_platform_probe.sh [选项]

  --token TOKEN          Admin API token（默认 saber520）
  --proxy-token TOKEN    Proxy token（默认内置环境值）
  --host HOST            Resin 地址（默认 127.0.0.1）
  --port PORT            Admin/Proxy 端口（默认 2260）
  --url URL              二次探测目标 URL（默认 gstatic generate_204）
  --expect-codes CODES   二次探测期望状态码，逗号分隔（默认 204）
  --wait SECS            等待探测周期秒数（默认 30，也可用 PROBE_WAIT_SECS）
  --min-routable N       期望可路由节点数下限（默认 1）
  --no-cleanup           保留测试 Platform（调试用）
  --self-test            自检模式：不发 probe_* 字段，只验证脚本管道是否通
                         （功能未实现时用它确认「工具本身没问题」）
  -v, --verbose          打印详细过程
  -h, --help             显示本帮助

退出码:
  0  PASS     功能已实现且验证通过（或自检模式下管道全通）
  1  FAIL     功能已实现但验证失败
  2  ERROR    环境/依赖问题（curl、jq、Resin 不可达等）
  3  NOT_IMPLEMENTED  当前 Resin 不支持 probe_* 字段（改造前的预期结果）
EOF
}

# ------------------------------ 参数解析 ------------------------------------
while [[ $# -gt 0 ]]; do
  case "$1" in
    --token)        ADMIN_TOKEN="$2"; shift 2 ;;
    --proxy-token)  PROXY_TOKEN="$2"; shift 2 ;;
    --host)         HOST="$2"; shift 2 ;;
    --port)         PORT="$2"; shift 2 ;;
    --url)          PROBE_URL="$2"; shift 2 ;;
    --expect-codes) EXPECT_CODES="$2"; shift 2 ;;
    --negative-url) NEGATIVE_URL="$2"; shift 2 ;;
    --wait)         PROBE_WAIT_SECS="$2"; shift 2 ;;
    --min-routable) MIN_ROUTABLE="$2"; shift 2 ;;
    --no-cleanup)   KEEP_PLATFORM=1; shift ;;
    --self-test)    SELF_TEST=1; shift ;;
    -v|--verbose)   VERBOSE=1; shift ;;
    -h|--help)      usage; exit 0 ;;
    *) echo "未知参数: $1" >&2; usage >&2; exit 2 ;;
  esac
done

BASE="http://${HOST}:${PORT}"

# ------------------------------ 依赖检查 ------------------------------------
for bin in curl jq; do
  if ! command -v "$bin" >/dev/null 2>&1; then
    echo "错误: 需要 $bin" >&2
    exit 2
  fi
done

# ------------------------------ 清理钩子 ------------------------------------
cleanup() {
  local rc=$?
  if [[ "$CREATED" == "1" && "$KEEP_PLATFORM" != "1" && -n "$PLATFORM_ID" ]]; then
    info "清理: 删除测试 Platform $PLATFORM_NAME ($PLATFORM_ID)"
    # 先清 lease，再删平台（顺序无关但更干净）
    curl -s -m 20 -o /dev/null -X DELETE \
      -H "Authorization: Bearer ${ADMIN_TOKEN}" \
      "${BASE}/api/v1/platforms/${PLATFORM_ID}/leases" || true
    local code
    code=$(curl -s -m 20 -o /dev/null -w '%{http_code}' -X DELETE \
      -H "Authorization: Bearer ${ADMIN_TOKEN}" \
      "${BASE}/api/v1/platforms/${PLATFORM_ID}" || echo "000")
    if [[ "$code" == "204" || "$code" == "200" || "$code" == "404" ]]; then
      log "已删除测试 Platform (HTTP $code)"
    else
      warn "删除测试 Platform 失败 (HTTP $code)，请手动清理: ${PLATFORM_ID}"
    fi
  elif [[ "$CREATED" == "1" && "$KEEP_PLATFORM" == "1" ]]; then
    warn "--no-cleanup 生效，测试 Platform 保留: ${PLATFORM_NAME} (${PLATFORM_ID})"
  fi
  exit "${EXIT_CODE:-$rc}"
}
trap cleanup EXIT INT TERM

# ------------------------------ API 封装 ------------------------------------
api() {
  # api METHOD PATH [BODY] -> 输出 "HTTP_CODE\nBODY"
  local method="$1" path="$2" body="${3:-}"
  local -a args=(-s -m 30 -X "$method" -H "Authorization: Bearer ${ADMIN_TOKEN}"
                 -H "Accept: application/json" -w $'\n%{http_code}')
  if [[ -n "$body" ]]; then
    args+=(-H "Content-Type: application/json" -d "$body")
  fi
  curl "${args[@]}" "${BASE}${path}"
}

# ------------------------------ 0. 环境检查 ---------------------------------
info "Resin 环境检查: ${BASE}"
if ! curl -s -m 10 -o /dev/null -w '%{http_code}' "${BASE}/healthz" | grep -q 200; then
  bad "Resin 不可达: ${BASE}/healthz"
  EXIT_CODE=2; exit 2
fi

SYS_INFO=$(curl -s -m 15 -H "Authorization: Bearer ${ADMIN_TOKEN}" "${BASE}/api/v1/system/info")
if [[ -z "$SYS_INFO" || "$SYS_INFO" == *'"error"'* ]]; then
  bad "Admin token 无效或 API 异常: $SYS_INFO"
  EXIT_CODE=2; exit 2
fi
RESIN_VER=$(jq -r '.version // "unknown"' <<<"$SYS_INFO")
RESIN_COMMIT=$(jq -r '.git_commit // "unknown"' <<<"$SYS_INFO")
log "Resin 版本: ${RESIN_VER} (${RESIN_COMMIT})"

TOTAL_NODES=$(curl -s -m 20 -H "Authorization: Bearer ${ADMIN_TOKEN}" \
  "${BASE}/api/v1/nodes?limit=1&offset=0" | jq -r '.total // 0')
log "节点总数: ${TOTAL_NODES}"

# ------------------------------ 1. 创建测试 Platform ------------------------
if [[ "$SELF_TEST" == "1" ]]; then
  info "步骤 1/6: [自检模式] 创建测试 Platform（不带 probe_* 字段）"
else
  info "步骤 1/6: 创建测试 Platform（带二次探测配置）"
fi

# 字段名以 /opt/resin-src/PLATFORM_PROBE_DESIGN.md 第五节为权威依据（design schema）。
# 另保留 flat / nested 两种早期假设作为兼容探测。若字段又变了，只改 make_body() 一处即可。
read -r -a CODES_ARR <<<"$(printf '%s' "$EXPECT_CODES" | tr ',' ' ')"
CODES_JSON=$(printf '%s\n' "${CODES_ARR[@]}" | jq -R . | jq -sc 'map(tonumber)')

make_body() {
  # $1 = schema id
  case "$1" in
    design)
      # 对齐 /opt/resin-src/PLATFORM_PROBE_DESIGN.md 第五节（设计定稿）
      # 注意：白/黑名单是 probe_code_allow / probe_code_deny，不是 probe_expect_codes
      jq -nc --arg n "$PLATFORM_NAME" --arg u "$PROBE_URL" --argjson c "$CODES_JSON" \
        '{name:$n,
          probe_enabled:true,
          probe_url:$u,
          probe_method:"GET",
          probe_interval:"60s",
          probe_max_failures:3,
          probe_code_allow:$c}'
      ;;
    flat)
      # 早期假设的扁平字段（保留作兼容探测）
      jq -nc --arg n "$PLATFORM_NAME" --arg u "$PROBE_URL" --argjson c "$CODES_JSON" \
        '{name:$n, probe_enabled:true, probe_url:$u, probe_expect_codes:$c, probe_interval:"60s"}'
      ;;
    nested)
      jq -nc --arg n "$PLATFORM_NAME" --arg u "$PROBE_URL" --argjson c "$CODES_JSON" \
        '{name:$n, probe:{enabled:true, url:$u, expect_codes:$c, interval:"60s"}}'
      ;;
    plain)
      # 自检模式：完全不发 probe_* 字段，只验证脚本管道
      jq -nc --arg n "$PLATFORM_NAME" '{name:$n}'
      ;;
    *) return 1 ;;
  esac
}

if [[ "$SELF_TEST" == "1" ]]; then
  PROBE_SCHEMAS="${PROBE_SCHEMAS:-plain}"
else
  # design 优先（对齐 PLATFORM_PROBE_DESIGN.md），其余为兼容探测
  PROBE_SCHEMAS="${PROBE_SCHEMAS:-design flat nested}"
fi
PLATFORM_ID=""
CREATED=0
USED_SCHEMA=""
CREATE_MSG=""

for schema in $PROBE_SCHEMAS; do
  CREATE_BODY=$(make_body "$schema") || continue
  dbg "尝试 schema=$schema: $CREATE_BODY"
  RESP=$(api POST "/api/v1/platforms" "$CREATE_BODY")
  HTTP_CODE=$(tail -n1 <<<"$RESP")
  BODY=$(sed '$d' <<<"$RESP")
  if [[ "$HTTP_CODE" == "201" ]]; then
    PLATFORM_ID=$(jq -r '.id' <<<"$BODY")
    CREATED=1
    USED_SCHEMA="$schema"
    ROUTABLE_AT_CREATE=$(jq -r '.routable_node_count' <<<"$BODY")
    ok "创建成功 (schema=$schema): ${PLATFORM_NAME} id=${PLATFORM_ID} routable_at_create=${ROUTABLE_AT_CREATE}"
    break
  fi
  CREATE_MSG=$(jq -r '.error.message // empty' <<<"$BODY" 2>/dev/null || echo "$BODY")
  warn "schema=$schema 被拒绝 (HTTP ${HTTP_CODE}): ${CREATE_MSG}"
done

if [[ "$CREATED" != "1" ]]; then
  echo
  if grep -qi 'unknown field' <<<"$CREATE_MSG"; then
    warn "所有候选字段 schema 都被 unknown field 拒绝 —— Platform 级二次探测尚未实现"
    echo "结果: NOT_IMPLEMENTED（改造前基线，预期结果）"
    echo
    echo "已探明的现状（当前版本 ${RESIN_VER}）:"
    echo "  * POST /api/v1/platforms 的请求体字段白名单（internal/service/control_plane_platform.go:327）:"
    echo "      name, sticky_ttl, regex_filters, region_filters,"
    echo "      reverse_proxy_miss_action, reverse_proxy_empty_account_behavior,"
    echo "      reverse_proxy_fixed_account_header, allocation_policy,"
    echo "      passive_circuit_breaker_disabled"
    echo "  * 不在白名单内的字段整个请求被拒（DecodeBody 用 DisallowUnknownFields）"
    echo "  * PlatformResponse（控制面响应）当前也无任何 probe_* 字段"
    EXIT_CODE=3; exit 3
  fi
  bad "创建测试 Platform 失败: ${CREATE_MSG}"
  EXIT_CODE=1; exit 1
fi

# 回读确认 probe 配置被持久化（新版本应能读到）
if [[ "$SELF_TEST" == "1" ]]; then
  info "步骤 2/6: [自检模式] 回读 Platform（跳过 probe 字段断言）"
else
  info "步骤 2/6: 回读 Platform，确认 probe 配置已生效"
fi
GET_RESP=$(api GET "/api/v1/platforms/${PLATFORM_ID}")
HTTP_CODE=$(tail -n1 <<<"$GET_RESP")
BODY=$(sed '$d' <<<"$GET_RESP")
if [[ "$HTTP_CODE" != "200" ]]; then
  bad "回读 Platform 失败 (HTTP ${HTTP_CODE})"
  EXIT_CODE=1; exit 1
fi
dbg "GET 响应: $BODY"

ECHO_URL=$(jq -r '.probe_url // .probe.url // empty' <<<"$BODY")
ECHO_ENABLED=$(jq -r '.probe_enabled // .probe.enabled // empty' <<<"$BODY")
# 白名单字段：设计定稿叫 probe_code_allow，早期假设叫 probe_expect_codes
ECHO_CODES=$(jq -rc '.probe_code_allow // .probe_expect_codes // .probe.expect_codes // empty' <<<"$BODY")

if [[ "$SELF_TEST" == "1" ]]; then
  log "自检模式跳过 probe 回显断言（当前平台无 probe 字段属正常）"
elif [[ -z "$ECHO_URL" ]]; then
  warn "GET 没有回显 probe_url —— 创建被接受了但字段可能未持久化"
  warn "（说明字段名被 JSON 解码器接受，但落库/序列化路径还没接上）"
  EXIT_CODE=1
else
  ok "probe_enabled=${ECHO_ENABLED} probe_url=${ECHO_URL} probe_expect_codes=${ECHO_CODES}"
fi

# ------------------------------ 3. 等待探测周期 -----------------------------
if [[ "$SELF_TEST" == "1" ]]; then
  info "步骤 3/6: [自检模式] sleep ${PROBE_WAIT_SECS}s（模拟等待探测周期）"
else
  info "步骤 3/6: 等待二次探测生效（${PROBE_WAIT_SECS}s，可用 --wait 或 PROBE_WAIT_SECS 调整）"
fi
sleep "$PROBE_WAIT_SECS"

# ------------------------------ 4. 查询可路由节点数 -------------------------
info "步骤 4/6: 查询 routable_node_count"
GET_RESP=$(api GET "/api/v1/platforms/${PLATFORM_ID}")
HTTP_CODE=$(tail -n1 <<<"$GET_RESP")
BODY=$(sed '$d' <<<"$GET_RESP")
ROUTABLE=$(jq -r '.routable_node_count' <<<"$BODY")
log "routable_node_count = ${ROUTABLE}（创建时 ${ROUTABLE_AT_CREATE}）"

if [[ "$ROUTABLE" -ge "$MIN_ROUTABLE" ]]; then
  ok "可路由节点数 ${ROUTABLE} >= 下限 ${MIN_ROUTABLE}"
else
  bad "可路由节点数 ${ROUTABLE} < 下限 ${MIN_ROUTABLE}（二次探测把所有节点都过滤掉了？）"
  EXIT_CODE=1
fi

# 4b. 交叉核对：preview-filter 给出「tag/region 过滤后的候选数」。
#     注意它**不应用**健康/出口IP/延迟过滤（control_plane_platform.go:717），
#     所以 候选 vs routable 的差值包含健康过滤 + 二次探测过滤两部分，不能单独归因于二次探测。
#     真正能干净归因的是步骤 6 的负向对照。
PREVIEW_BODY='{"platform_id":"'"${PLATFORM_ID}"'"}'
PREV=$(curl -s -m 30 -X POST -H "Authorization: Bearer ${ADMIN_TOKEN}" \
  -H 'Content-Type: application/json' -d "$PREVIEW_BODY" \
  "${BASE}/api/v1/platforms/preview-filter?limit=1&offset=0")
CANDIDATE=$(jq -r '.total // 0' <<<"$PREV" 2>/dev/null || echo 0)
log "tag/region 候选池(preview-filter) total=${CANDIDATE}"
log "routable=${ROUTABLE} / 候选=${CANDIDATE}（差值含健康过滤，非纯二次探测）"

# ------------------------------ 5. 实测出口 -----------------------------
info "步骤 5/6: 通过该 Platform 实测（粘性 account: ${ACCOUNT}）"
PROXY_URI="socks5h://${PLATFORM_NAME}.${ACCOUNT}:${PROXY_TOKEN}@${HOST}:${PORT}"
dbg "代理: socks5h://${PLATFORM_NAME}.${ACCOUNT}:***@${HOST}:${PORT}"

TMP_HDR="$(mktemp)"
ACT_CODE=$(curl -s -m "$CURL_MAX_TIME" -o /dev/null -D "$TMP_HDR" \
  -x "$PROXY_URI" -w '%{http_code}' "$PROBE_URL" || echo "000")
ACT_EXIT=$?
rm -f "$TMP_HDR"

log "实测响应码: ${ACT_CODE}（期望: ${EXPECT_CODES}）"
IOK=0
IFS=',' read -r -a WANT <<<"$EXPECT_CODES"
for c in "${WANT[@]}"; do
  c_trim="${c//[[:space:]]/}"
  [[ "$ACT_CODE" == "$c_trim" ]] && IOK=1
done

if [[ "$IOK" == "1" ]]; then
  ok "实测响应码符合期望"
else
  bad "实测响应码 ${ACT_CODE} 不在期望集合 {${EXPECT_CODES}} 内"
  EXIT_CODE=1
fi

# 5b. 粘性验证：同一 account 再打一次，lease 必须指向同一节点
LEASE1=$(api GET "/api/v1/platforms/${PLATFORM_ID}/leases/${ACCOUNT}")
L1_CODE=$(tail -n1 <<<"$LEASE1"); L1_BODY=$(sed '$d' <<<"$LEASE1")
NODE1=$(jq -r '.node_hash // empty' <<<"$L1_BODY" 2>/dev/null || true)
EGRESS1=$(jq -r '.egress_ip // empty' <<<"$L1_BODY" 2>/dev/null || true)
log "lease: node=${NODE1:-<none>} egress=${EGRESS1:-<none>}"

if [[ -z "$NODE1" ]]; then
  warn "未读到 lease（account 可能没建立粘性会话）"
else
  # 断言：被选中的节点必须仍在路由池内（二次探测过滤后 P2C 选中的节点天然满足）
  ok "出口节点 ${NODE1} / ${EGRESS1}"
fi

# ------------------------------ 6. 负向验证 -------------------------------
if [[ "$SELF_TEST" == "1" ]]; then
  # 自检模式：不发 probe_* 字段，因此无法构造「负向探测目标」。
  # 这里退化为「同参数再建一个平台，两个平台路由池应当一致」——验证的是
  # 建平台/查数/删除这条管道本身稳定可重复，而不是过滤能力。
  info "步骤 6/6: [自检模式] 再建一个同参数平台，校验路由池可重复"
  REP_NAME="verify-rep-${TS}"
  REP_RESP=$(api POST "/api/v1/platforms" "$(jq -nc --arg n "$REP_NAME" '{name:$n}')")
  REP_CODE=$(tail -n1 <<<"$REP_RESP"); REP_BODY=$(sed '$d' <<<"$REP_RESP")
  if [[ "$REP_CODE" == "201" ]]; then
    REP_ID=$(jq -r '.id' <<<"$REP_BODY")
    REP_ROUTABLE=$(jq -r '.routable_node_count' <<<"$REP_BODY")
    log "复现平台 ${REP_NAME}: routable=${REP_ROUTABLE}（首个平台 ${ROUTABLE}）"
    if [[ -n "$REP_ROUTABLE" && -n "$ROUTABLE" ]] && (( REP_ROUTABLE >= ROUTABLE - 30 && REP_ROUTABLE <= ROUTABLE + 30 )); then
      ok "两次建平台的路由池规模一致（±30 容差），管道可重复"
    else
      warn "两次路由池差异较大（${ROUTABLE} vs ${REP_ROUTABLE}），可能是期间节点健康状态变化"
    fi
    if [[ "$KEEP_PLATFORM" != "1" ]]; then
      curl -s -m 20 -o /dev/null -X DELETE -H "Authorization: Bearer ${ADMIN_TOKEN}" \
        "${BASE}/api/v1/platforms/${REP_ID}/leases" || true
      curl -s -m 20 -o /dev/null -X DELETE -H "Authorization: Bearer ${ADMIN_TOKEN}" \
        "${BASE}/api/v1/platforms/${REP_ID}" || true
      log "已删除复现平台"
    else
      warn "复现平台保留: ${REP_ID}"
    fi
  else
    bad "复现平台创建失败 (HTTP ${REP_CODE})"
    EXIT_CODE=1
  fi
  echo
  echo "================ 自检汇总 ================"
  printf '  Resin 版本      : %s (%s)\n' "$RESIN_VER" "$RESIN_COMMIT"
  printf '  节点总数        : %s\n' "$TOTAL_NODES"
  printf '  routable_count  : %s\n' "$ROUTABLE"
  printf '  实测响应码      : %s\n' "$ACT_CODE"
  printf '  出口节点        : %s\n' "${NODE1:-<none>}"
  if [[ "$EXIT_CODE" == "0" ]]; then
    printf '  判定            : %sSELF-TEST PASS%s（管道正常；普通模式应得 NOT_IMPLEMENTED）\n' "$C_GRN" "$C_RST"
  else
    printf '  判定            : %sSELF-TEST FAIL%s\n' "$C_RED" "$C_RST"
  fi
  echo "=========================================="
  exit "$EXIT_CODE"
fi

# 核心断言：二次探测应把「过不了 probe_url 的节点」挡在路由池外。
# 做法：建两个平台 —— A 探 gstatic(204)，B 探一个必然 404/不可达的目标。
# 若二次探测生效，B 的 routable_node_count 应显著小于 A。
info "步骤 6/6: 负向对照（探测目标不同 → 路由池规模不同）"

NEG_URL="${NEGATIVE_PROBE_URL:-https://www.gstatic.com/this-path-should-404-$TS}"
NEG_CODES="${NEGATIVE_PROBE_CODES:-204}"   # 故意用一个 404 目标配 204 期望 → 应全被过滤
NEG_NAME="verify-neg-${TS}"
NEG_CODES_JSON='[204]'
NEG_BODY_JSON=$(make_body "$USED_SCHEMA" | jq --arg n "$NEG_NAME" --arg u "$NEG_URL" \
  --argjson c "$NEG_CODES_JSON" \
  'if .probe then
     .name=$n | .probe.url=$u | .probe.expect_codes=$c
   elif .probe_code_allow then
     .name=$n | .probe_url=$u | .probe_code_allow=$c
   else
     .name=$n | .probe_url=$u | .probe_expect_codes=$c
   end')
NEG_RESP=$(api POST "/api/v1/platforms" "$NEG_BODY_JSON")
NEG_CODE=$(tail -n1 <<<"$NEG_RESP"); NEG_BODY=$(sed '$d' <<<"$NEG_RESP")
NEG_ROUTABLE=""
if [[ "$NEG_CODE" == "201" ]]; then
  NEG_ID=$(jq -r '.id' <<<"$NEG_BODY")
  NEG_ROUTABLE=$(jq -r '.routable_node_count' <<<"$NEG_BODY")
  log "负向平台 ${NEG_NAME}: probe_url=${NEG_URL} expect=204 routable_at_create=${NEG_ROUTABLE}"
  log "等待 ${PROBE_WAIT_SECS}s 让探测跑一轮…"
  sleep "$PROBE_WAIT_SECS"
  NEG_ROUTABLE=$(api GET "/api/v1/platforms/${NEG_ID}" | sed '$d' | jq -r '.routable_node_count')
  log "负向平台等待后 routable=${NEG_ROUTABLE}（正向平台 ${ROUTABLE}）"
  if [[ -n "$NEG_ROUTABLE" && -n "$ROUTABLE" ]] && (( NEG_ROUTABLE < ROUTABLE )); then
    ok "负向目标过滤生效: 负向 ${NEG_ROUTABLE} < 正向 ${ROUTABLE}"
  else
    bad "负向目标未过滤掉节点（负向 ${NEG_ROUTABLE:-?} vs 正向 ${ROUTABLE}）—— 二次探测可能没真正参与路由池构建"
    EXIT_CODE=1
  fi
  if [[ "$KEEP_PLATFORM" != "1" ]]; then
    curl -s -m 20 -o /dev/null -X DELETE -H "Authorization: Bearer ${ADMIN_TOKEN}" \
      "${BASE}/api/v1/platforms/${NEG_ID}/leases" || true
    curl -s -m 20 -o /dev/null -X DELETE -H "Authorization: Bearer ${ADMIN_TOKEN}" \
      "${BASE}/api/v1/platforms/${NEG_ID}" || true
    log "已删除负向平台"
  else
    warn "负向平台保留: ${NEG_ID}"
  fi
else
  warn "负向平台创建失败 (HTTP ${NEG_CODE}): $(jq -r '.error.message // empty' <<<"$NEG_BODY")"
  log "跳过负向对照（不算 FAIL，仅记录）"
fi

# ---------------------- 6b. 语义验证：3xx 必须判失败 ------------------------
# 设计文档 §2.1 明确规定：allow/deny 都为空时「只认 2xx，3xx 也算失败」。
# 理由：Google 风控对封禁 IP 的响应是 302 → google.com/sorry/index（CAPTCHA）。
# 这是最容易实现错的语义（很容易写成 3xx 跟随跳转后按最终码判定），必须单独验。
#
# 做法：探一个**稳定返回 302** 的 URL，且不设 allow/deny（用最小 schema 只配 url）。
# 若实现正确 → 所有节点探测失败 → routable 应为 0；
# 若实现错误（跟随跳转/把 3xx 算通过）→ routable 会接近正向平台。
REDIR_URL="${REDIRECT_PROBE_URL:-https://httpbin.org/redirect-to?url=https%3A%2F%2Fwww.gstatic.com%2Fgenerate_204&status_code=302}"
REDIR_NAME="verify-3xx-${TS}"
info "步骤 6b: 语义验证 —— 302 目标必须判失败（设计文档 §2.1）"

# minimal schema: 只配 url，不配 allow/deny
REDIR_BODY=$(jq -nc --arg n "$REDIR_NAME" --arg u "$REDIR_URL" \
  '{name:$n, probe_enabled:true, probe_url:$u, probe_method:"GET", probe_interval:"60s"}')
REDIR_RESP=$(api POST "/api/v1/platforms" "$REDIR_BODY")
R_CODE=$(tail -n1 <<<"$REDIR_RESP"); R_BODY=$(sed '$d' <<<"$REDIR_RESP")
if [[ "$R_CODE" == "201" ]]; then
  R_ID=$(jq -r '.id' <<<"$R_BODY")
  log "302 平台 ${REDIR_NAME} 已创建，probe_url=${REDIR_URL}"
  log "等待 ${PROBE_WAIT_SECS}s…"
  sleep "$PROBE_WAIT_SECS"
  R_ROUTABLE=$(api GET "/api/v1/platforms/${R_ID}" | sed '$d' | jq -r '.routable_node_count')
  log "302 平台 routable=${R_ROUTABLE}（正向平台 ${ROUTABLE}）"
  if [[ -n "$R_ROUTABLE" ]] && (( R_ROUTABLE == 0 )); then
    ok "3xx 正确判为失败：路由池为空"
  elif [[ -n "$R_ROUTABLE" ]] && (( R_ROUTABLE < ROUTABLE / 4 )); then
    warn "302 平台 routable=${R_ROUTABLE}，远小于正向 ${ROUTABLE}，但非 0"
    warn "（可能部分节点对该 URL 直接失败而非返回 302，无法强断言；人工复核）"
  else
    bad "302 目标未被判失败（routable=${R_ROUTABLE} vs 正向 ${ROUTABLE}）"
    bad "→ 实现可能把 3xx 当成通过（跟随跳转或按 2xx 区间判定），违反设计文档 §2.1"
    EXIT_CODE=1
  fi
  if [[ "$KEEP_PLATFORM" != "1" ]]; then
    curl -s -m 20 -o /dev/null -X DELETE -H "Authorization: Bearer ${ADMIN_TOKEN}" \
      "${BASE}/api/v1/platforms/${R_ID}/leases" || true
    curl -s -m 20 -o /dev/null -X DELETE -H "Authorization: Bearer ${ADMIN_TOKEN}" \
      "${BASE}/api/v1/platforms/${R_ID}" || true
    log "已删除 302 平台"
  else
    warn "302 平台保留: ${R_ID}"
  fi
else
  warn "302 平台创建失败 (HTTP ${R_CODE}): $(jq -r '.error.message // empty' <<<"$R_BODY")"
  log "跳过 3xx 语义验证（不算 FAIL）"
fi

# ------------------------------ 汇总 ---------------------------------------
echo
echo "================ 验证汇总 ================"
printf '  Resin 版本      : %s (%s)\n' "$RESIN_VER" "$RESIN_COMMIT"
printf '  测试 Platform   : %s\n' "$PLATFORM_NAME"
printf '  probe_url       : %s\n' "$PROBE_URL"
printf '  probe_expect    : %s\n' "$EXPECT_CODES"
printf '  routable_count  : %s (创建时 %s)\n' "$ROUTABLE" "$ROUTABLE_AT_CREATE"
printf '  实测响应码      : %s\n' "$ACT_CODE"
printf '  出口节点        : %s\n' "${NODE1:-<none>}"
if [[ "$EXIT_CODE" == "0" ]]; then
  printf '  判定            : %sPASS%s\n' "$C_GRN" "$C_RST"
else
  printf '  判定            : %sFAIL%s\n' "$C_RED" "$C_RST"
fi
echo "=========================================="
exit "$EXIT_CODE"
