#!/usr/bin/env bash
# 把 resin 回滚到旧部署：旧 compose（/opt/flick2api/docker-compose.resin.yml）+ ghcr 镜像。
#
#   ./rollback.sh                  # 默认：旧编排 + 旧数据目录（切换前的原样数据，零丢失）
#   ./rollback.sh --keep-data      # 旧镜像，但挂 /opt/resin-deploy 数据（保留新版本跑出来的数据）
#   ./rollback.sh --restore-backup # 强制用 /opt/resin-backup/*.tgz 覆盖旧数据目录后再起
#   ./rollback.sh --list-backups   # 只看有哪些备份
#
# 为什么默认不需要解压备份：
#   migrate-data.sh 只做 rsync 复制，从不删除/修改 /opt/flick2api/var/resin。
#   所以切换完成后，旧数据目录仍然是「旧容器最后一次写入」的完整快照 ——
#   直接把旧 compose 拉起来，就自动回到了切换前。
#
# 什么时候需要其它模式：
#   --keep-data      切换后新版本跑了几天，那几天的数据（会话/订阅/健康状态）也要留。
#                    ⚠ 新版本若升级了 state.db schema，旧版本可能启动失败退出；
#                      看到容器 exited 就改用默认模式。
#   --restore-backup 旧数据目录已损坏/被误删，或有明确的回到更早时点需求。
#                    这会把 /opt/flick2api/var/resin 清空后重解压。
#
# 注意：旧 compose 里还有 prx-sub 服务（2261，住宅订阅静态文件）。本脚本只操作
# resin 一个服务，prx-sub 不受影响；若它也不在运行，另行
#   docker compose -f /opt/flick2api/docker-compose.resin.yml up -d prx-sub
set -euo pipefail

DOCKER_CONFIG="${DOCKER_CONFIG:-/tmp/.dockercfg-module}"
export DOCKER_CONFIG

DEPLOY_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
OLD_COMPOSE="/opt/flick2api/docker-compose.resin.yml"
OLD_DATA="/opt/flick2api/var/resin"
BACKUP_DIR="/opt/resin-backup"
OVERRIDE="$DEPLOY_DIR/docker-compose.rollback-override.yml"
CONTAINER="resin"
PORT="2260"
HEALTH_URL="http://127.0.0.1:$PORT/healthz"
WAIT_SECONDS=60
TARGET_OWNER="100:101"

MODE="old-data"          # old-data | keep-data | restore-backup
for arg in "$@"; do
  case "$arg" in
    --keep-data)      MODE="keep-data" ;;
    --restore-backup) MODE="restore-backup" ;;
    --list-backups)
      ls -la "$BACKUP_DIR"/*.tgz 2>/dev/null || { echo "无备份"; exit 0; }
      exit 0 ;;
    -h|--help) sed -n '2,24p' "$0"; exit 0 ;;
    *) echo "未知参数: $arg（可用：--keep-data --restore-backup --list-backups --help）" >&2; exit 2 ;;
  esac
done

step() { printf '\n\033[1;36m== %s ==\033[0m\n' "$*"; }
ok()   { printf '\033[32m   ✔ %s\033[0m\n' "$*"; }
warn() { printf '\033[33m   ! %s\033[0m\n' "$*"; }
fail() { printf '\033[31m   ✘ %s\033[0m\n' "$*" >&2; }

[ "$(id -u)" -eq 0 ] || { echo "需要 root 执行" >&2; exit 1; }
[ -f "$OLD_COMPOSE" ] || { echo "缺少旧编排文件 $OLD_COMPOSE" >&2; exit 1; }

# 旧 compose 用 ${RESIN_ADMIN_TOKEN:?...}，必须显式给 .env，否则变量缺失直接报错。
CA_ENV=()
[ -f /opt/flick2api/.env ] && CA_ENV=(--env-file /opt/flick2api/.env)

# ---- 1. 停新容器 ----------------------------------------------------------
step "1/5 停止并删除新容器"
if docker inspect "$CONTAINER" >/dev/null 2>&1; then
  img="$(docker inspect -f '{{.Config.Image}}' "$CONTAINER")"
  warn "将删除容器（当前镜像=$img）"
  docker rm -f "$CONTAINER"
  ok "已删除 $CONTAINER"
else
  ok "没有名为 $CONTAINER 的容器"
fi

if ss -ltnp 2>/dev/null | grep -q ":$PORT "; then
  fail "端口 $PORT 仍被占用，中止"
  ss -ltnp 2>/dev/null | grep ":$PORT " || true
  exit 1
fi

# ---- 2. 数据准备 ----------------------------------------------------------
case "$MODE" in
  old-data)
    step "2/5 使用旧数据目录（切换前原样，零丢失）"
    if [ ! -f "$OLD_DATA/state/state.db" ]; then
      fail "旧数据目录不完整：缺少 $OLD_DATA/state/state.db"
      echo "   若已被误删，请用：$0 --restore-backup" >&2
      exit 1
    fi
    for s in state cache log; do
      printf '  %-6s %s\n' "$s" "$(du -sh "$OLD_DATA/$s" 2>/dev/null | cut -f1)"
    done
    rm -f "$OVERRIDE"
    COMPOSE_CMD=(docker compose -f "$OLD_COMPOSE" "${CA_ENV[@]}")
    ;;

  keep-data)
    step "2/5 保留新部署数据（--keep-data）"
    warn "旧镜像将挂载 $DEPLOY_DIR/{state,cache,log}"
    warn "若旧版本不认新 schema 而启动失败，请改用默认模式重跑"
    for s in state cache log; do
      [ -d "$DEPLOY_DIR/$s" ] || { fail "缺少 $DEPLOY_DIR/$s"; exit 1; }
      printf '  %-6s %s\n' "$s" "$(du -sh "$DEPLOY_DIR/$s" | cut -f1)"
    done
    cat > "$OVERRIDE" <<EOF
# 自动生成，请勿手改（rollback.sh --keep-data）
services:
  resin:
    image: ghcr.io/resinat/resin:latest
    volumes:
      - $DEPLOY_DIR/state:/var/lib/resin
      - $DEPLOY_DIR/cache:/var/cache/resin
      - $DEPLOY_DIR/log:/var/log/resin
EOF
    ok "已生成 override: $OVERRIDE"
    COMPOSE_CMD=(docker compose -f "$OLD_COMPOSE" -f "$OVERRIDE" "${CA_ENV[@]}")
    ;;

  restore-backup)
    step "2/5 从备份覆盖旧数据目录"
    latest="$(ls -1t "$BACKUP_DIR"/resin-data-*.tgz 2>/dev/null | head -1 || true)"
    [ -n "$latest" ] || { fail "$BACKUP_DIR 下没有 resin-data-*.tgz"; exit 1; }
    warn "使用备份: $latest（$(du -h "$latest" | cut -f1)）"
    read -r -p "将清空 $OLD_DATA/{state,cache,log} 并解压该备份，确认？[y/N] " ans </dev/tty || ans=""
    case "$ans" in y|Y) ;; *) fail "已取消（容器已停，可用默认模式重跑）"; exit 1 ;; esac

    for s in state cache log; do
      mkdir -p "$OLD_DATA/$s"
      find "$OLD_DATA/$s" -mindepth 1 -delete
    done
    # 备份包内有顶层 resin/ 目录 → strip 1 落到 $OLD_DATA/{state,cache,log}
    tar -xzf "$latest" -C "$OLD_DATA" --strip-components=1
    chown -R "$TARGET_OWNER" "$OLD_DATA/state" "$OLD_DATA/cache" "$OLD_DATA/log"
    chmod 2755 "$OLD_DATA/state"
    chmod 755  "$OLD_DATA/cache" "$OLD_DATA/log"
    ok "备份已还原到 $OLD_DATA（属主 $TARGET_OWNER）"
    du -sh "$OLD_DATA"/* || true
    rm -f "$OVERRIDE"
    COMPOSE_CMD=(docker compose -f "$OLD_COMPOSE" "${CA_ENV[@]}")
    ;;
esac

# ---- 3. 起旧镜像 ----------------------------------------------------------
step "3/5 启动旧版本容器"
"${COMPOSE_CMD[@]}" up -d --no-deps resin
ok "up -d 已提交"

# ---- 4. 等 healthz --------------------------------------------------------
step "4/5 等待 $HEALTH_URL（最多 ${WAIT_SECONDS}s）"
deadline=$(( $(date +%s) + WAIT_SECONDS ))
healthy=0
while [ "$(date +%s)" -lt "$deadline" ]; do
  if curl -fsS --max-time 3 "$HEALTH_URL" >/dev/null 2>&1; then healthy=1; break; fi
  state="$(docker inspect -f '{{.State.Status}}' "$CONTAINER" 2>/dev/null || echo missing)"
  if [ "$state" = "exited" ] || [ "$state" = "dead" ] || [ "$state" = "missing" ]; then
    fail "容器状态=$state"
    docker logs --tail 60 "$CONTAINER" 2>&1 || true
    echo
    if [ "$MODE" = "keep-data" ]; then
      echo "很可能是旧版本不认新 schema。改用默认模式（旧数据目录）重试：" >&2
      echo "    $0" >&2
    fi
    exit 1
  fi
  printf '.'; sleep 3
done
echo
if [ "$healthy" -ne 1 ]; then
  fail "${WAIT_SECONDS}s 内 healthz 未通过"
  docker logs --tail 80 "$CONTAINER" 2>&1 || true
  exit 1
fi
ok "healthz 通过：$(curl -fsS --max-time 3 "$HEALTH_URL" | head -c 200)"

# ---- 5. 状态 --------------------------------------------------------------
step "5/5 状态"
docker ps --filter "name=^${CONTAINER}$" \
  --format 'table {{.Names}}\t{{.Image}}\t{{.Status}}'
echo
docker inspect "$CONTAINER" --format '  镜像: {{.Config.Image}}
  compose项目: {{index .Config.Labels "com.docker.compose.project"}}
  编排文件: {{index .Config.Labels "com.docker.compose.project.config_files"}}'
echo
docker inspect "$CONTAINER" --format '{{range .Mounts}}  {{.Source}} -> {{.Destination}}
{{end}}'

echo "回滚完成（旧版本 ghcr.io/resinat/resin:latest，模式=$MODE）。"
echo "新部署目录 $DEPLOY_DIR 与 resin:custom 镜像保留未删，可再次 switch.sh 重试。"
echo "iptables 白名单按端口 2260 匹配，无需重放。"
