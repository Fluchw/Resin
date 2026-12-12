#!/usr/bin/env bash
# 把旧部署的 Resin 数据搬到新部署目录。
#
#   /opt/flick2api/var/resin/{state,cache,log}  ->  /opt/resin-deploy/{state,cache,log}
#
# 前置条件：旧容器已停止（拷贝运行中的 SQLite 会拿到不一致的 db+wal 组合）。
# 本脚本只做「复制」，不删除源目录 —— 旧数据保留原样，切换失败可原路回滚。
#
#   ./migrate-data.sh              # 目标非空时询问
#   ./migrate-data.sh --force      # 目标非空时直接覆盖（rsync 增量）
#   ./migrate-data.sh --dry-run    # 只打印将发生什么
#
set -euo pipefail

DOCKER_CONFIG="${DOCKER_CONFIG:-/tmp/.dockercfg-module}"
export DOCKER_CONFIG

SRC="/opt/flick2api/var/resin"
DST="/opt/resin-deploy"
TARGET_OWNER="100:101"          # dhcpcd:lxd
SECTIONS="state cache log"

FORCE=0
DRY_RUN=0
for arg in "$@"; do
  case "$arg" in
    --force)   FORCE=1 ;;
    --dry-run) DRY_RUN=1 ;;
    -h|--help) sed -n '2,12p' "$0"; exit 0 ;;
    *) echo "未知参数: $arg（可用：--force --dry-run --help）" >&2; exit 2 ;;
  esac
done

say() { printf '\033[1m[migrate]\033[0m %s\n' "$*"; }
die() { printf '\033[31m[migrate] %s\033[0m\n' "$*" >&2; exit 1; }

command -v rsync >/dev/null || die "缺少 rsync"
[ -d "$SRC" ] || die "源目录不存在: $SRC"

# ---- 1. 源必须处于停止状态 ------------------------------------------------
if docker inspect -f '{{.State.Running}}' resin >/dev/null 2>&1; then
  running="$(docker inspect -f '{{.State.Running}}' resin)"
  if [ "$running" = "true" ]; then
    die "容器 resin 仍在运行。SQLite 的 db/wal/shm 在写入中途拷贝会不一致。
   请先停掉旧容器：docker stop resin
   （切换请用 switch.sh，它已包含停容器这一步）"
  fi
else
  say "未发现名为 resin 的容器，按「已停」继续"
fi

# ---- 2. 目标非空检查 ------------------------------------------------------
nonempty=""
for s in $SECTIONS; do
  if [ -d "$DST/$s" ] && [ -n "$(ls -A "$DST/$s" 2>/dev/null)" ]; then
    nonempty="$nonempty $s($(du -sh "$DST/$s" | cut -f1))"
  fi
done

if [ -n "$nonempty" ] && [ "$FORCE" -ne 1 ]; then
  say "目标目录非空：$nonempty"
  if [ "$DRY_RUN" -eq 1 ]; then
    say "--dry-run：将按增量覆盖（需 --force 才会真正执行）"
  else
    read -r -p "继续覆盖？旧文件不会删除，但同名文件会被源覆盖 [y/N] " ans </dev/tty || ans=""
    case "$ans" in
      y|Y) ;;
      *) die "已取消。源目录 $SRC 未被改动。" ;;
    esac
  fi
elif [ -n "$nonempty" ]; then
  say "--force 指定，目标非空也继续：$nonempty"
fi

# ---- 3. 目标目录存在且属主正确 -------------------------------------------
for s in $SECTIONS; do
  [ -d "$DST/$s" ] || die "目标子目录不存在: $DST/$s（应由部署准备阶段创建）"
done

# ---- 4. rsync -a 拷贝（保留 uid/gid/权限/时间戳） ------------------------
for s in $SECTIONS; do
  say "复制 $s: $SRC/$s/ -> $DST/$s/"
  rsync_args=(-a --itemize-changes)
  if [ "$DRY_RUN" -eq 1 ]; then
    rsync_args+=(--dry-run)
  fi
  rsync "${rsync_args[@]}" "$SRC/$s/" "$DST/$s/"
done

if [ "$DRY_RUN" -eq 1 ]; then
  say "--dry-run 结束，未写入任何数据"
  exit 0
fi

# ---- 5. 属主兜底 + 校验 --------------------------------------------------
# rsync -a 以 root 运行时会保留 100:101；这里再兜一次，防止源里个别文件
# 属主异常（比如被人手工 chown 过）。
say "校正属主为 $TARGET_OWNER（state 保持 setgid）"
chown -R "$TARGET_OWNER" "$DST/state" "$DST/cache" "$DST/log"
chmod 2755 "$DST/state"
chmod 755  "$DST/cache" "$DST/log"

say "校验：源与目标文件数"
for s in $SECTIONS; do
  a=$(find "$SRC/$s" -type f | wc -l)
  b=$(find "$DST/$s" -type f | wc -l)
  printf '  %-6s 源=%-4s 目标=%-4s %s\n' "$s" "$a" "$b" \
    "$([ "$b" -ge "$a" ] && echo OK || echo '不一致，请检查')"
done

say "完成。数据已就位："
du -sh "$DST"/state "$DST"/cache "$DST"/log
say "下一步：docker compose -f $DST/docker-compose.yml up -d"
