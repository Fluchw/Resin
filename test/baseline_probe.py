#!/usr/bin/env python3
"""
baseline_probe.py — Resin 节点级可用率基线采集

用途
----
对现有（未改造版）Resin 做一次「按节点」的出口可用率采集，用于
「Platform 级二次探测」改造前后的对比基线。

做法
----
1. 走 Admin API 拿节点总数 / 健康节点数 / Default Platform 的可路由节点数。
2. 创建一个**临时平台**（名字带时间戳），regex 过滤器为空 → 视图等价于
   Default（所有健康+有出口 IP+有延迟记录的节点）。
   —— 用临时平台是为了能安全地批量删除 lease，绝不碰线上 Default 的租约。
3. 串行采样 N 轮：每轮用一个全新 account（`bl-<ts>-<i>`）通过该平台发请求，
   粘性 lease 会把它钉在某个节点上；随后用 Admin API 读回 lease 的
   node_hash / egress_ip，于是得到「这个节点」的真实身份。
4. 同一 account 再发第二个目标（gemini），验证粘性：两次必须落在同一节点。
5. 汇总：节点总数、健康数、gstatic 可用率、gemini 可用率、captcha 比例等。
6. 清理：删除临时平台的全部 lease，再删除临时平台。

用法
----
  python3 baseline_probe.py                       # 默认 50 个样本
  python3 baseline_probe.py --samples 100 --out baseline.json
  python3 baseline_probe.py --port 2260 --admin-token saber520 \
      --proxy-token HW... --sleep 0.5

注意
----
* 严格串行 + sleep 限速，避免把 Resin 打挂（节点数 9000+，probe manager 很忙）。
* 需要 curl（走 socks5h，Python 的 requests 默认不解析 socks5h 域名）。
"""

from __future__ import annotations

import argparse
import json
import os
import random
import shutil
import subprocess
import sys
import time
import urllib.error
import urllib.request
from datetime import datetime, timezone

DEFAULT_ADMIN_TOKEN = "saber520"
DEFAULT_PROXY_TOKEN = "HwcpCVvQGMqq6RdJReDnKBK74PIRfO98Sq9ZX3jYb30"
DEFAULT_HOST = "127.0.0.1"
DEFAULT_PORT = 2260

GSTATIC_URL = "https://www.gstatic.com/generate_204"
GEMINI_URL = "https://gemini.google.com/app"


# --------------------------------------------------------------------------
# HTTP 小工具（Admin API，不用第三方依赖）
# --------------------------------------------------------------------------
def api_request(base: str, method: str, path: str, token: str,
                body: dict | None = None, timeout: float = 20.0):
    url = base + path
    data = None
    headers = {"Authorization": "Bearer " + token, "Accept": "application/json"}
    if body is not None:
        data = json.dumps(body).encode()
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read()
            if not raw:
                return resp.status, None
            return resp.status, json.loads(raw)
    except urllib.error.HTTPError as exc:
        raw = exc.read()
        try:
            payload = json.loads(raw)
        except Exception:
            payload = raw.decode("utf-8", "replace")
        return exc.code, payload


def get_json(base, path, token, timeout=20.0):
    status, payload = api_request(base, "GET", path, token, timeout=timeout)
    if status >= 300:
        raise RuntimeError(f"GET {path} -> HTTP {status}: {payload}")
    return payload


# --------------------------------------------------------------------------
# 通过代理发一次真实请求（curl，socks5h 支持远端 DNS）
# --------------------------------------------------------------------------
CURL_EXIT_MEANING = {
    5: "proxy_resolve_failed",
    6: "dns_failed",
    7: "connect_failed",
    28: "timeout",
    35: "tls_handshake_failed",
    52: "empty_reply",
    55: "send_error",
    56: "recv_error",
    60: "tls_cert_failed",
    97: "proxy_handshake_failed",
}


def proxy_curl(proxy_url: str, target: str, max_time: float, extra_args=None):
    """返回 dict(code, curl_exit, error_kind, time_total_s, location, captcha)。"""
    if not shutil.which("curl"):
        raise RuntimeError("curl 未安装，无法通过 socks5h 代理探测")
    cmd = [
        "curl", "-s", "-o", "/dev/null",
        "-D", "-",  # 把响应头写 stdout，便于识别 google captcha 跳转
        "--max-time", str(max_time),
        "--connect-timeout", str(min(10.0, max_time)),
        "-x", proxy_url,
        "-w", json.dumps({
            "code": "%{http_code}",
            "time_total": "%{time_total}",
            "err": "",
        }),
        target,
    ]
    if extra_args:
        cmd[1:1] = extra_args
    started = time.time()
    proc = subprocess.run(cmd, capture_output=True, text=True, timeout=max_time + 15)
    elapsed = round(time.time() - started, 3)
    out = proc.stdout or ""
    meta = {}
    # 最后一行是 -w 输出的 JSON
    lines = out.rstrip("\n").split("\n")
    if lines:
        try:
            meta = json.loads(lines[-1])
        except Exception:
            meta = {}
    header_blob = "\n".join(lines[:-1])
    code = 0
    try:
        code = int(meta.get("code") or 0)
    except ValueError:
        code = 0
    location = ""
    for line in header_blob.split("\n"):
        low = line.lower()
        if low.startswith("location:"):
            location = line.split(":", 1)[1].strip()
            break
    captcha = "/sorry/" in location or "google.com/sorry" in location
    return {
        "target": target,
        "code": code,
        "curl_exit": proc.returncode,
        "error_kind": CURL_EXIT_MEANING.get(proc.returncode, "" if proc.returncode == 0 else f"curl_{proc.returncode}"),
        "time_total_s": float(meta.get("time_total") or elapsed),
        "location": location[:160],
        "captcha": captcha,
        "error": proc.stderr.strip()[:200] if proc.returncode != 0 else "",
    }


# --------------------------------------------------------------------------
# 采样主流程
# --------------------------------------------------------------------------
def main() -> int:
    ap = argparse.ArgumentParser(description="Resin 节点可用率基线采集")
    ap.add_argument("--host", default=os.environ.get("RESIN_HOST", DEFAULT_HOST))
    ap.add_argument("--port", type=int, default=int(os.environ.get("RESIN_PORT", DEFAULT_PORT)))
    ap.add_argument("--admin-token", default=os.environ.get("RESIN_ADMIN_TOKEN", DEFAULT_ADMIN_TOKEN))
    ap.add_argument("--proxy-token", default=os.environ.get("RESIN_PROXY_TOKEN", DEFAULT_PROXY_TOKEN))
    ap.add_argument("--samples", type=int, default=50, help="采样账户数（每个账户=一个节点样本）")
    ap.add_argument("--sleep", type=float, default=0.5, help="每轮之间的 sleep 秒数（限速）")
    ap.add_argument("--gstatic-max-time", type=float, default=15.0)
    ap.add_argument("--gemini-max-time", type=float, default=30.0)
    ap.add_argument("--gstatic-url", default=GSTATIC_URL)
    ap.add_argument("--gemini-url", default=GEMINI_URL)
    ap.add_argument("--out", default=os.path.join(os.path.dirname(os.path.abspath(__file__)), "baseline.json"))
    ap.add_argument("--keep-platform", action="store_true", help="调试用：不删除临时平台")
    ap.add_argument("--seed", type=int, default=None, help="保留参数（采样按账户序号，不随机）")
    args = ap.parse_args()

    base = f"http://{args.host}:{args.port}"
    admin = args.admin_token
    proxy_url = (f"socks5h://Default.placeholder:{args.proxy_token}"
                 f"@{args.host}:{args.port}")
    started_at = datetime.now(timezone.utc)
    ts = int(time.time())

    result = {
        "schema": "resin-baseline/v1",
        "collected_at": started_at.isoformat(),
        "resin": {"host": args.host, "port": args.port},
        "targets": {"gstatic": args.gstatic_url, "gemini": args.gemini_url},
        "params": {"samples": args.samples, "sleep_s": args.sleep,
                   "gstatic_max_time_s": args.gstatic_max_time,
                   "gemini_max_time_s": args.gemini_max_time},
        "inventory": {},
        "config": {},
        "samples": [],
        "summary": {},
        "cleanup": {},
    }

    log = lambda msg: print(f"[{datetime.now(timezone.utc).strftime('%H:%M:%S')}] {msg}", flush=True)

    # ---- 0. 基线盘点 ----
    try:
        info = get_json(base, "/api/v1/system/info", admin)
        result["resin"]["version"] = info.get("version")
        result["resin"]["git_commit"] = info.get("git_commit")
        result["resin"]["started_at"] = info.get("started_at")
    except Exception as exc:  # noqa: BLE001
        log(f"WARN 读 system/info 失败: {exc}")

    def node_total(query=""):
        status, payload = api_request(base, "GET", "/api/v1/nodes?limit=1&offset=0" + query, admin)
        if status >= 300:
            raise RuntimeError(f"GET /api/v1/nodes -> {status}: {payload}")
        return payload

    try:
        all_nodes = node_total()
        healthy = node_total("&enabled=true&has_outbound=true&circuit_open=false")
        result["inventory"] = {
            "total_nodes": all_nodes.get("total", 0),
            "healthy_nodes": healthy.get("total", 0),
            "unique_egress_ips": all_nodes.get("unique_egress_ips", 0),
            "unique_healthy_egress_ips": healthy.get("unique_healthy_egress_ips", 0),
        }
        log(f"盘点: 总节点={result['inventory']['total_nodes']} "
            f"健康={result['inventory']['healthy_nodes']} "
            f"健康出口IP={result['inventory']['unique_healthy_egress_ips']}")
    except Exception as exc:  # noqa: BLE001
        log(f"ERROR 盘点失败: {exc}")

    try:
        cfg = get_json(base, "/api/v1/system/config", admin)
        result["config"] = {
            "latency_test_url": cfg.get("latency_test_url"),
            "latency_authorities": cfg.get("latency_authorities"),
            "max_latency_test_interval": cfg.get("max_latency_test_interval"),
            "max_egress_test_interval": cfg.get("max_egress_test_interval"),
        }
    except Exception as exc:  # noqa: BLE001
        log(f"WARN 读 system/config 失败: {exc}")

    # ---- 1. 建临时平台 ----
    plat_name = f"bl-probe-{ts}"
    status, plat = api_request(base, "POST", "/api/v1/platforms", admin,
                               {"name": plat_name})
    if status >= 300:
        log(f"ERROR 创建临时平台失败 HTTP {status}: {plat}")
        return 2
    plat_id = plat["id"]
    log(f"临时平台 {plat_name} id={plat_id} routable={plat.get('routable_node_count')}")
    result["platform"] = {"id": plat_id, "name": plat_name,
                          "routable_node_count": plat.get("routable_node_count"),
                          "regex_filters": plat.get("regex_filters")}

    samples = result["samples"]
    exit_code = 0
    try:
        for i in range(args.samples):
            account = f"bl-{ts}-{i}"
            proxy = f"socks5h://{plat_name}.{account}:{args.proxy_token}@{args.host}:{args.port}"
            rec = {"index": i, "account": account}

            # (a) 第一个目标：gstatic（这一步会创建粘性 lease）
            g = proxy_curl(proxy, args.gstatic_url, args.gstatic_max_time)
            rec["gstatic"] = g

            # (b) 读回 lease → 得到这次请求实际落在哪个节点
            node_hash = egress_ip = node_tag = ""
            try:
                status, lease = api_request(
                    base, "GET", f"/api/v1/platforms/{plat_id}/leases/{account}", admin)
                if status == 200 and lease:
                    node_hash = lease.get("node_hash", "")
                    egress_ip = lease.get("egress_ip", "")
                    node_tag = lease.get("node_tag", "")
            except Exception as exc:  # noqa: BLE001
                rec["lease_error"] = str(exc)[:200]
            rec["node_hash"] = node_hash
            rec["egress_ip"] = egress_ip
            rec["node_tag"] = node_tag

            # (b2) 若 gstatic 不通但有节点身份，用 Resin 自己的节点级探针交叉核对。
            #      这能区分「节点本身挂了」和「节点能通 gstatic 但实际目标不通」，
            #      后者正是「Platform 级二次探测」要解决的问题。
            if not g["code"] and node_hash:
                try:
                    st, lat = api_request(
                        base, "POST", f"/api/v1/nodes/{node_hash}/actions/probe-latency",
                        admin, timeout=45.0)
                    rec["node_probe_latency"] = (
                        {"ok": True, "latency_ms": lat.get("latency_ewma_ms")}
                        if st < 300 else {"ok": False, "status": st, "error": lat})
                except Exception as exc:  # noqa: BLE001
                    rec["node_probe_latency"] = {"ok": False, "error": str(exc)[:160]}

            # (c) 第二个目标：gemini（同一 account，验证粘性）
            gm = proxy_curl(proxy, args.gemini_url, args.gemini_max_time)
            rec["gemini"] = gm

            # (d) 粘性校验：第二个请求后 lease 是否仍是同一节点
            sticky_ok = None
            try:
                status, lease2 = api_request(
                    base, "GET", f"/api/v1/platforms/{plat_id}/leases/{account}", admin)
                if status == 200 and lease2:
                    sticky_ok = (lease2.get("node_hash") == node_hash)
            except Exception:  # noqa: BLE001
                pass
            rec["sticky_same_node"] = sticky_ok

            # (e) 判定
            g_ok = g["code"] == 204
            gm_usable = gm["code"] > 0 and not gm["captcha"]
            rec["gstatic_ok"] = g_ok
            rec["gemini_usable"] = gm_usable
            rec["gemini_clean_200"] = gm["code"] == 200
            rec["gemini_captcha"] = gm["captcha"]
            samples.append(rec)

            log(f"[{i + 1}/{args.samples}] node={node_hash[:12] or '-'} "
                f"ip={egress_ip or '-':<16} gstatic={g['code'] or 'ERR'} "
                f"({g['time_total_s']:.1f}s) gemini={gm['code'] or 'ERR'} "
                f"({gm['time_total_s']:.1f}s){' CAPTCHA' if gm['captcha'] else ''}"
                f"{'' if sticky_ok is not False else ' STICKY-MISMATCH'}")

            if i + 1 < args.samples:
                time.sleep(max(0.0, args.sleep))
    finally:
        # ---- 2. 汇总 ----
        n = len(samples)
        distinct_nodes = len({s["node_hash"] for s in samples if s["node_hash"]})
        g_ok = sum(1 for s in samples if s.get("gstatic_ok"))
        gm_ok = sum(1 for s in samples if s.get("gemini_usable"))
        gm_200 = sum(1 for s in samples if s.get("gemini_clean_200"))
        gm_captcha = sum(1 for s in samples if s.get("gemini_captcha"))
        both = sum(1 for s in samples if s.get("gstatic_ok") and s.get("gemini_usable"))
        g_ok_gm_bad = sum(1 for s in samples if s.get("gstatic_ok") and not s.get("gemini_usable"))
        g_bad_gm_ok = sum(1 for s in samples if not s.get("gstatic_ok") and s.get("gemini_usable"))
        both_bad = sum(1 for s in samples if not s.get("gstatic_ok") and not s.get("gemini_usable"))
        g_lat = [s["gstatic"]["time_total_s"] for s in samples if s.get("gstatic_ok")]
        gm_lat = [s["gemini"]["time_total_s"] for s in samples if s.get("gemini_usable")]
        sticky_mismatch = sum(1 for s in samples if s.get("sticky_same_node") is False)

        # 节点级探针（Resin 自己的 latency 探针）与真实目标可用性的分歧。
        probed = [s for s in samples if s.get("node_probe_latency")]
        node_probe_ok = sum(1 for s in probed if s["node_probe_latency"].get("ok"))

        # 失败归因分布
        def err_kinds(key):
            out = {}
            for s in samples:
                if s.get(key, {}).get("code"):
                    continue
                kind = s.get(key, {}).get("error_kind") or "unknown"
                out[kind] = out.get(kind, 0) + 1
            return out

        def pct(part, total):
            return round(100.0 * part / total, 1) if total else 0.0

        def med(xs):
            xs = sorted(xs)
            return round(xs[len(xs) // 2], 3) if xs else None

        result["summary"] = {
            "evaluated": n,
            "distinct_nodes": distinct_nodes,
            "gstatic_ok": g_ok,
            "gstatic_ok_rate_pct": pct(g_ok, n),
            "gemini_usable": gm_ok,
            "gemini_usable_rate_pct": pct(gm_ok, n),
            "gemini_clean_200": gm_200,
            "gemini_clean_200_rate_pct": pct(gm_200, n),
            "gemini_captcha": gm_captcha,
            "gemini_captcha_rate_pct": pct(gm_captcha, n),
            "both_ok": both,
            "gstatic_ok_gemini_bad": g_ok_gm_bad,
            "gstatic_bad_gemini_ok": g_bad_gm_ok,
            "both_bad": both_bad,
            "sticky_mismatch": sticky_mismatch,
            "node_probe_crosscheck": {
                "sampled": len(probed),
                "node_probe_ok": node_probe_ok,
                "note": ("对 gstatic 失败的样本，另行调用 Resin 节点级 probe-latency 交叉核对；"
                         "node_probe_ok 高而 gstatic_ok 低 = 节点级探针通过但真实目标不通，"
                         "即 Platform 级二次探测要覆盖的盲区"),
            },
            "gstatic_failure_kinds": err_kinds("gstatic"),
            "gemini_failure_kinds": err_kinds("gemini"),
            "gstatic_median_latency_s": med(g_lat),
            "gemini_median_latency_s": med(gm_lat),
            "gap_gemini_minus_gstatic_pct_points": round(pct(gm_ok, n) - pct(g_ok, n), 1),
        }
        result["finished_at"] = datetime.now(timezone.utc).isoformat()
        result["elapsed_s"] = round(
            (datetime.now(timezone.utc) - started_at).total_seconds(), 1)

        os.makedirs(os.path.dirname(os.path.abspath(args.out)), exist_ok=True)
        with open(args.out, "w", encoding="utf-8") as fh:
            json.dump(result, fh, ensure_ascii=False, indent=2)
        log(f"已写出 {args.out}")

        # ---- 3. 清理 ----
        cleanup = {"leases_deleted": None, "platform_deleted": False}
        try:
            st, payload = api_request(base, "DELETE",
                                      f"/api/v1/platforms/{plat_id}/leases", admin)
            cleanup["leases_deleted"] = st < 300
            cleanup["leases_status"] = st
        except Exception as exc:  # noqa: BLE001
            cleanup["leases_error"] = str(exc)[:200]
        if not args.keep_platform:
            try:
                st, payload = api_request(base, "DELETE", f"/api/v1/platforms/{plat_id}", admin)
                cleanup["platform_deleted"] = st < 300 or st == 404
                cleanup["platform_status"] = st
            except Exception as exc:  # noqa: BLE001
                cleanup["platform_error"] = str(exc)[:200]
        result["cleanup"] = cleanup
        result["finished_at"] = datetime.now(timezone.utc).isoformat()
        with open(args.out, "w", encoding="utf-8") as fh:
            json.dump(result, fh, ensure_ascii=False, indent=2)
        log(f"清理: {cleanup}")

        s = result["summary"]
        print("\n===== BASELINE SUMMARY =====")
        print(f"节点总数        : {result['inventory'].get('total_nodes')}")
        print(f"健康节点数      : {result['inventory'].get('healthy_nodes')}")
        print(f"健康出口 IP 数  : {result['inventory'].get('unique_healthy_egress_ips')}")
        print(f"Default 可路由  : {result.get('platform', {}).get('routable_node_count')}")
        print(f"采样(账户/节点) : {s['evaluated']} 轮 / {s['distinct_nodes']} 个不同节点")
        print(f"gstatic 可用率  : {s['gstatic_ok_rate_pct']}%  ({s['gstatic_ok']}/{s['evaluated']})")
        print(f"gemini 可用率   : {s['gemini_usable_rate_pct']}%  ({s['gemini_usable']}/{s['evaluated']})"
              f"   [captcha {s['gemini_captcha_rate_pct']}%]")
        print(f"四象限          : 双通 {s['both_ok']} | g通g-bad {s['gstatic_ok_gemini_bad']} | "
              f"g-bad-g通 {s['gstatic_bad_gemini_ok']} | 双挂 {s['both_bad']}")
        print(f"延迟中位数      : gstatic {s['gstatic_median_latency_s']}s / "
              f"gemini {s['gemini_median_latency_s']}s")
        xc = s["node_probe_crosscheck"]
        if xc["sampled"]:
            print(f"节点探针交叉核对: gstatic 失败的 {xc['sampled']} 个样本中，"
                  f"Resin 节点级探针通过 {xc['node_probe_ok']} 个")
        if s["gstatic_failure_kinds"]:
            print(f"gstatic 失败归因 : {s['gstatic_failure_kinds']}")
        if s["gemini_failure_kinds"]:
            print(f"gemini 失败归因  : {s['gemini_failure_kinds']}")
        print(f"耗时            : {result['elapsed_s']}s")
        print("============================\n")

    return exit_code


if __name__ == "__main__":
    sys.exit(main())
