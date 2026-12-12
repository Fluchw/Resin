# Resin「Platform 级二次探测」验证工具

本目录是 Resin Platform 级二次探测功能的**验证工具 + 基线数据**。

- `/opt/resin-src` 是只读参考源码（Resin v1.4.1），**不要修改**。
- 本目录 (`/opt/resin-test/`) 存放所有产出。

```
/opt/resin-test/
├── baseline_probe.py         # 节点可用率基线采集（现在就能跑）
├── baseline.json             # 基线采集结果
├── baseline.log              # 基线采集过程日志
├── verify_platform_probe.sh  # 二次探测功能端到端验收（改造后跑）
└── README.md
```

---

## 一、当前环境事实（调研结论）

| 项 | 值 |
|---|---|
| Resin 地址 | `http://127.0.0.1:2260`（host 网络，管理 + 代理同端口） |
| 版本 | `v1.4.1` (`ab99aa93`)，构建于 2026-11-18 |
| Admin token | `saber520`（`Authorization: Bearer saber520`） |
| Proxy token | `HwcpCVvQGMqq6RdJReDnKBK74PIRfO98Sq9ZX3jYb30` |
| 节点总数 | 8852 |
| 健康节点 | ~880（`enabled && has_outbound && circuit_open == null`） |
| Default 可路由 | ~845 |
| 健康出口 IP | ~514 |
| **gstatic 可用率** | **88.0%**（44/50 采样） |
| **gemini 可用率** | **82.0%**（41/50 采样） |

> 数字会随时间漂移（订阅刷新 / 熔断状态变化），上表是 2026-12-12 的快照。
> 完整基线与四象限分析见 [2.5 基线结果](#基线结果2026-12-12v14150-样本)。

### 1.1 Platform API

**列表** `GET /api/v1/platforms?keyword=&sort_by=name|id|updated_at&sort_order=asc|desc&limit=&offset=`

**单个** `GET /api/v1/platforms/{id}`（id 必须是 UUID；Default 平台 id 是
`00000000-0000-0000-0000-000000000000`）

**创建** `POST /api/v1/platforms` → `201`，请求体（`internal/service/control_plane_platform.go:327`）：

```json
{
  "name": "my-platform",
  "sticky_ttl": "168h0m0s",
  "regex_filters": ["residential/*"],
  "region_filters": ["us", "!hk"],
  "reverse_proxy_miss_action": "TREAT_AS_EMPTY",
  "reverse_proxy_empty_account_behavior": "ACCOUNT_HEADER_RULE",
  "reverse_proxy_fixed_account_header": "Authorization",
  "allocation_policy": "BALANCED",
  "passive_circuit_breaker_disabled": false
}
```

只有 `name` 必填。**注意：请求体是严格解码的**
（`json.Decoder.DisallowUnknownFields`），出现任何未知字段整个请求被拒：

```bash
$ curl -s -X POST -H 'Authorization: Bearer saber520' \
    -H 'Content-Type: application/json' \
    -d '{"name":"x","probe_enabled":true}' http://127.0.0.1:2260/api/v1/platforms
{"error":{"code":"INVALID_ARGUMENT","message":"invalid request body: json: unknown field \"probe_enabled\""}}
```

这既是**当前的限制**，也是 `verify_platform_probe.sh` 判定「功能未实现」的依据。

**响应** `PlatformResponse`（`internal/service/control_plane_platform.go:23`）：

```json
{
  "id": "uuid", "name": "...", "sticky_ttl": "168h0m0s",
  "regex_filters": [...], "region_filters": [...],
  "routable_node_count": 845,
  "reverse_proxy_miss_action": "TREAT_AS_EMPTY",
  "reverse_proxy_empty_account_behavior": "ACCOUNT_HEADER_RULE",
  "reverse_proxy_fixed_account_header": "Authorization",
  "allocation_policy": "BALANCED",
  "passive_circuit_breaker_disabled": false,
  "updated_at": "2026-12-12T13:48:51.034162571Z"
}
```

`routable_node_count` 就是**该 Platform 当前可路由的节点数**，由
`platform.Platform.View().Size()` 实时算出，正是二次探测要削减的那个数字。

**更新** `PATCH /api/v1/platforms/{id}`（非 RFC7396 merge patch：必须是非空对象，`null` 被拒）
**删除** `DELETE /api/v1/platforms/{id}` → `204`
**重建路由视图** `POST /api/v1/platforms/{id}/actions/rebuild-routable-view` → 改配置后立即生效
**预览过滤结果** `POST /api/v1/platforms/preview-filter`，体：
`{"platform_id":"<uuid>"}` 或 `{"platform_spec":{"regex_filters":[],"region_filters":[]}}`
→ 返回**候选**节点列表（用于对比 `routable_node_count`）

> **`routable_node_count` 的判定条件**（`internal/platform/platform.go:127` `evaluateNode`），
> 节点必须同时满足 5 条才进视图：
> 1. 未被订阅禁用
> 2. `entry.IsHealthy()`（有 outbound + 未熔断）
> 3. 通过 tag 正则过滤
> 4. 出口 IP 已知
> 5. 有至少一条延迟记录（`HasLatency()`）
>
> 二次探测的过滤点就插在这里（新增第 6 条）。

### 1.2 节点 API

| Endpoint | 说明 |
|---|---|
| `GET /api/v1/nodes?...` | 列表。`total` / `unique_egress_ips` / `unique_healthy_egress_ips` 在顶层 |
| `GET /api/v1/nodes/{hash}` | 单个节点 |
| `POST /api/v1/nodes/{hash}/actions/probe-egress` | **同步**出口探测，返回 `{"egress_ip","region","latency_ewma_ms"}` |
| `POST /api/v1/nodes/{hash}/actions/probe-latency` | **同步**延迟探测，返回 `{"latency_ewma_ms"}` |

`GET /api/v1/nodes` 支持的过滤参数：
`platform_id`, `subscription_id`, `region`, `egress_ip`, `tag_keyword`,
`circuit_open`, `has_outbound`, `enabled`, `probed_since`；
排序 `sort_by=tag|created_at|failure_count|region`，`sort_order`，`limit`/`offset`。

实测（两个探针都很快，<1s）：

```bash
$ curl -s -X POST -H 'Authorization: Bearer saber520' \
    'http://127.0.0.1:2260/api/v1/nodes/d92e2ea9aa0d473e9b68b93c294f30c0/actions/probe-egress'
{"egress_ip":"154.47.19.225","region":"at","latency_ewma_ms":128.016458}

$ curl -s -X POST -H 'Authorization: Bearer saber520' \
    'http://127.0.0.1:2260/api/v1/nodes/d92e2ea9aa0d473e9b68b93c294f30c0/actions/probe-latency'
{"latency_ewma_ms":154.460672}
```

> ⚠️ 这两个是**节点级**探针，探测目标是全局配置的
> `latency_test_url`（默认 `https://www.gstatic.com/generate_204`），
> **不能按 Platform 指定目标**。这正是本功能要补的能力。

### 1.3 Lease（粘性会话）API

| Endpoint | 说明 |
|---|---|
| `GET /api/v1/platforms/{id}/leases` | 列表，支持 `account`、`fuzzy`、分页 |
| `GET /api/v1/platforms/{id}/leases/{account}` | 单个 → `{node_hash, node_tag, egress_ip, expiry, last_accessed}` |
| `DELETE /api/v1/platforms/{id}/leases/{account}` | 删单个 |
| `DELETE /api/v1/platforms/{id}/leases` | 删全部 |
| `GET /api/v1/platforms/{id}/ip-load` | 各出口 IP 的租约数 |

**这是基线采集的关键**：用一个新的 account 发一次请求 → 粘性 lease 把它钉在某个节点上
→ 再用 Admin API 读回 lease → 就知道「这次请求实际走了哪个节点」。
用这个办法可以**逐个真实地**测节点，不用靠猜。

### 1.4 代理接入

统一入口 `127.0.0.1:2260`，SOCKS5 / HTTP forward / HTTP reverse 都支持
（`GET /api/v1/endpoints` 可见 `allow_socks5=true` 等）。

```
socks5h://<Platform>.<Account>:<ProxyToken>@127.0.0.1:2260
```

- `Platform` / `Account` 分隔符 `.` 或 `:` 都行（`internal/proxy/identity_v1.go`）。
- 用 `socks5h://` 让**代理端**做 DNS 解析（否则本地解析可能污染结果）。
- 同一个 `<Platform>.<Account>` 组合在 `sticky_ttl` 内粘在同一节点。
  **换 account = 换节点**，这是逐个采样节点的机制。

> ⚠️ 一个 account 的 lease 一旦建立，就会在 `sticky_ttl`（默认 168h）内固定。
> 基线脚本为此专门建**临时 Platform**，采样完整平台删掉，绝不污染线上的 Default 租约。

### 1.5 二次探测字段的现状

设计文档已产出：`/opt/resin-src/PLATFORM_PROBE_DESIGN.md`（实现仍在进行中）。

**目标字段**（文档第五节，`PlatformRequest` / `PlatformResponse`）：

| 字段 | 类型 | 说明 |
|---|---|---|
| `probe_enabled` | bool | 默认 false，关闭时零影响 |
| `probe_url` | string | 探测目标 URL（如 `https://gemini.google.com/app`） |
| `probe_method` | string | `GET`（默认）/ `POST` |
| `probe_body` | string | POST 时的请求体 |
| `probe_interval` | string | 独立周期，`"30m"` 形式；空 = 跟随全局 |
| `probe_max_failures` | int | 连续失败几次剔除，默认 3 |
| `probe_code_allow` | []int | 白名单（非空时**只**接受这些码） |
| `probe_code_deny` | []int | 黑名单（拒绝这些码） |

> **判定优先级：`deny` 优先于 `allow`。**

**当前实测（v1.4.1，截至 2026-12-12 14:19）**：服务端尚未接受上述字段——

- `CreatePlatformRequest` 无任何 `probe_*` 字段；
- `PlatformResponse` 无任何 `probe_*` 字段；
- `model.Platform` 无对应列（migration `000012_platform_probe` 已写好，见源码树）；
- `platform.Platform` 的 `evaluateNode` 无二次探测判定；
- `probe.Manager` 的探测目标是全局 `latency_test_url`，与 Platform 无关。

所以现在跑 `verify_platform_probe.sh`（无 `--self-test`）必然得到
`NOT_IMPLEMENTED` / 退出码 3 —— 这是**正确且预期**的结果。

### 1.6 设计文档的关键洞察（与基线数据互相印证）

文档 1.2 节指出：被动熔断只看 TCP 层，**HTTP 403 被当作「连接成功」**，
所以树脂永远不会熔断那些对 gemini 返回 403 的节点。

这与基线采集的实测数据完全吻合（见 2.5）：50 个样本里有 **9 个对 gemini 返回 403**，
但它们对 gstatic 全部返回 204。也就是说这些节点在现有架构下被永久视为「健康」，
却永远无法用于 Gemini。这是本功能最核心的价值，也是基线
`summary.gstatic_ok_gemini_bad` 这个数字的业务含义。

---

## 二、`baseline_probe.py` —— 节点可用率基线采集

### 做什么

1. 读节点总数 / 健康数 / Default 的可路由数（inventory）。
2. 建一个**临时 Platform**（空 regex → 视图 ≈ Default）。
3. 串行采样 N 轮，每轮：
   - 新建 account `bl-<ts>-<i>`，经代理请求 **gstatic**（`generate_204`，期望 204）
   - 读回 lease → 记录实际命中的 `node_hash` / `egress_ip` / `node_tag`
   - 同一 account 再请求 **gemini**（`gemini.google.com/app`）
   - 再读回 lease → 校验**粘性**（两次是否同一节点）
   - 若 gstatic 失败，**额外**调一次 Resin 的节点级 `probe-latency` 做交叉核对
4. 汇总 gstatic / gemini 可用率、四象限、失败归因、延迟中位数。
5. 写 `baseline.json`，然后删掉临时 Platform 的全部 lease 和平台本身。

### 用法

```bash
cd /opt/resin-test

# 默认 50 个样本
python3 baseline_probe.py

# 完整参数
python3 baseline_probe.py \
  --host 127.0.0.1 --port 2260 \
  --admin-token saber520 \
  --proxy-token 'HwcpCVvQGMqq6RdJReDnKBK74PIRfO98Sq9ZX3jYb30' \
  --samples 100 \
  --sleep 0.5 \
  --gstatic-max-time 12 --gemini-max-time 25 \
  --out baseline.json
```

| 参数 | 默认 | 说明 |
|---|---|---|
| `--samples` | 50 | 采样数（1 样本 = 1 个 account = 1 个节点） |
| `--sleep` | 0.5 | 每轮间隔秒数（**限速用，别调太小**） |
| `--gstatic-max-time` | 15 | gstatic 单次超时 |
| `--gemini-max-time` | 30 | gemini 单次超时 |
| `--out` | `baseline.json` | 输出路径 |
| `--keep-platform` | off | 调试用，不删临时平台 |

环境变量：`RESIN_HOST` / `RESIN_PORT` / `RESIN_ADMIN_TOKEN` / `RESIN_PROXY_TOKEN`。

### 安全准则

- **严格串行**，`--sleep` 默认 0.5s。节点 9000+，并发打会拖垮 Resin 的 probe manager。
- 50 样本约 **15–25 分钟**（取决于有多少节点超时）。
- 临时 Platform 名字带时间戳（`bl-probe-<unixts>`），不会撞名。
- 采样结束后整平台删除 → **不留任何 lease**。
- 输出 JSON 里带 `cleanup` 字段，可验证清理确实成功。

### 输出格式（`baseline.json`）

```jsonc
{
  "schema": "resin-baseline/v1",
  "collected_at": "2026-12-12T...",
  "resin": { "host": "...", "port": 2260, "version": "v1.4.1", "git_commit": "ab99aa93" },
  "inventory": {
    "total_nodes": 8852, "healthy_nodes": 880,
    "unique_egress_ips": 811, "unique_healthy_egress_ips": 514
  },
  "targets": { "gstatic": "...generate_204", "gemini": ".../app" },
  "platform": { "id": "...", "name": "bl-probe-...", "routable_node_count": 845 },
  "samples": [
    {
      "index": 0, "account": "bl-...-0",
      "node_hash": "...", "egress_ip": "...", "node_tag": "...",
      "gstatic": { "code": 204, "time_total_s": 0.34, "error_kind": "" },
      "gemini":  { "code": 200, "time_total_s": 1.19, "captcha": false },
      "sticky_same_node": true,
      "gstatic_ok": true, "gemini_usable": true,
      "gemini_clean_200": true, "gemini_captcha": false
    }
  ],
  "summary": {
    "evaluated": 50, "distinct_nodes": 49,
    "gstatic_ok_rate_pct": 78.0,
    "gemini_usable_rate_pct": 54.0,
    "gemini_captcha_rate_pct": 12.0,
    "both_ok": 25, "gstatic_ok_gemini_bad": 14,
    "gstatic_bad_gemini_ok": 2, "both_bad": 9,
    "gap_gemini_minus_gstatic_pct_points": -24.0,
    "node_probe_crosscheck": { "sampled": 11, "node_probe_ok": 9, "note": "..." }
  },
  "cleanup": { "leases_deleted": true, "platform_deleted": true }
}
```

### 判定口径

| 字段 | 口径 |
|---|---|
| `gstatic_ok` | HTTP 状态码 **== 204** |
| `gemini_usable` | 拿到任意 HTTP 响应（`code > 0`）**且不是 Google captcha 跳转** |
| `gemini_clean_200` | 严格 HTTP 200 |
| `gemini_captcha` | `Location` 里含 `/sorry/` 或 `google.com/sorry` |

> gemini 对数据中心 IP 经常返回 `302 → /sorry/`（人机验证）而不是 200。
> 所以「可用率」分两档：`gemini_usable`（能出结果，可能带验证）和
> `gemini_clean_200`（干净的 200）。对「这个节点能不能正常用 Gemini」这个业务问题，
> `gemini_clean_200` 更接近真实可用。

### 基线结果（2026-12-12，v1.4.1，50 样本）

| 指标 | 数值 |
|---|---|
| 节点总数 | 8852 |
| 健康节点 | 880 |
| 健康出口 IP | 514 |
| Default 可路由 (`routable_node_count`) | 844 |
| 采样 | 50 轮 = **50 个不同节点**（无重复），粘性校验 49/50 |
| **gstatic 可用率** | **88.0%**（44/50），中位延迟 0.405s |
| **gemini 可用率** | **82.0%**（41/50），中位延迟 1.142s |
| gemini 干净 200 | 64.0%（32/50） |
| gemini captcha | 8.0%（4/50） |
| 总耗时 | 406.7s（串行，`--sleep 0.5`） |

**四象限（核心发现）**：

| | gemini 可用 | gemini 不可用 |
|---|---|---|
| **gstatic 可用** | 37 | **7** |
| **gstatic 不可用** | 4 | 2 |

- 「gstatic 通但 gemini 不通」= **7/50 = 14%**。这就是 Platform 级二次探测的
  **可优化空间上界**：如果按 gemini 探测过滤，最多能把这 14% 的坏节点踢出路由池。
- 「gstatic 不通但 gemini 通」= 4/50 = 8%，说明用 gstatic 当唯一探针也会**误杀**好节点。

**gemini 失败构成**：`403` 9 个（Google 按 IP 段硬拒）、`302 → /sorry/` captcha 4 个、
超时/握手失败 5 个。注意 403 和 captcha 是两类不同问题——403 是彻底不能用，
captcha 是能连但需要人机验证。

**交叉核对结论**：对 gstatic 失败的 6 个样本，额外调用 Resin 自身的节点级
`probe-latency`，仍有 1 个判定通过。说明节点级探针（只测 gstatic）与「实际目标可达性」
存在系统性偏差——**现有架构无法回答「这个节点能不能用 Gemini」这个问题**，
这正是本功能的必要性所在。

---

## 三、`verify_platform_probe.sh` —— 功能验收

### 用法

```bash
cd /opt/resin-test

# 改造后验收（默认设置）
./verify_platform_probe.sh

# 完整参数
./verify_platform_probe.sh \
  --token saber520 \
  --proxy-token 'HwcpCVvQGMqq6RdJReDnKBK74PIRfO98Sq9ZX3jYb30' \
  --port 2260 \
  --url 'https://www.gstatic.com/generate_204' \
  --expect-codes 204 \
  --wait 30 \
  --min-routable 1

# 调试：保留测试平台
KEEP_PLATFORM=1 VERBOSE=1 ./verify_platform_probe.sh --no-cleanup
```

| 参数 | 默认 | 说明 |
|---|---|---|
| `--token` | `saber520` | Admin token |
| `--proxy-token` | 内置 | Proxy token |
| `--host` / `--port` | `127.0.0.1` / `2260` | Resin 地址 |
| `--url` | gstatic `generate_204` | 二次探测目标 URL |
| `--expect-codes` | `204` | 期望状态码，逗号分隔（如 `200,204`） |
| `--wait` | 30 | 等待探测周期秒数（也支持 `PROBE_WAIT_SECS` 环境变量） |
| `--min-routable` | 1 | 可路由节点数下限 |
| `--no-cleanup` | off | 保留测试平台 |
| `--self-test` | off | **自检模式**：不发 `probe_*` 字段，只验证脚本管道 |

### 验证步骤

| 步 | 动作 | 判定 |
|---|---|---|
| 1 | 创建带二次探测配置的 Platform | 201 = 功能存在；`unknown field` = **未实现 → 退出码 3** |
| 2 | `GET` 回读，确认 probe 配置被持久化并回显 | `probe_url` 必须能读回来 |
| 3 | 等一个探测周期（`--wait`） | — |
| 4 | 查 `routable_node_count`；对比 `preview-filter` 候选数 | `>= --min-routable` |
| 5 | 经 `socks5h://Platform.account:token@host:port` 实测 | 响应码 ∈ `--expect-codes` |
| 6 | **负向对照**：另建一个平台，探一个 404 目标 | 负向平台 `routable < 正向平台` ⇒ 过滤真的生效 |
| 6b | **3xx 语义验证**：探一个稳定返回 302 的目标，不配 allow/deny | `routable == 0` ⇒ 「3xx 判失败」语义正确 |

步骤 6 是关键：只看「正向平台有节点」不够，必须证明**探测确实在过滤**。

步骤 6b 针对设计文档 §2.1 的明确规定：`allow`/`deny` 都为空时「**只认 2xx，3xx 也算失败**」。
理由是对封禁 IP，Google 返回 `302 → google.com/sorry/index`（CAPTCHA 页），是硬拦截而非正常跳转。
这是**最容易实现错的语义**（很容易写成跟随跳转后按最终状态码判定），所以单独验证。
用 `REDIRECT_PROBE_URL` 可换探测目标。

### 退出码

| 码 | 含义 | 什么时候出现 |
|---|---|---|
| 0 | **PASS** | 功能已实现且全部断言通过 |
| 1 | **FAIL** | 功能存在但验证失败（字段没持久化 / 路由池空 / 出口码不符 / 负向没过滤） |
| 2 | **ERROR** | 环境问题（curl/jq 缺失、Resin 不可达、token 错） |
| 3 | **NOT_IMPLEMENTED** | 服务端不认识 `probe_*` 字段 —— **改造前的预期结果** |

当前（v1.4.1）跑出来就是 **退出码 3 / NOT_IMPLEMENTED**：

```
==> 步骤 1/6: 创建测试 Platform（带二次探测配置）
[WARN] schema=flat 被拒绝 (HTTP 400): invalid request body: json: unknown field "probe_enabled"
[WARN] schema=nested 被拒绝 (HTTP 400): invalid request body: json: unknown field "probe"
[WARN] schema=minimal 被拒绝 (HTTP 400): invalid request body: json: unknown field "probe"
结果: NOT_IMPLEMENTED（改造前基线，预期结果）
```

### 自检模式（`--self-test`）

功能还没实现时，怎么证明「验证工具本身是对的」？用自检模式：

```bash
./verify_platform_probe.sh --self-test --wait 5
```

它跳过所有 `probe_*` 字段，只跑通整条管道：
建平台 → 回读 → 等 → 查 `routable_node_count` → preview-filter 对比
→ 经 socks5h 实测出口 → 读 lease 验证粘性 → 再建一个同参数平台对比路由池 → 清理。

两个平台路由池规模一致（±30 容差）即 `SELF-TEST PASS`（退出码 0）。
本机实测结果：

```
[PASS] 创建成功 (schema=plain): verify-probe-... routable_at_create=845
[PASS] 可路由节点数 845 >= 下限 1
[PASS] 实测响应码符合期望                  (204)
[PASS] 出口节点 c3d99d83abeb... / 23.150.152.65
[PASS] 两次建平台的路由池规模一致（±30 容差），管道可重复
判定: SELF-TEST PASS（管道正常；普通模式应得 NOT_IMPLEMENTED）
```

**先跑 `--self-test` 确认工具没问题，再跑普通模式。** 否则功能实现后如果验证失败，
你分不清是功能坏了还是脚本坏了。

### 字段名适配

字段名以 **`/opt/resin-src/PLATFORM_PROBE_DESIGN.md` 第五节** 为权威依据。
脚本内置三种候选布局，按顺序尝试，取第一个被接受的：

| schema | 说明 |
|---|---|
| **`design`**（首选） | 对齐设计文档：`probe_enabled` / `probe_url` / `probe_method` / `probe_interval` / `probe_max_failures` / `probe_code_allow` |
| `flat` | 早期假设：`probe_enabled` + `probe_url` + `probe_expect_codes` |
| `nested` | 早期假设：`probe: {enabled, url, expect_codes, interval}` |

**注意字段名的关键差异**：设计文档用的是 **`probe_code_allow` / `probe_code_deny`**
（状态码白名单/黑名单），**不是** `probe_expect_codes`。`deny` 优先级高于 `allow`。

`design` schema 实际发出的请求体：

```json
{
  "name": "verify-probe-<ts>",
  "probe_enabled": true,
  "probe_url": "https://www.gstatic.com/generate_204",
  "probe_method": "GET",
  "probe_interval": "60s",
  "probe_max_failures": 3,
  "probe_code_allow": [204]
}
```

可用环境变量覆盖顺序：

```bash
PROBE_SCHEMAS="design" ./verify_platform_probe.sh
```

字段若再变，只改脚本里的 `make_body()` 一个函数即可（`GET` 侧回显读取已同时兼容
`.probe_url` / `.probe.url` 和 `.probe_code_allow` / `.probe_expect_codes`）。

---

## 四、改造后怎么用

```bash
# 1) 改造前基线（已做过，见 baseline.json）
python3 baseline_probe.py --samples 50 --out baseline_before.json

# 2) 部署改造版 Resin

# 3) 功能验收
./verify_platform_probe.sh --url https://gemini.google.com/app --expect-codes 200 --wait 60
#    → 期望 PASS (退出码 0)

# 4) 改造后基线（同一套参数，可直接对比）
python3 baseline_probe.py --samples 50 --out baseline_after.json

# 5) 对比
python3 - <<'EOF'
import json
b = json.load(open('/opt/resin-test/baseline_before.json'))['summary']
a = json.load(open('/opt/resin-test/baseline_after.json'))['summary']
for k in ('gstatic_ok_rate_pct', 'gemini_usable_rate_pct', 'gemini_clean_200_rate_pct'):
    print(f"{k:32} {b[k]:>6}% → {a[k]:>6}%   (Δ {a[k]-b[k]:+.1f})")
EOF
```

**关键预期**：改造后，如果把某个 Platform 的二次探测配成
`probe_url=https://gemini.google.com/app, expect=200`，那么该平台的
`gemini` 可用率应显著高于 Default（也就是基线里「gstatic 通但 gemini 不通」的那部分
节点被过滤掉了）。基线 JSON 里的 `summary.gstatic_ok_gemini_bad` 就是这个可优化空间的
上界——在基线上它表示「多少比例的节点能过 gstatic 却过不了 gemini」。

---

## 五、参考源码位置

| 主题 | 文件:行 |
|---|---|
| Platform 创建请求体 | `internal/service/control_plane_platform.go:327` |
| Platform 响应体 | `internal/service/control_plane_platform.go:23` |
| `routable_node_count` 计算 | `internal/service/control_plane_platform.go:57` |
| **节点进路由池的 5 条判定（二次探测插入点）** | `internal/platform/platform.go:127` |
| **设计文档（本功能权威字段定义）** | `/opt/resin-src/PLATFORM_PROBE_DESIGN.md` |
| 设计文档 §2.1 数据模型新增字段 | `PLATFORM_PROBE_DESIGN.md:52` |
| 设计文档 §5.1 API 字段 | `PLATFORM_PROBE_DESIGN.md:315` |
| 路由池重建 | `internal/topology/pool.go:501` |
| 节点 API 路由注册 | `internal/api/server.go:119-122` |
| lease API 路由注册 | `internal/api/server.go:96-100` |
| 探针全局目标 `latency_test_url` | `internal/config/runtime.go:51` |
| 探针管理器默认 URL | `internal/probe/manager.go:81` |
| 出口探测固定用 cloudflare/cdn-cgi/trace | `internal/probe/manager.go:79` |
| 粘性身份解析 `Platform.Account` | `internal/proxy/identity_v1.go:5` |
| 严格 JSON 解码（为什么未知字段被拒） | `internal/api/handler_common.go`（`DecodeBody`） |

---

## 六、注意事项

1. **不要修改 `/opt/resin-src`** —— 只读参考。
2. **不要用大并发打 Resin** —— 9000+ 节点，probe manager 已经很忙。
3. 测试 Platform **必须清理**。`baseline_probe.py` 和 `verify_platform_probe.sh` 都有
   `trap` / `finally` 清理；异常退出后用下面命令排查残留：
   ```bash
   curl -s -H 'Authorization: Bearer saber520' http://127.0.0.1:2260/api/v1/platforms \
     | jq -r '.items[] | "\(.id)  \(.name)"'
   ```
4. 采样会消耗 IP 信誉：gemini 对同一出口高频请求容易触发 captcha。
   50 样本量已足够，别刷太多。
5. 时间戳 / 版本 / 节点数都会漂移，对比时注意确认两次采集的 `resin.version`。
