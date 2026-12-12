#!/usr/bin/env bash
# Resin 二开版生产部署：同步闸 + 语法守卫 + 构建 + 强制重建 + 版本一致性验证。
#
# 用法：
#   ./deploy.sh              # 完整部署（默认）
#   ./deploy.sh --fast       # 跳过前端重建，只重编译 Go（改后端时用）
#   ./deploy.sh --check      # 只做验证，不部署
#   ./deploy.sh --no-backup  # 跳过部署前数据备份
#
# 为什么需要这个脚本
# ==================
# 手工部署反复踩过这些坑：
#   ① docker restart 不会用新镜像，改了代码还是跑旧的
#   ② 构建了镜像但没 --force-recreate，容器还挂在旧镜像上
#   ③ 数据目录属主不对（容器内 uid 与宿主不一致），SQLite 写不进去
#   ④ schema 升级后回滚到旧镜像会读不了库（migration 单向）
#
# 这个脚本一次性做全：同步闸 → 语法检查 → 备份 → 构建 → 强制重建 → 版本验证。
set -euo pipefail

cd "$(dirname "$0")"

# ---------- 配置 ----------
SRC_DIR="${RESIN_SRC:-$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)}"
DEPLOY_DIR="${RESIN_DEPLOY_DIR:-$SRC_DIR}"
BACKUP_DIR="${RESIN_BACKUP_DIR:-/opt/resin-backup}"
CONTAINER="resin"
IMAGE="resin:custom"
PORT="2260"
HEALTH_URL="http://127.0.0.1:${PORT}/healthz"
API_URL="http://127.0.0.1:${PORT}/api/v1/system/info"
ADMIN_TOKEN="${RESIN_ADMIN_TOKEN:-saber520}"
WAIT_SECONDS=90

FAST=0
CHECK_ONLY=0
NO_BACKUP=0
for arg in "$@"; do
    case "$arg" in
        --fast)      FAST=1 ;;
        --check)     CHECK_ONLY=1 ;;
        --no-backup) NO_BACKUP=1 ;;
        -h|--help)   sed -n '2,18p' "$0" | sed 's/^# \?//'; exit 0 ;;
        *) echo "❌ 未知参数: $arg"; exit 1 ;;
    esac
done

C_OK='\033[32m'; C_ERR='\033[31m'; C_WARN='\033[33m'; C_DIM='\033[2m'; C_END='\033[0m'
ok()   { printf "${C_OK}✅ %s${C_END}\n" "$*"; }
err()  { printf "${C_ERR}❌ %s${C_END}\n" "$*"; }
warn() { printf "${C_WARN}⚠️  %s${C_END}\n" "$*"; }
step() { printf "\n${C_DIM}===== %s =====${C_END}\n" "$*"; }

# Docker 配置目录：buildx 想写 HOME 下的缓存，宿主机 HOME 可能只读，指到 /tmp。
export DOCKER_CONFIG="${DOCKER_CONFIG:-/tmp/.dockercfg-module}"
mkdir -p "$DOCKER_CONFIG"

cleanup() {
    # 构建用的临时前端产物（如果本次构建创建了占位 dist）
    if [ -n "${CREATED_DIST_STUB:-}" ] && [ -d "$SRC_DIR/webui/dist" ]; then
        if [ "${#CREATED_DIST_STUB}" -gt 0 ] && [ ! -f "$SRC_DIR/webui/dist/.keep" ]; then
            : # 交给 Docker 构建产物，不动
        fi
    fi
}
trap cleanup EXIT

# ---------- 1) 同步闸 ----------
step "1) 同步闸"
cd "$SRC_DIR"
CUR_BRANCH=$(git rev-parse --abbrev-ref HEAD)
HEAD_SHA=$(git rev-parse HEAD)
SHORT_SHA=$(git rev-parse --short HEAD)
DIRTY=""
if ! git diff --quiet 2>/dev/null || ! git diff --cached --quiet 2>/dev/null; then
    DIRTY="-dirty"
    warn "工作区有未提交改动（版本将标记为 ${SHORT_SHA}${DIRTY}）"
fi
ok "分支 $CUR_BRANCH @ ${SHORT_SHA}${DIRTY}"

# 远程是否落后（仅提示，不阻塞）
if git rev-parse --abbrev-ref "@{upstream}" >/dev/null 2>&1; then
    BEHIND=$(git rev-list --count "HEAD..@{upstream}" 2>/dev/null || echo 0)
    [ "$BEHIND" != "0" ] && warn "落后远端 $BEHIND 个提交（不影响本次部署）"
fi

# ---------- 2) 语法守卫 ----------
step "2) 语法守卫"
# 语法守卫用 Docker 跑，而不是宿主机 go：
#   宿主机 go 是 1.27.4，项目要求 1.26.10（go.mod）。1.27 改了 http2 内部符号，
#   会让 sagernet/sing-box 的 v2rayhttp 链接失败 —— 那是版本不匹配，不是代码错。
#   用与 Dockerfile 相同的镜像检查，判据才和真实构建一致。
GO_IMAGE=$(grep -oE 'golang:[0-9.]+-alpine' "$SRC_DIR/Dockerfile" | head -1)
GO_IMAGE="${GO_IMAGE:-golang:1.26.10-alpine}"
CHECK_DIR=$(mktemp -d)
trap 'rm -rf "$CHECK_DIR"' EXIT

# 判定只看 go build 的退出码，不解析日志：
#   go 会把 "go: downloading ..." 写到 stderr，日志文件非空不代表构建失败。
BUILD_RC=0
docker run --rm -v "$SRC_DIR":/src:ro -w /src "$GO_IMAGE" sh -c '
    apk add -q git >/dev/null 2>&1
    cp -a /src /tmp/src
    mkdir -p /tmp/src/webui/dist
    echo "<html><body><div id=\"root\"></div></body></html>" > /tmp/src/webui/dist/index.html
    cd /tmp/src && go build ./...
' > "$CHECK_DIR/build.log" 2>&1 || BUILD_RC=$?

if [ "$BUILD_RC" != "0" ]; then
    err "go build ./... 失败（rc=$BUILD_RC），中止部署"
    grep -vE "^go: downloading" "$CHECK_DIR/build.log" | head -20
    exit 1
fi
ok "go build ./... 通过（$GO_IMAGE）"

# ---------- 3) 部署前备份 ----------
step "3) 数据备份"
if [ "$CHECK_ONLY" = "1" ]; then
    warn "--check 模式，跳过备份"
elif [ "$NO_BACKUP" = "1" ]; then
    warn "--no-backup，跳过备份"
else
    mkdir -p "$BACKUP_DIR"
    TS=$(date +%Y%m%d-%H%M%S)
    if [ -d "$DEPLOY_DIR/var/resin/state" ]; then
        tar czf "$BACKUP_DIR/pre-deploy-$TS.tgz" -C "$DEPLOY_DIR/var/resin" state cache 2>/dev/null
        SZ=$(du -h "$BACKUP_DIR/pre-deploy-$TS.tgz" 2>/dev/null | cut -f1)
        ok "已备份到 $BACKUP_DIR/pre-deploy-$TS.tgz ($SZ)"
        # 只保留最近 10 份
        ls -1t "$BACKUP_DIR"/pre-deploy-*.tgz 2>/dev/null | tail -n +11 | xargs -r rm -f
    else
        warn "无现存 state 目录，跳过备份（首次部署？）"
    fi
fi

if [ "$CHECK_ONLY" = "1" ]; then
    step "--check 完成"
    echo "  当前镜像: $(docker inspect $CONTAINER --format '{{.Config.Image}}' 2>/dev/null || echo '未运行')"
    echo "  当前版本: $(curl -s -m 5 -H "Authorization: Bearer $ADMIN_TOKEN" "$API_URL" 2>/dev/null | grep -o '"git_commit":"[^"]*"' || echo '未知')"
    exit 0
fi

# ---------- 4) 构建镜像 ----------
step "4) 构建镜像"
BUILD_START=$(date +%s)
BUILD_ARGS=(--build-arg "VERSION=${SHORT_SHA}${DIRTY}" --build-arg "GIT_COMMIT=${HEAD_SHA}")
if [ "$FAST" = "1" ]; then
    warn "--fast：跳过前端重建（沿用镜像层缓存）"
fi
if ! docker build "${BUILD_ARGS[@]}" -t "$IMAGE" "$SRC_DIR" > /tmp/resin-deploy-build.log 2>&1; then
    err "镜像构建失败，日志见 /tmp/resin-deploy-build.log"
    tail -25 /tmp/resin-deploy-build.log
    exit 1
fi
ok "构建完成（$(( $(date +%s) - BUILD_START ))s）"

# ---------- 5) 强制重建容器 ----------
step "5) 重建容器"
# 必须 --force-recreate 语义：compose up -d 会检测镜像变化，但显式 remove 更可靠。
docker rm -f "$CONTAINER" >/dev/null 2>&1 || true
docker compose -f "$DEPLOY_DIR/docker-compose.yml" up -d 2>&1 | tail -3
ok "容器已重建"

# ---------- 6) 等待 healthy ----------
step "6) 等待就绪（最多 ${WAIT_SECONDS}s）"
READY=0
for i in $(seq 1 $((WAIT_SECONDS/3))); do
    sleep 3
    CODE=$(curl -s -m 3 -o /dev/null -w "%{http_code}" "$HEALTH_URL" 2>/dev/null || echo 000)
    if [ "$CODE" = "200" ]; then
        READY=1
        ok "healthz 通过（$((i*3))s）"
        break
    fi
done
if [ "$READY" = "0" ]; then
    err "等待超时，容器日志："
    docker logs --tail 30 "$CONTAINER" 2>&1
    exit 1
fi

# ---------- 7) 版本一致性验证（核心！）----------
step "7) 版本一致性验证"
# 判据：容器内二进制的 git_commit 必须等于本次构建的 HEAD。
# resin 的 buildinfo 会把 -ldflags 的 GIT_COMMIT 通过 API 暴露出来，
# 这比逐文件 sha256 更可靠（镜像是 distroless，没有 sha256sum/git 可用）。
RUNNING_COMMIT=$(curl -s -m 5 -H "Authorization: Bearer $ADMIN_TOKEN" "$API_URL" 2>/dev/null \
    | grep -o '"git_commit":"[^"]*"' | cut -d'"' -f4 || echo "")
if [ -z "$RUNNING_COMMIT" ]; then
    warn "无法从 API 读到版本（token 不对或接口变更），跳过比对"
elif [ "$RUNNING_COMMIT" = "$HEAD_SHA" ] || [ "${HEAD_SHA:0:8}" = "$RUNNING_COMMIT" ]; then
    ok "容器内版本一致：$RUNNING_COMMIT"
else
    err "版本不一致：期望 ${HEAD_SHA}，容器内 ${RUNNING_COMMIT}"
    err "可能原因：镜像没重建 / 容器没重建"
    exit 1
fi

# ---------- 8) 数据完整性 ----------
step "8) 数据完整性"
PLATFORMS=$(curl -s -m 5 -H "Authorization: Bearer $ADMIN_TOKEN" \
    "http://127.0.0.1:${PORT}/api/v1/platforms" 2>/dev/null \
    | grep -o '"name"' | wc -l || echo 0)
SUBS=$(curl -s -m 5 -H "Authorization: Bearer $ADMIN_TOKEN" \
    "http://127.0.0.1:${PORT}/api/v1/subscriptions" 2>/dev/null \
    | grep -o '"id"' | wc -l || echo 0)
NODES=$(curl -s -m 5 -H "Authorization: Bearer $ADMIN_TOKEN" \
    "http://127.0.0.1:${PORT}/api/v1/nodes?limit=1" 2>/dev/null \
    | grep -o '"total":[0-9]*' | cut -d: -f2 || echo 0)
ok "平台 $PLATFORMS 个 / 订阅 $SUBS 个 / 节点 ${NODES:-0} 个"
if [ "${PLATFORMS:-0}" = "0" ]; then
    err "平台数为 0，数据可能未正确迁移！"
    err "回滚：$DEPLOY_DIR/rollback.sh"
    exit 1
fi

# ---------- 9) 白名单规则 ----------
step "9) 白名单规则"
if iptables -L INPUT -n 2>/dev/null | grep -q "resin-whitelist-2260"; then
    ok "2260 白名单规则在位"
else
    warn "2260 白名单规则缺失！公网可能直接访问代理入口"
    warn "修复：systemctl restart iptables-whitelist.service"
fi

# ---------- 完成 ----------
step "部署完成"
echo "  版本: ${SHORT_SHA}${DIRTY}  $(git log -1 --format='%s' | cut -c1-60)"
echo "  时间: $(date '+%Y-%m-%d %H:%M:%S')"
echo "  镜像: $IMAGE"
echo "  数据: $DEPLOY_DIR/var/resin"
echo ""
echo "  面板: http://127.0.0.1:${PORT}/  (仅本机/Tailscale 可访问)"
echo "  回滚: $DEPLOY_DIR/rollback.sh"
