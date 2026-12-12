#!/usr/bin/env python3
"""按 Resin 平台的可用节点数自动调整 gemini-web2api 的限流参数。

## 为什么需要

gemini-web2api 的限流是按「出口 slot」算的，而它连到 Resin 时
只看到**一个** slot（resin-g2a）。于是 per_ip_concurrent=5 / rph=80
就变成了整个池子的总限制 —— 而 Resin 背后其实有几百个节点可用。

手工调不靠谱：节点数随订阅刷新、探测结果、熔断状态一直在变。
这里定期查一次，按可用节点数换算成合适的限额。

## 换算口径

Resin 侧每个节点独立计数（它的被动熔断是按节点算的），所以
「可用节点数」就是可并行的上限来源。保守取：

    per_ip_concurrent = clamp(节点数 / PROBE_PER_NODE, 5, MAX_CONC)
    per_ip_rpm        = clamp(并发 * 6,  30, 1200)
    per_ip_rph        = clamp(并发 * 120, 80, 20000)

节点数 / PROBE_PER_NODE 的意思是「每 N 个节点才敢多放 1 个并发」，
因为节点质量参差，且 Resin 自身还要用这些节点做主动探测。

## 用法

    python3 auto_concurrency.py                # 跑一次
    python3 auto_concurrency.py --dry-run      # 只打印将要设置的值
    python3 auto_concurrency.py --interval 300 # 常驻，每 300 秒调整一次
"""
from __future__ import annotations

import argparse
import json
import subprocess
import sys
import time
import urllib.error
import urllib.request

# ---------- 配置 ----------
RESIN_API = "http://127.0.0.1:2260"
RESIN_TOKEN = "saber520"
RESIN_PLATFORM = "g2a"

GW2A_API = "http://127.0.0.1:8083"
GW2A_ADMIN_TOKEN = "gw2a-admin-dev"

# 实测数据（2026-12-12，对 g2a 平台直压 gemini.google.com/app）：
#   并发  50 → 成功 41 (82%)
#   并发 100 → 成功 80 (80%)
#   并发 200 → 成功 166 (83%)
#   并发 300 → 成功 229 (76%)
#   并发 500 → 成功 419 (84%)
# 成功率在 80% 上下持平，500 并发也没崩塌 —— 说明节点池（~565）完全撑得住。
# 失败构成里 302 随并发线性增长（被封的节点被选中），这是节点质量问题，
# 不是并发压垮了网关，限流再低也救不了。
#
# 所以并发取「节点数 × 0.5」：留一半余量给 Resin 自己的主动探测
# 和瞬时抖动，同时远高于原先拍脑袋的 nodes/20。
CONC_PER_NODE_RATIO = 0.5
MIN_CONC = 10
MAX_CONC = 500
MIN_RPM = 60
MAX_RPM = 6000
MIN_RPH = 200
MAX_RPH = 100000

COOKIE_JAR: dict[str, str] = {}


def log(msg: str) -> None:
    print(f"[{time.strftime('%H:%M:%S')}] {msg}", flush=True)


def http(method: str, url: str, body: dict | None = None,
         headers: dict | None = None, timeout: int = 15) -> tuple[int, dict | None]:
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(url, data=data, method=method)
    req.add_header("Content-Type", "application/json")
    for k, v in (headers or {}).items():
        req.add_header(k, v)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read()
            return resp.status, (json.loads(raw) if raw else None)
    except urllib.error.HTTPError as e:
        raw = e.read()
        try:
            return e.code, json.loads(raw)
        except Exception:
            return e.code, None
    except Exception as e:
        return 0, {"error": str(e)}


def resin_platform_nodes() -> int | None:
    """返回 g2a 平台当前可路由节点数，失败返回 None。"""
    code, data = http(
        "GET", f"{RESIN_API}/api/v1/platforms",
        headers={"Authorization": f"Bearer {RESIN_TOKEN}"},
    )
    if code != 200 or not data:
        log(f"查询 Resin 平台失败: HTTP {code} {data}")
        return None
    for p in data.get("items", []):
        if p.get("name") == RESIN_PLATFORM:
            n = p.get("routable_node_count")
            return int(n) if isinstance(n, int) else 0
    log(f"Resin 里没有名为 {RESIN_PLATFORM} 的平台")
    return None


def gw2a_login() -> bool:
    code, data = http(
        "POST", f"{GW2A_API}/admin/api/login",
        body={"token": GW2A_ADMIN_TOKEN},
    )
    if code != 200:
        log(f"gw2a 登录失败: HTTP {code} {data}")
        return False
    # 从响应里拿 session cookie
    req = urllib.request.Request(f"{GW2A_API}/admin/api/login",
                                 data=json.dumps({"token": GW2A_ADMIN_TOKEN}).encode(),
                                 method="POST")
    req.add_header("Content-Type", "application/json")
    with urllib.request.urlopen(req, timeout=15) as resp:
        for h in resp.headers.get_all("Set-Cookie") or []:
            name, _, rest = h.partition("=")
            COOKIE_JAR[name.strip()] = rest.split(";")[0]
    return bool(COOKIE_JAR)


def gw2a_cookie_header() -> str:
    return "; ".join(f"{k}={v}" for k, v in COOKIE_JAR.items())


def gw2a_get_config() -> dict | None:
    code, data = http("GET", f"{GW2A_API}/admin/api/config",
                      headers={"Cookie": gw2a_cookie_header()})
    if code != 200 or not data:
        log(f"读取 gw2a 配置失败: HTTP {code}")
        return None
    return data.get("config")


def gw2a_put_config(cfg: dict) -> bool:
    code, _ = http("PUT", f"{GW2A_API}/admin/api/config",
                   body=cfg, headers={"Cookie": gw2a_cookie_header()})
    if code != 200:
        log(f"写入 gw2a 配置失败: HTTP {code}")
        return False
    return True


def clamp(v: int, lo: int, hi: int) -> int:
    return max(lo, min(hi, v))


def desired_limits(nodes: int) -> tuple[int, int, int]:
    """按可用节点数换算限额。

    concurrent: 节点数的一半（实测 500 并发仍 84% 成功，取一半是保守留白）
    rpm:        并发 × 6  （一个并发槽每分钟最多周转 6 次，实测单请求 1-3s）
    rph:        并发 × 120（= 每分钟转 2 次持续一小时，远低于实测承受力）
    """
    conc = clamp(int(nodes * CONC_PER_NODE_RATIO), MIN_CONC, MAX_CONC)
    rpm = clamp(conc * 6, MIN_RPM, MAX_RPM)
    rph = clamp(conc * 120, MIN_RPH, MAX_RPH)
    return conc, rpm, rph


def apply_once(dry_run: bool = False) -> bool:
    nodes = resin_platform_nodes()
    if nodes is None:
        return False
    if nodes == 0:
        log("g2a 平台当前 0 个可路由节点，跳过调整（避免把限额压到最低）")
        return False

    conc, rpm, rph = desired_limits(nodes)

    if not gw2a_login():
        return False
    cfg = gw2a_get_config()
    if cfg is None:
        return False

    cur = (cfg.get("per_ip_concurrent"), cfg.get("per_ip_rpm"), cfg.get("per_ip_rph"))
    want = (conc, rpm, rph)
    if cur == want:
        log(f"无需调整（节点 {nodes}，限额已是 并发={conc} rpm={rpm} rph={rph}）")
        return True

    log(f"节点 {nodes} → 限额 {cur} → {want}")
    if dry_run:
        log("--dry-run，未写入")
        return True

    cfg["per_ip_concurrent"] = conc
    cfg["per_ip_rpm"] = rpm
    cfg["per_ip_rph"] = rph
    if not gw2a_put_config(cfg):
        return False
    log("已应用")
    return True


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--dry-run", action="store_true", help="只打印，不写入")
    ap.add_argument("--interval", type=int, default=0,
                    help="常驻模式：每 N 秒调整一次（0 = 只跑一次）")
    args = ap.parse_args()

    if args.interval <= 0:
        return 0 if apply_once(args.dry_run) else 1

    log(f"常驻模式，每 {args.interval}s 调整一次（Ctrl-C 退出）")
    while True:
        try:
            apply_once(args.dry_run)
        except Exception as e:
            log(f"本轮异常（继续下一轮）: {e}")
        time.sleep(args.interval)


if __name__ == "__main__":
    sys.exit(main())
