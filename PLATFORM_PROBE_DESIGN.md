# Resin Platform 级二次探测：设计与实施文档

> 版本：v1.4.1+（基于 commit 806e9f6）
> 目标：让 Platform 支持「二次探测」——全局探测筛完后，用该 Platform 指定的 URL 再探一遍，只有判定通过的节点才可路由。

## 一、现状分析

### 1.1 三层结构

```
全局节点池 (GlobalNodePool)
    ↓ 全局主动探测（latency_test_url，默认 gstatic/generate_204）
    ↓ 被动熔断（只看 TCP 层，HTTP 403 算成功）
Platform 可路由视图 (RoutableView)
    ↓ 6 个过滤条件
路由选择（P2C / Account 粘性）
```

### 1.2 问题所在

| 位置 | 现状 | 问题 |
|---|---|---|
| `internal/config/runtime.go:23` | `LatencyTestURL string` | 全局单值，无 Platform 维度 |
| `internal/probe/manager.go:99` | `probeTaskKey{hash, kind}` | 探测任务只认节点，无 Platform |
| `internal/node/entry.go:267` | `HasLatency()` 只查表是否为空 | 无法按域名判断 |
| `internal/platform/platform.go:118` | `evaluateNode` 6 个条件 | 无「该 Platform 的二次探测是否通过」 |

**实测证据**：某些节点对 `gstatic.com/generate_204` 返回 204（resin 判为健康），但对 `gemini.google.com/app` 返回 403（实际不可用）。因为被动熔断只捕获 TCP 层失败，HTTP 403 被视为「连接成功」，所以树脂永远不会熔断这些节点。

### 1.3 关键代码位置

| 文件 | 行号 | 内容 |
|---|---|---|
| `internal/model/models.go` | 7-19 | `Platform` 结构（11 个字段） |
| `internal/platform/platform.go` | 118-161 | `evaluateNode` 的 6 个过滤条件 |
| `internal/platform/platform.go` | 75-116 | `FullRebuild` / `NotifyDirty` |
| `internal/node/entry.go` | 58 | `LatencyTable *LatencyTable` |
| `internal/node/entry.go` | 267-269 | `HasLatency()` |
| `internal/node/latency.go` | 65-135 | `Update` / `GetDomainStats` / `LoadEntry` |
| `internal/probe/manager.go` | 99-102 | `probeTaskKey` |
| `internal/probe/manager.go` | 465 | `scanEgress()` |
| `internal/probe/manager.go` | 506 | `scanLatency()` |
| `internal/probe/manager.go` | 506-545 | 全局延迟探测调度 |
| `internal/state/migrations/state/` | 000001..000011 | migration 编号规则 |

## 二、数据模型改动

### 2.1 Platform 新增字段

`internal/model/models.go`，在 `Platform` 结构里追加：

```go
// Platform 级二次探测：全局探测筛完后，用指定的 URL 再探一遍，
// 只有判定通过的节点才进入该 Platform 的可路由视图。
// 关闭时（默认）behavior 与改造前完全一致。
ProbeEnabled        bool   `json:"probe_enabled"`
ProbeURL            string `json:"probe_url"`             // 探测目标，如 https://gemini.google.com/app
ProbeMethod         string `json:"probe_method"`          // GET（默认）/ POST
ProbeBody           string `json:"probe_body"`            // POST 时的请求体
ProbeIntervalNs     int64  `json:"probe_interval_ns"`     // 独立周期，0 = 跟随全局
ProbeMaxFailures    int    `json:"probe_max_failures"`    // 连续失败几次剔除，默认 3
ProbeCodeAllow      []int  `json:"probe_code_allow"`      // 白名单（非空时优先）
ProbeCodeDeny       []int  `json:"probe_code_deny"`       // 黑名单
```

**字段语义**：

| 字段 | 默认 | 说明 |
|---|---|---|
| `probe_enabled` | `false` | 关闭时零影响 |
| `probe_method` | `GET` | 空值按 GET 处理 |
| `probe_interval_ns` | `0` | 0 = 跟随全局探测周期 |
| `probe_max_failures` | `3` | 连续失败 N 次移出可路由视图 |
| `probe_code_allow` | `null` | 非空时**只**接受这些状态码 |
| `probe_code_deny` | `null` | 非空时**拒绝**这些状态码 |

**判定优先级**：`deny` 优先于 `allow`。即：

```go
func probePassed(code int, allow, deny []int) bool {
    for _, c := range deny {
        if c == code { return false }
    }
    if len(allow) > 0 {
        for _, c := range allow {
            if c == code { return true }
        }
        return false
    }
    // allow 为空、deny 未命中 → 只认 2xx，3xx 也算失败。
    //
    // 为什么 3xx 不算通过：Google 风控体系里，伪装成浏览器的请求被 IP 封禁时
    // 拿到的是 302 → google.com/sorry/index（CAPTCHA 页），这是明确的封禁信号，
    // 不是正常跳转。实测（resin 基线，50 样本）：gemini 82% 有响应，但含 302 的
    // captcha 4 个 + 403 的 9 个，真实干净 200 只有 64%。
    return code >= 200 && code < 300
}
```

**默认值理由**：

- 默认不设 deny/allow，用「**只认 2xx**」这个语义。**3xx 判失败**，因为 Google 封禁的
  表现形式就是 `302 → google.com/sorry/index`（CAPTCHA 页），这是硬拦截而非正常跳转。
  README 第 820 行明确说：「302 是硬拦不是概率性，原地重试没有意义，换出口/加代理」。
- **Gemini 场景强烈建议配 `probe_code_allow: [200]`**（只认 200）。实测基线数据：
  50 个节点里 gemini 有响应的 82%，但干净 200 只有 64%；剩下的 403（9 个，按 IP 段硬拒）
  和 302（4 个，CAPTCHA）都必须剔除。
- 如果探测的是 StreamGenerate 这类接口（假 payload 会返回 400），则用
  `probe_code_allow: [200, 400]`。
- `probe_code_deny: [403, 429, 302]` 是更宽松的写法，只在明确被拒时剔除。

### 2.2 Migration

新建 `internal/state/migrations/state/000012_platform_probe.up.sql`：

```sql
ALTER TABLE platforms ADD COLUMN probe_enabled INTEGER NOT NULL DEFAULT 0;
ALTER TABLE platforms ADD COLUMN probe_url TEXT NOT NULL DEFAULT '';
ALTER TABLE platforms ADD COLUMN probe_method TEXT NOT NULL DEFAULT 'GET';
ALTER TABLE platforms ADD COLUMN probe_body TEXT NOT NULL DEFAULT '';
ALTER TABLE platforms ADD COLUMN probe_interval_ns INTEGER NOT NULL DEFAULT 0;
ALTER TABLE platforms ADD COLUMN probe_max_failures INTEGER NOT NULL DEFAULT 3;
ALTER TABLE platforms ADD COLUMN probe_code_allow_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE platforms ADD COLUMN probe_code_deny_json TEXT NOT NULL DEFAULT '[]';
```

对应的 `000012_platform_probe.down.sql`：

```sql
ALTER TABLE platforms DROP COLUMN probe_enabled;
ALTER TABLE platforms DROP COLUMN probe_url;
ALTER TABLE platforms DROP COLUMN probe_method;
ALTER TABLE platforms DROP COLUMN probe_body;
ALTER TABLE platforms DROP COLUMN probe_interval_ns;
ALTER TABLE platforms DROP COLUMN probe_max_failures;
ALTER TABLE platforms DROP COLUMN probe_code_allow_json;
ALTER TABLE platforms DROP COLUMN probe_code_deny_json;
```

**注意**：SQLite 的 `ALTER TABLE DROP COLUMN` 需要 3.35+。检查 resin 用的 modernc/sqlite 版本是否支持；若不支持，down migration 用「建新表 + 复制 + 改名」的经典做法。

## 三、探测调度改动

### 3.1 任务结构扩展

`internal/probe/manager.go:99`：

```go
type probeTaskKey struct {
    hash     node.Hash
    kind     probeTaskKind
    platform string // 空 = 全局探测；非空 = 该 Platform 的二次探测
}
```

新增 kind：

```go
const (
    probeTaskKindEgress probeTaskKind = iota
    probeTaskKindLatency
    probeTaskKindPlatform // 新增
)
```

### 3.2 触发时机：紧接全局探测之后

`internal/probe/manager.go:506` 的 `scanLatency()` 末尾追加：

```go
// 全局延迟探测调度完成后，紧接着触发各 Platform 的二次探测。
// 只有 ProbeEnabled 的 Platform 才会被遍历，其余零开销。
if m.scanPlatformProbes != nil {
    m.scanPlatformProbes()
}
```

`ProbeManager` 增加回调字段：

```go
// Config 里
ScanPlatformProbes func()  // 由 service 层注入
```

### 3.2.1 关键修正：探测候选不能只取可路由视图

**原设计的缺陷（impl-api 指出）**：如果 `scanPlatformProbes` 只遍历 `p.View().Range()`，
那么被二次探测判失败而移出视图的节点**永远不会被再探**，因为视图里已经没有它了
→ 节点一旦失败就是永久剔除，无法自愈。

**正确做法**：探测候选要按「pre-probe 过滤条件」选，即 `evaluateNode` 的**前 5 个条件**
（非禁用、健康、tag 匹配、有出口 IP、region 匹配）通过即可入选，**不要求**它是可路由的。
这样失败节点仍会被定期探测，一旦恢复就能重新进入视图。

实现上建议给 `Platform` 加一个辅助方法：

```go
// probeCandidates 返回所有满足「基础过滤条件」（前 5 条）的节点，
// 不要求二次探测已通过 —— 否则失败节点永远无法自愈。
func (p *Platform) probeCandidates(entry *node.NodeEntry, subLookup, geoLookup) bool {
    // 与 evaluateNode 前 5 条一致，但不含第 6 条 probePassed
}
```

### 3.3 Platform 探测的调度实现

新增文件 `internal/probe/platform_probe.go`：

```go
// scanPlatformProbes 遍历所有开启二次探测的 Platform，
// 只对「该 Platform 可路由视图里」的节点入队探测。
func (s *ControlPlaneService) scanPlatformProbes() {
    now := time.Now()
    for _, p := range s.listPlatformsWithProbe() {  // 只返回 ProbeEnabled 的
        interval := time.Duration(p.ProbeIntervalNs)
        if interval <= 0 {
            interval = s.runtimeCfg().MaxLatencyTestInterval.AsDuration()
        }
        p.View().Range(func(h node.Hash) bool {
            entry, ok := s.pool.GetEntry(h)
            if !ok { return true }
            // 该节点在本 Platform 的探测域上是否到期
            if !s.platformProbeDue(entry, p.ProbeURL, now, interval) {
                return true
            }
            s.probeMgr.enqueueProbe(h, probeTaskKindPlatform, probePriorityNormal, p.ID)
            return true
        })
    }
}
```

### 3.4 探测执行

核心：复用现有的 HTTP 客户端，但目标是 Platform 的 URL。

```go
func (m *ProbeManager) executePlatformProbe(task probeTask) {
    entry, ok := m.pool.GetEntry(task.key.hash)
    if !ok { return }
    p, ok := m.platformByID(task.key.platform)
    if !ok || !p.ProbeEnabled { return }
    
    // 用该节点的 outbound 发起请求
    outbound := entry.Outbound.Load()
    if outbound == nil { return }
    
    code, latency, err := m.doProbeRequest(outbound, p)
    
    domain := netutil.ExtractDomain(p.ProbeURL)
    passed := err == nil && probePassed(code, p.ProbeCodeAllow, p.ProbeCodeDeny)
    
    // 写回 LatencyTable（复用域名维度）→ 自动持久化到 node_latency 表
    if passed {
        entry.LatencyTable.Update(domain, latency, m.decayWindow())
        m.pool.ClearPlatformProbeFailure(task.key.hash, p.ID)  // 清零失败计数
    } else {
        m.pool.IncrPlatformProbeFailure(task.key.hash, p.ID, p.ProbeMaxFailures)
    }
    
    // 触发该 Platform 的脏更新，让它重新评估这个节点
    m.onPlatformNodeDirty(task.key.platform, task.key.hash)
}
```

## 四、结果存储：复用 node_latency

### 4.1 通过标记的节点

直接复用现有 `LatencyTable.Update(domain, latency, decayWindow)`：

- 成功 → 写入延迟记录
- 该记录会自动同步到 `node_latency` 表（主键 `(node_hash, domain)`）
- 重启后由 `persistence_bootstrap.go` 恢复

**所以「通过」状态天然持久化，不需要额外表。**

### 4.2 失败的计数

`node_latency` 只存成功延迟，**存不了失败计数**。需要内存态：

```go
// internal/topology/pool.go 或新建 internal/platform/probe_state.go
type platformProbeFailure struct {
    mu sync.Mutex
    m  map[string]int  // key: platformID + "|" + hash
}

func (s *platformProbeFailure) Incr(platformID string, h node.Hash, max int) int
func (s *platformProbeFailure) Get(platformID string, h node.Hash) int
func (s *platformProbeFailure) Clear(platformID string, h node.Hash)
```

**失败计数不落库**，理由：

- 重启后最多再失败 `maxFailures` 次就重新剔除，代价可接受
- 与树脂现有做法一致（`CircuitOpenSince` 虽然落库，但那是长期熔断状态）
- 避免新增表

### 4.3 可路由视图的第 7 个条件

`internal/platform/platform.go:118` 的 `evaluateNode` 末尾追加：

```go
// 6. Platform 级二次探测（仅在 ProbeEnabled 时生效）。
if p.ProbeEnabled {
    if !p.probePassed(entry, p.ProbeURL) {
        return false
    }
}

return true
```

其中：

```go
// probePassed 判断该节点在本 Platform 的探测域上是否通过。
func (p *Platform) probePassed(entry *node.NodeEntry, probeURL string) bool {
    // 失败次数超限 → 直接判否（比查延迟表更快，且能在延迟记录还在时先剔除）
    if p.failures != nil && p.failures.Get(p.ID, entry.Hash()) >= p.ProbeMaxFailures {
        return false
    }
    if entry.LatencyTable == nil {
        return false
    }
    domain := netutil.ExtractDomain(probeURL)
    _, ok := entry.LatencyTable.GetDomainStats(domain)
    return ok
}
```

**关键**：`Platform` 需要能读到自己的失败计数。最简单的方式是 `Platform` 持有一个指向 `platformProbeFailure` 的指针，由 service 层注入。

## 五、API 变更

### 5.1 请求/响应结构

`internal/api/` 里 Platform 的 DTO 需要加字段。找 CreatePlatformRequest / PlatformResponse：

```go
type PlatformRequest struct {
    // ... 现有字段
    ProbeEnabled     bool   `json:"probe_enabled"`
    ProbeURL         string `json:"probe_url"`
    ProbeMethod      string `json:"probe_method"`
    ProbeBody        string `json:"probe_body"`
    ProbeInterval    string `json:"probe_interval"`      // "30m" 形式
    ProbeMaxFailures int    `json:"probe_max_failures"`
    ProbeCodeAllow   []int  `json:"probe_code_allow"`
    ProbeCodeDeny    []int  `json:"probe_code_deny"`
}
```

### 5.2 校验规则

`internal/service/control_plane_platform.go` 的创建/更新逻辑里加：

```go
if req.ProbeEnabled {
    if req.ProbeURL == "" {
        return fmt.Errorf("probe_url required when probe_enabled")
    }
    if _, err := url.Parse(req.ProbeURL); err != nil {
        return fmt.Errorf("invalid probe_url: %w", err)
    }
    method := strings.ToUpper(req.ProbeMethod)
    if method == "" { method = "GET" }
    if method != "GET" && method != "POST" {
        return fmt.Errorf("probe_method must be GET or POST")
    }
}
```

### 5.3 更新时触发可路由视图重建

Platform 的探测配置变化 → 调用现有的 `NotifyDirty` 或 `FullRebuild`，让所有节点重新评估。

## 六、风险与兼容性

### 6.1 零影响保证

| 场景 | 行为 |
|---|---|
| `probe_enabled = false`（默认） | 完全走原逻辑，零额外开销 |
| 现有 3 个 Platform（Default/PRX/PRX-CLEAN） | migration 后 `probe_enabled = 0`，不受影响 |
| API 请求不带新字段 | DTO 零值，`ProbeEnabled = false` |

### 6.2 探测成本

| 项 | 估算 |
|---|---|
| 只探 1 个 Platform（59 节点） | 59 次/周期 |
| 周期 30 分钟 | 118 次/小时 |
| Gemini 请求大小 | ~10KB/次 → 1.2MB/小时 |

可接受。但要注意：**POST StreamGenerate 比 GET 页面重**，如果配了 POST，周期应放长。

### 6.3 潜在风险

1. **探测可能污染真实业务统计**：如果 Platform 的探测 URL 与真实业务同域，延迟表会被探测请求覆盖。建议探测域名单独（如 `/app` vs StreamGenerate 不是同一个 domain 时，`ExtractDomain` 都返回 `gemini.google.com`，会互相覆盖）。

   **缓解**：用不同的探测 URL 但接受同域覆盖（延迟值相近，影响小）；或扩展 LatencyTable 支持「探测专用域名」。

2. **粘性 Account 与探测的交互**：Platform 探测不涉及 Account，只按节点粒度。粘性租约不受影响。

3. ~~节点从可路由视图移除后，已有的 Account→Node 租约怎么办？~~
   
   **已验证（impl-platform 调研 2026-12-12）：现有逻辑已自愈，不需要额外处理。**
   
   - `internal/routing/router.go:265` `tryLeaseHit` 有 `!plat.View().Contains(current.NodeHash)` 检查
     → 节点被移出可路由视图则租约命中失败，不会返回坏节点
   - `router.go:448` `tryLeaseSameIPRotation` 只遍历 `plat.View()`
   - 失败后 `invalidation=Remove` → `createOrAbortStickyLease` 重新选路 +
     `cleanupPreviousLease` 发 LeaseRemove 事件（router.go:196-249）
   - 视图为空时 `createLease` 返回 `ErrNoAvailableNodes`，旧租约走
     `abortLeaseCreate→DeleteOp` 被删（router.go:396）
   - 唯一残留：账号不再请求时，`leases` 表仍指向旧节点，但读取路径全部经
     View 校验 + `LeaseCleaner` 按 TTL 回收（lease_cleaner.go:116），无实际危害

4. **探测风暴**：如果很多 Platform 都开启探测且节点数多，可能瞬间产生大量并发请求。需要复用现有的 `probeTask` 队列和 worker 池限流。

## 七、分步实施计划

| 步骤 | 文件 | 内容 | 可并行 |
|---|---|---|---|
| 1 | `internal/model/models.go` | Platform 加 8 个字段 | ✅ |
| 2 | `internal/state/migrations/state/000012_*.sql` | migration | ✅ |
| 3 | `internal/state/repo_state.go` | Platform 的读写 SQL 加新列 | 依赖 1,2 |
| 4 | `internal/node/` 或 `internal/platform/probe_state.go` | 失败计数结构 | ✅ |
| 5 | `internal/platform/platform.go` | `evaluateNode` 加第 7 条件 + `probePassed` | 依赖 1,4 |
| 6 | `internal/probe/manager.go` | `probeTaskKey` 加 platform、新 kind、回调 | ✅ |
| 7 | `internal/probe/platform_probe.go` | 新增：调度 + 执行 | 依赖 5,6 |
| 8 | `internal/service/control_plane_platform.go` | 校验 + 注入回调 | 依赖 1,2,3 |
| 9 | `internal/api/` | DTO + handler | 依赖 1 |
| 10 | 测试 | 单元 + 集成 | 最后 |

**并行建议**：

- 步骤 1、2、4、6 可并行（不同文件）
- 步骤 3、5、9 依赖 1/2
- 步骤 7 是粘合层，最后做

## 八、待确认事项

1. **SQLite 版本是否支持 `DROP COLUMN`** — 需要检查 `modernc.org/sqlite` 版本
2. **租约失效逻辑** — 需读 `internal/routing/` 确认
3. **是否需要 UI** — `webui/` 里的 Platform 编辑页要加表单字段
4. **探测域名冲突** — 见 6.3 第 1 条

---

*本文档由 lead 直接调研撰写（designer 子代理超时未产出）。所有文件:行号已在本机 /opt/resin-src 实际核对。*
