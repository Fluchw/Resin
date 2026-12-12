#!/usr/bin/env bash
# 把 resin 从旧部署（flick2api compose + ghcr 镜像）切到新部署（/opt/resin-deploy + resin:custom）。
#
#   ./switch.sh                 # 正常切换
#   ./switch.sh --keep-old-data # 迁数据时保留目标已有文件而不询问（等价 migrate --force）
#
# 需要 root（docker + chown）。**切换窗口内 2260 会短暂不可用**（旧容器停 → 新容器起），
# 大约 5~20 秒；flick2api 侧接入方需能容忍这段时间的重连。
#
# 失败时脚本会打印回滚指引，但不自动回滚 —— 由人决定（数据也可能已被迁移）。
set -euo pipefail

DOCKER_CONFIG="${DOCKER_CONFIG:-/tmp/.dockercfg-module}"
export DOCKER_CONFIG

DEPLOY_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
COMPOSE="$DEPLOY_DIR/docker-compose.yml"
OLD_COMPOSE="/opt/flick2api/docker-compose.resin.yml"
SERVICE="resin"
CONTAINER="resin"
PORT="2260"
HEALTH_URL="http://127.0.0.1:$PORT/healthz"
WAIT_SECONDS=60

MIGRATE_ARGS=()
for arg in "$@"; do
  case "$arg" in
    --keep-old-data) MIGRATE_ARGS+=(--force) ;;
    -h|--help) sed -n '2,9p' "$0"; exit 0 ;;
    *) echo "未知参数: $arg" >&2; exit 2 ;;
  esac
done

step()  { printf '\n\033[1;36m== %s ==\033[0m\n' "$*"; }
ok()    { printf '\033[32m   ✔ %s\033[0m\n' "$*"; }
warn()  { printf '\033[33m   ! %s\033[0m\n' "$*"; }
fail()  { printf '\033[31m   ✘ %s\033[0m\n' "$*" >&2; }

rollback_hint() {
  cat >&2 <<EOF

────────────────────────────────────────────────────────────
切换失败。回滚到旧部署：

  $DEPLOY_DIR/rollback.sh

（手工最小恢复：）
  docker rm -f $CONTAINER
  docker compose -f $OLD_COMPOSE up -d $SERVICE
  curl -s $HEALTH_URL          # 期望 ok

旧数据仍在 /opt/flick2api/var/resin/（migrate-data.sh 只复制不删除），
所以回滚不需要解压备份。
────────────────────────────────────────────────────────────
EOF
}

trap 'fail "第 $LINENO 行失败：$BASH_COMMAND"; rollback_hint' ERR

[ "$(id -u)" -eq 0 ] || { echo "需要 root 执行" >&2; exit 1; }
[ -f "$COMPOSE" ] || { echo "缺少 $COMPOSE" >&2; exit 1; }
[ -x "$DEPLOY_DIR/migrate-data.sh" ] || { echo "缺少可执行的 $DEPLOY_DIR/migrate-data.sh" >&2; exit 1; }

# ---- 0. 预检 --------------------------------------------------------------
step "0/5 预检"
if ! docker image inspect resin:custom >/dev/null 2>&1; then
  fail "镜像 resin:custom 不存在。先构建：docker build -t resin:custom /opt/resin-src"
  exit 1
fi
ok "镜像 resin:custom 存在"

if ss -ltnp 2>/dev/null | grep -q ":$PORT "; then
  holder="$(ss -ltnp 2>/dev/null | grep ":$PORT " | head -1)"
  case "$holder" in
    *resin*) ok "端口 $PORT 由现有 resin 占用（预期，接下来会停掉它）" ;;
    *) fail "端口 $PORT 被别的进程占用：$holder"; exit 1 ;;
  esac
else
  ok "端口 $PORT 当前空闲"
fi

# ---- 1. 停并删除旧容器 ----------------------------------------------------
step "1/5 停止并删除旧容器"
if docker inspect "$CONTAINER" >/dev/null 2>&1; then
  old_image="$(docker inspect -f '{{.Config.Image}}' "$CONTAINER")"
  old_project="$(docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' "$CONTAINER" 2>/dev/null || true)"
  warn "现有容器镜像=$old_image  compose项目=${old_project:-<none>}"
  # 用 docker rm -f 而不是 docker compose down：旧容器属于 flick2api 项目，
  # compose down 会把同项目其它服务（panel/worker/…）一起带走。
  docker rm -f "$CONTAINER"
  ok "已删除旧容器 $CONTAINER"
else
  ok "没有名为 $CONTAINER 的旧容器"
fi

if ss -ltnp 2>/dev/null | grep -q ":$PORT "; then
  fail "旧容器已删，但端口 $PORT 仍被占用，中止（避免新容器起不来）"
  ss -ltnp 2>/dev/null | grep ":$PORT " || true
  rollback_hint
  exit 1
fi

# ---- 2. 迁移数据 ----------------------------------------------------------
step "2/5 迁移数据（$DEPLOY_DIR/migrate-data.sh ${MIGRATE_ARGS[*]:-}）"
"$DEPLOY_DIR/migrate-data.sh" "${MIGRATE_ARGS[@]}"
ok "数据迁移完成"

# ---- 3. 启动新容器 --------------------------------------------------------
step "3/5 启动新容器"
docker compose -f "$COMPOSE" up -d --remove-orphans
ok "compose up 已提交"

# ---- 4. 等 healthz --------------------------------------------------------
step "4/5 等待 $HEALTH_URL 通过（最多 ${WAIT_SECONDS}s）"
deadline=$(( $(date +%s) + WAIT_SECONDS ))
healthy=0
while [ "$(date +%s)" -lt "$deadline" ]; do
  if curl -fsS --max-time 3 "$HEALTH_URL" >/dev/null 2>&1; then
    healthy=1; break
  fi
  # 容器已经退出就别再等了
  state="$(docker inspect -f '{{.State.Status}}' "$CONTAINER" 2>/dev/null || echo missing)"
  if [ "$state" = "exited" ] || [ "$state" = "dead" ] || [ "$state" = "missing" ]; then
    fail "容器状态=$state，提前结束等待"
    docker logs --tail 50 "$CONTAINER" 2>&1 || true
    rollback_hint
    exit 1
  fi
  printf '.'
  sleep 3
done
echo
if [ "$healthy" -ne 1 ]; then
  fail "${WAIT_SECONDS}s 内 healthz 未通过"
  docker logs --tail 80 "$CONTAINER" 2>&1 || true
  rollback_hint
  exit 1
fi
ok "healthz 通过：$(curl -fsS --max-time 3 "$HEALTH_URL" | head -c 200)"

# ---- 5. 状态输出 ----------------------------------------------------------
step "5/5 容器状态"
docker ps --filter "name=^${CONTAINER}$" \
  --format 'table {{.Names}}\t{{.Image}}\t{{.Status}}\t{{.Ports}}'
echo
echo "镜像/挂载："
docker inspect "$CONTAINER" --format '  镜像: {{.Config.Image}}
  启动: {{.State.StartedAt}}
  重启策略: {{.HostConfig.RestartPolicy.Name}}'
docker inspect "$CONTAINER" --format '{{range .Mounts}}  {{.Source}} -> {{.Destination}} (rw={{.RW}})
{{end}}'

echo
echo "数据目录："
for s in state cache log; do
  printf '  %-6s %s\n' "$s" "$(du -sh "$DEPLOY_DIR/$s" 2>/dev/null | cut -f1) $(stat -c 'uid=%u gid=%g mode=%a' "$DEPLOY_DIR/$s")"
done

echo
echo "代理连通性自检（走本机 2260，用 Default 平台的账号头）："
curl -s -o /dev/null -w '  healthz HTTP %{http_code}\n' --max-time 5 "$HEALTH_URL" || true

cat <<EOF

────────────────────────────────────────────────────────────
切换完成。后续核对清单：
  1. flick2api 侧接入是否恢复：面板「生成日志」看是否有 proxy 相关报错
  2. Resin 面板：http://127.0.0.1:$PORT/ （Tailscale 内网可访问）
     订阅 residential 是否更新（它依赖本机 2261 的 prx-sub，未随本次切换变动）
  3. 白名单规则无需重放（iptables 按端口 2260 匹配，与镜像无关）
     如担心，复核：/opt/flick2api/deploy/resin-whitelist.sh --check
  4. 确认无误后旧数据可清理（建议先放几天）：
     /opt/flick2api/var/resin/      （94M）
回滚：$DEPLOY_DIR/rollback.sh
────────────────────────────────────────────────────────────
EOF
