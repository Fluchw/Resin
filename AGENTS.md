# AGENTS.md — Resin 二开项目约定

> 本项目是 [Resinat/Resin](https://github.com/Resinat/Resin) 的 fork（`Fluchw/Resin`），
> 增加了「Platform 级二次探测」功能。本文记录**这个 fork 特有的**约定与踩坑，
> 上游通用的架构说明见 `DESIGN.md`，不要在这里重复。

## 一、工作区与远端

**只有一个目录**：`/opt/resin-src`。代码、部署脚本、运行数据全在这里。

```
/opt/resin-src/
├── internal/ cmd/ webui/     源码
├── docker-compose.yml        部署编排
├── deploy.sh                 九阶段部署
├── switch.sh rollback.sh     切换 / 回滚
├── auto_concurrency.py       限流自适应
├── test/                     验证工具与基线数据
├── AGENTS.md PLATFORM_PROBE_DESIGN.md
└── var/resin/                ← 运行时数据（git 忽略）
    ├── state/                SQLite（订阅/节点/租约）
    ├── cache/                探测缓存
    └── log/                  日志
```

| 项 | 值 |
|---|---|
| 源码 | `/opt/resin-src`（唯一目录） |
| 远端 | `https://github.com/Fluchw/Resin.git`（**不是** `Resinat/Resin`） |
| 开发分支 | `feat/platform-secondary-probe` |
| 数据目录 | `/opt/resin-src/var/resin/{state,cache,log}`（`.gitignore` 排除） |
| 备份 | `/opt/resin-backup/`（唯一保留的外部目录） |

**为什么合成一个目录**：曾经分成 `resin-src`（代码）和 `resin-deploy`（脚本+数据）两个，
结果 `deploy.sh` 不在 git 里，改了不记录、也容易和代码不同步。
现在部署脚本随代码一起版本管理，数据用 `.gitignore` 隔离。

**旧部署**（已停用，只在回滚时用）：`/opt/flick2api/var/resin`

**改代码前先确认 `git remote -v` 指向 `Fluchw/Resin`。** 这个仓库最初是从上游 clone 的，
remote 默认指上游，直接 commit 会推错地方（本项目踩过一次）。

## 二、构建与部署

### 必须用 go.mod 指定的 Go 版本

```bash
GO_VERSION=$(grep -E '^go [0-9]' go.mod | awk '{print $2}')   # 当前 1.26.10
```

**宿主机 go 是 1.27.4，编不了这个项目**：

```
github.com/sagernet/sing-box/transport/v2rayhttp.ResetTransport:
  relocation target golang.org/x/net/http2.(*Transport).connPool not defined
```

go 1.27 改了 `http2` 内部符号。这是**版本不匹配，不是代码错**。
所有编译检查都用 `docker run golang:${GO_VERSION}-alpine`，别用宿主机 go。

### Docker 配置目录

宿主机 `HOME=/opt` 是只读的，buildx 想写 `$HOME/.docker/buildx` 会 permission denied。
**所有 docker 命令都要带**：

```bash
export DOCKER_CONFIG=/tmp/.dockercfg-module
```

### 部署

```bash
cd /opt/resin-src && ./deploy.sh
```

九阶段：同步闸 → 语法守卫 → 数据备份 → 构建 → 重建 → 等待就绪 →
**版本一致性验证** → 数据完整性 → 白名单检查。

### 版本一致性怎么验证（本项目特有）

镜像是 distroless，**没有 shell / sha256sum / git**，所以不能像常规项目那样
`docker exec sha256sum` 比对文件。改用 resin 自己暴露的 buildinfo：

```bash
curl -H "Authorization: Bearer $TOKEN" http://127.0.0.1:2260/api/v1/system/info
# {"version":"cb8aac6-dirty","git_commit":"cb8aac6","build_time":"..."}
```

Docker 构建时通过 `--build-arg GIT_COMMIT=$(git rev-parse HEAD)` 注入，
部署后比对 `git_commit` 与 HEAD。**这比逐文件哈希更直接**，也是判断
「容器里跑的是不是这次构建的代码」的唯一可靠手段。

## 三、已实现的二开功能：Platform 级二次探测

### 为什么有它

全局探测只判 TCP 可达性（`latency_test_url` 默认 gstatic/generate_204），
**HTTP 403 算连接成功**，所以被 Gemini 拉黑的节点树脂永远不会熔断。

实测（50 样本，v1.4.1 基线）：

| 指标 | 值 |
|---|---|
| gstatic 可用率 | 88% |
| gemini 干净 200 | **64%** |
| **gstatic 通但 gemini 不通** | **14%**（这就是可优化空间） |

生产实测（约 850 节点）：`Default`（gstatic）判 845 可用，`g2a`（Gemini 二次探测）
只有 **498-585** 可用 —— 约 **40% 的节点对 gstatic 正常但对 Gemini 不可用**。

### 关键设计决策（改之前先读）

1. **探测候选用「前 5 个过滤条件」，不能用可路由视图**
   用 `p.View().Range()` 会导致失败节点被移出视图后再也不被探测 → 永远无法自愈。
   必须用 `platformProbeCandidate()`（前 5 条：非禁用、健康、tag、出口 IP、region）。

2. **Platform 探测绝不能携带 `node.Feedback.Result`**
   `applyFeedback` 对 `Result` 的处理是**全局**的：`Result=false` 会累加全局
   `FailureCount` 并可能设置 `CircuitOpenSince`，让节点从**所有** Platform 消失。
   只写 `Target`（可达性）+ `Latency`（延迟），判定交给独立的失败计数器。

3. **延迟表的 key 必须对 `ExtractDomain` 幂等**
   `applyFeedback` 内部会再跑一次 `netutil.ExtractDomain(f.Target)`。实测：

   | 输入 | ExtractDomain 后 | 结果 |
   |---|---|---|
   | `platform-probe:google.com` | `platform-probe` | 冒号被当 host:port 拆开 |
   | `probe.google.com` | `google.com` | 点号被 eTLD+1 折叠 |
   | **`probe-google-com`** | **`probe-google-com`** | ✅ 幂等 |

   所以用 `PlatformProbeDomain()` = `"probe-" + domain 的点换成横线`。
   **写和读必须用同一个函数**（`probePassed` 和探测器都调它）。

4. **探测结果的语义**
   默认只认 **2xx**。**3xx 判失败**：Google 封禁的表现是
   `302 → google.com/sorry/index`，那是硬拦不是正常跳转。

### 配置示例（生产在用的）

```bash
curl -X POST http://127.0.0.1:2260/api/v1/platforms \
  -H "Authorization: Bearer saber520" -H 'Content-Type: application/json' \
  -d '{
    "name": "g2a",
    "probe_enabled": true,
    "probe_url": "https://gemini.google.com/app",
    "probe_method": "GET",
    "probe_interval": "30m",
    "probe_max_failures": 3,
    "probe_code_allow": [200]
  }'
```

手动触发一轮（不等待周期）：

```bash
curl -X POST "http://127.0.0.1:2260/api/v1/platforms/{id}/actions/probe-now" \
  -H "Authorization: Bearer saber520"
# {"candidates":563,"enqueued":563,"routable_before":498}
```

UI 上对应平台详情页的「立即探测」按钮。

## 四、Resin 使用要点（实测得出，非文档内容）

### 粘性 Account vs 空 Account

| 写法 | 行为 | 租约 |
|---|---|---|
| `Platform.account名:token` | 固定到某个节点，7 天（`sticky_ttl`） | **会建**，写 `leases` 表 |
| **`Platform.:token`**（空账号） | **每次请求从池里重新选** | **不建租约** ✅ |

**要轮换就用空账号**。实测 20 次请求 → 20 个不同出口，租约数 10 → 10 零增长。
用随机账号名会每请求新增一条租约，`sticky_ttl=168h` 意味着 7 天后才清理，
高并发下会撑爆 `state.db`。

### 为什么空账号必须写 `Platform.`（带点）

Go 标准库的 SOCKS5 实现不接受完全空的用户名：

```
socks connect tcp ...: invalid username/password
```

必须写成 `socks5h://g2a.:TOKEN@host:2260`（`g2a.` 后面什么都不跟）。
`curl` 能用 `socks5h://:TOKEN@...`，但 **Go 不行** —— 接本项目时注意。

### 容器与网络

- resin 容器用 `network_mode: host`，监听 `*:2260`
- **但容器之间不能直接访问 `172.17.0.1:2260`** —— iptables 白名单只允许
  100.64.0.0/10（tailscale）和 127.0.0.1，docker bridge 流量被最后一条 DROP 拦掉
- 解法：给 2260 白名单加 `172.17.0.0/16`（见下节），**不要用 socat 转发绕过**
  （多一个进程、多一跳，而且 socat 的 backlog 默认 5，并发一高就 connection refused）

## 五、防火墙持久化（必须）

resin 绑 `0.0.0.0`，靠 iptables 白名单挡公网。**规则是内核状态，重启会丢**，
而容器有 `restart=unless-stopped` 会自己回来 —— 于是重启后会出现
「服务在跑、但白名单没了、公网能直连代理入口」的危险窗口。

已配置：

```
/opt/iptables-persist/
├── save-whitelist.sh      # 只导出带 whitelist 注释的规则
├── restore-whitelist.sh   # 幂等恢复（先删同注释旧规则再追加）
└── whitelist.rules        # 26 条规则快照

/etc/systemd/system/iptables-whitelist.service   # After=docker.service，已 enable
```

**只持久化带 `whitelist` 注释的规则**，不要 `iptables-save` 全量 ——
`DOCKER-USER` 里有 Docker 自己维护的动态规则，全量快照会在重启后用过期数据覆盖它们。

2260 的正确规则顺序（ACCEPT 必须在 DROP 前）：

```
ACCEPT  from 100.64.0.0/10    # tailscale
ACCEPT  from 127.0.0.1        # 本机
ACCEPT  from 172.17.0.0/16    # docker bridge（容器互访）
DROP    from 0.0.0.0/0        # 其余全拒
```

改完规则记得重新生成快照：`/opt/iptables-persist/save-whitelist.sh`

## 六、相关服务

| 服务 | 作用 | 单元 |
|---|---|---|
| resin | 主服务（容器） | `restart=unless-stopped` |
| prx-sub | 住宅订阅静态文件服务 :2261 | 容器，旧 compose 管理 |
| resin-auto-concurrency | 按节点数调 gw2a 限流 | `resin-auto-concurrency.service` |
| iptables-whitelist | 开机恢复白名单 | `iptables-whitelist.service` |

**prx-sub 不要随便删**：residential 订阅（`source_type=remote`）依赖
`http://127.0.0.1:2261/residential_sub.txt`。它由 cron
`15 */2 * * * refresh_residential.sh` 每 2 小时刷新，prx-sub 只做静态托管。

**改过的数据卷/容器名别混用**：resin 用绑定挂载（`/opt/resin-deploy/*`），
不是具名卷。换启动方式前先确认数据目录。

## 七、回滚

```bash
/opt/resin-src/rollback.sh          # 默认：用旧 compose + 旧数据目录
```

**注意 schema 单向**：已跑到 12（含本次 8 个 probe 列）。旧镜像读不了新库，
所以回滚只能用旧数据目录（`/opt/flick2api/var/resin`，迁移时只复制不删除，
始终是干净快照），**不能用 `--keep-data`**。

## 八、测试

```bash
export DOCKER_CONFIG=/tmp/.dockercfg-module
GO_VERSION=$(grep -E '^go [0-9]' go.mod | awk '{print $2}')
docker run --rm -v "$PWD":/src -w /src golang:${GO_VERSION}-alpine sh -c '
    apk add -q git
    mkdir -p /src/webui/dist   # //go:embed 需要，真实构建由 npm 产出
    echo "<html></html>" > /src/webui/dist/index.html
    go test ./internal/platform/... ./internal/probe/... ./internal/service/... ./internal/state/...
'
```

`go build ./...` 会被 `webui/embed.go` 的 dist 缺失挡住，**这会掩盖真实错误**。
排查时优先用 `go vet` 指定具体包：

```bash
go vet ./internal/probe/ ./internal/service/ ./cmd/resin/
```

## 九、上游同步

```bash
git remote add upstream https://github.com/Resinat/Resin.git   # 如果还没加
git fetch upstream
git merge upstream/master
```

**冲突高发区**：`internal/state/migrations/state/` 的编号。
上游若也新增 migration，会和本项目的 `000012_platform_probe` 撞号，
需要重编号并更新 `internal/state/migrate.go` 里的 `stateLatestVersion`。
