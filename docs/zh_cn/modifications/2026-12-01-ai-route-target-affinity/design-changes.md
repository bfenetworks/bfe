# BFE 变更说明：AI 路由多 Target 亲和（Target Affinity）

- 一句话变更：`ai_route.data` 顶层新增全局 `TargetAffinity` 配置（随 `/reload/mod_ai_route` 热加载）；开启后，命中规则 target 数 ≥2 且请求携带会话标识时，用 **Redis 会话绑定**（读绑定 → 未命中加权随机选址 + SetNX 首写者胜出 → 失败分档惩罚并解绑）决定首选 target，替代逐请求加权随机，提升跨集群 KV cache（prefix cache）命中率。
- 代码库：`bfe/`，分支 **v1.11.0-dev**。§二 行号为设计时 HEAD `289a7c04`（2026-12-01，v1.11.0-dev）读码核实。
- 关联：`2026-09-23-ai-key-affinity-server-redis/`（SC10 Key 亲和，本特性复用其 Redis 连接与绑定/惩罚语义）、`2026-11-12-ai-route-targets-as-fallbacks/`（targets 互为兜底，本特性的降级链语义与之叠加但互不修改）。
- 状态：**已实现（2026-12-01）**。实施记录与验证结果见 §八。

## 一、背景

AI 路由规则（RouteRule）支持多 `targets` 各配 `weight`（和=100），现状逐请求加权随机选 target（`SelectTarget`）。同一多轮对话的连续请求被概率性打散到不同 `(cluster, model)`，推理实例侧的 prefix cache 无法复用：每轮重新 prefill 全部历史 token，长会话 TTFT 线性恶化。

已有的 SC10 Key 亲和只解决"单 cluster 内选哪个 API Key"，不覆盖 cluster 间选择；EPP picker 解决 cluster 内实例级调度。本特性补齐中间层——**路由规则的多 target 亲和**。

方案结论（已评审）：**Redis 绑定制，不引入一致性哈希**。绑定未命中加权随机 + SetNX（首写者收敛）；Redis 故障 fail-open 为加权随机（与 SC10 一致）。选型理由：绑定未命中只发生在会话首个请求，哈希"多实例收敛"的收益窗口仅一个请求，SetNX 已能低成本解决并发竞争；同时避免散列算法/种子永久冻结、规则改名全量重映射等兼容性包袱。竞品旁证：Higress `ai-load-balancer` 的 `cluster_hash` 是纯哈希路线（FNV-1a % 静态槽位表），无故障逃逸/无闲置再均衡/配置变更全量重映射；Bifrost `SessionAffinity` 为绑定制（成功才写绑定 + 跟随失败即解绑），与本方案同族。

## 二、现状核对

| 事实 | 位置 |
|------|------|
| 逐请求加权随机选 target | `bfe_server/reverseproxy.go:1291-1308`（`SelectTarget`） |
| 接入点：选中 target 后构建尝试链 | `bfe_server/reverseproxy.go:1587-1595` |
| 尝试链 = 选中 target + 其余 targets 权重降序互备 + fallbacks（去重） | `reverseproxy.go:1329-1369`（`buildAiForwardAttempts`） |
| SC10 Key 亲和：Redis 句柄由 server 自持（`srv.AIKeyAffinityRedis`），nil = 关闭（fail-open） | `bfe_server/reverseproxy.go:1698-1704` 一带；配置 `bfe.conf [AIKeyAffinity]` |
| SC10 会话标识提取：ClientKeyId 优先，fallback sha256(raw api key) | `bfe_server/reverseproxy.go:2991-3004`（`clientKeySessionID`） |
| SC10 绑定/惩罚 key 前缀 `bfe:ai:key_affinity`，惩罚分档 TTL（429→60s / auth→300s，可配） | `reverseproxy.go:2972-2989`（默认策略）、`:3100-3145` |
| `ai_route.data` 顶层结构 `AiRouteDataFile`（`Version` / `route_rules` / `ApikeyRouteTableBindings`），未知字段被 json 忽略 | `bfe_modules/mod_ai_route/route_rule.go:47-52` |
| 数据加载与热加载入口（`/reload/mod_ai_route`） | `bfe_modules/mod_ai_route/mod_ai_route.go:63-79`（`loadRouteRuleConf`） |
| Redis client 接口含 SetNX/Expire 等（SC10 已用） | `bfe_server/reverseproxy.go:3100+` |

关键兼容性事实：**Go `json.Unmarshal` 忽略未知字段**——控制面在 `ai_route.data` 顶层新增 `TargetAffinity` 后，旧版 BFE 直接忽略，滚动升级无顺序要求。

## 三、变更设计

### 3.1 配置解析（`bfe_modules/mod_ai_route`）

- `AiRouteDataFile` / `AiRouteData` 新增顶层字段 `TargetAffinity *TargetAffinityFile`（json tag `TargetAffinity`，与控制面导出同名；指针类型，缺省 = nil = 关闭）：

```go
type TargetAffinityFile struct {
    Enabled            bool   `json:"Enabled"`            // 默认 false（缺省或 false = 亲和关闭，行为同现状）
    SessionKeyType     string `json:"SessionKeyType"`     // header / api_key / ip，默认 api_key
    SessionKeyHeader   string `json:"SessionKeyHeader"`   // type=header 时必填
    SessionKeyFallback string `json:"SessionKeyFallback"` // api_key / ip / none，默认 none
    BindingTTLSeconds  int    `json:"BindingTTLSeconds"`  // 默认 600
    FailoverReselect   bool   `json:"FailoverReselect"`   // 默认 true
}
```

- 校验（数据文件加载时，违反则**整个 reload 失败、旧配置保留**，复用现有原子性语义）：`SessionKeyType`/`SessionKeyFallback` 枚举；`type=header` 时 `SessionKeyHeader` 非空且为合法头名；`BindingTTLSeconds ∈ [1,86400]`；默认值补齐（`Enabled` 缺省 false）。
- 运行时配置存于模块内随 reload 原子替换；`reverseproxy` 选 target 时从模块读取（通过既有 `req` 上的路由结果/模块句柄通道，实施时确定）。

### 3.2 会话标识提取（泛化 `clientKeySessionID`）

按全局配置顺序提取：`header`（取 `SessionKeyHeader` 指定头，trim 非空）/ `api_key`（ClientKeyId，缺失 sha256(raw key)，与 SC10 同口径）/ `ip`（源 IP）；取不到按 `SessionKeyFallback` 回退一次；仍为空 → 该请求回退加权随机（不报错，记监控）。SC10 路径的调用不受影响（原函数保留，新增可配来源的包装）。

### 3.3 绑定状态机（`bfe_server`，target 粒度，复用 `srv.AIKeyAffinityRedis`）

1. **读绑定**：Redis key `bfe:ai:target_affinity:<sha256(rule_name, owner_identity, session)>`。`owner_identity` 取 ClientKeyId（缺失时 sha256(raw key)）——混入身份维度，不同 API-Key/租户同会话 ID 互不串绑；key 整体 sha256 化，长度有界、不携带调用方原文。命中 → `EXPIRE` 滑动续期 → 绑定 target 为首选；未命中/Redis 错误 → 进入选址。
2. **选址写绑定**：候选集 = 规则 targets − `weight=0` − 惩罚中；`SelectTarget` 加权随机选址；**SetNX 写绑定（首写者胜出，TTL=`BindingTTLSeconds`）**；已存在则沿用既有绑定并续期（并发首请求收敛，借鉴 Bifrost `settle`）。
3. **惩罚与解绑**：首选 target 非 2xx/3xx 耗尽降级链 → 按失败类型分档置惩罚（429→60s / 鉴权类→300s / 5xx→300s，默认对齐 SC10，配置化二期按需），删除本会话绑定；其他绑定到惩罚 target 的会话下次重选时按剔除后候选集重新加权随机。**客户端主动断开（context cancel）不解绑、不惩罚**；网关等待超时按失败处理。
4. **TTL 到期**：绑定自然消失，闲置会话释放占坑（缓慢再均衡）。
5. **Redis 故障 fail-open**：读失败视为未命中、写失败跳过，全部回退加权随机（与 SC10 一致），记 `ReqAiTargetAffinityRedisErr` 计数器。

与 SC10 差异（防混淆）：粒度 `rule × session → (cluster, model)`（SC10 是 `cluster × session → key`）；目的为 KV cache 复用（SC10 为凭证一致性）；key 前缀独立命名空间。

### 3.4 降级链不变

亲和只改变"首选 target"的产生方式。`buildAiForwardAttempts` 语义完全不动：选中 target 失败 → 其余 targets 权重降序互备 → fallbacks（`2026-11-12-ai-route-targets-as-fallbacks` 的语义继续生效）。

### 3.5 监控与访问日志

- 计数器：`ReqAiTargetAffinityEnabled` / `_BindHit` / `_BindMiss` / `_SessionMiss` / `_Penalty{reason}` / `_RedisErr` / 各 target 选中数（`mode=affinity/random/fallback`）。
- 访问日志：记录亲和选中 target、重绑/惩罚事件，且**区分四种路径**——未开启 / 无会话 / 绑定缺失（首访）/ 跟随绑定（借鉴 Bifrost "沉默不可与未咨询区分"原则）；不含 session 明文。

## 四、改动文件（预期）

| 文件 | 改动 |
|------|------|
| `bfe_modules/mod_ai_route/route_rule.go` | `AiRouteDataFile`/`AiRouteData` 新增 `TargetAffinity` 字段 |
| `bfe_modules/mod_ai_route/data_load.go` / `route_table.go` | 字段级校验（§3.1）、运行时承载与原子替换 |
| `bfe_server/reverseproxy.go`（及新 helper 文件） | 会话提取泛化、绑定状态机、`:1587` 接入点分流、惩罚、监控计数 |
| `bfe_modules/mod_ai_route/testdata/` | 新增/更新 `ai_route.data` 测试固件（含 `TargetAffinity` 合法/非法样例） |
| 测试：`bfe_modules/mod_ai_route/*_test.go`、`bfe_server/reverseproxy_ai_test.go` 等 | 见 §六 |
| 文档：`docs/zh_cn/configuration/mod_ai_route.md`、模块 README | 配置说明与行为声明 |

控制面（`ai-gateway-api` 的 `/route-target-affinity` OpenAPI、导出合并）不在本代码库，由该仓库另行记录。

## 五、兼容性与升级

- 向后兼容：`TargetAffinity` 缺省/`Enabled=false` = 现状，存量配置零影响；单 target 规则天然不受影响。
- 滚动升级无顺序要求：旧 BFE 忽略未知顶层字段；先升控制面或先升 BFE 均可。
- 灰度：BFE 按实例/分组滚动升级（旧版本 = 自动关闭），`Enabled` 开关作全局熔断。
- 回滚：`Enabled=false` 热加载即恢复；BFE 降级自动忽略字段。

## 六、验收

1. 粘滞性：同会话 1000 次请求（并发、跨 2 实例、共享 Redis）绑定 TTL 内全落同一 target；并发首请求 SetNX 收敛。
2. 分布：10 万会话、70/30 双 target 实际比例 ∈ [66%,74%]；3 target（50/30/20）各 ±5%。
3. 摘除影响面：摘除 1 个 target，存活 target 存量绑定不受影响，被摘会话重选按剩余候选集加权随机。
4. 故障逃逸：持续 429/5xx → 绑定会话惩罚 TTL 内解绑重选，成功率不低于关亲和基线。
5. 取消保持：cancel 不解绑不惩罚；网关超时按失败处理。
6. 身份隔离：不同 API-Key 同会话 ID 绑定不串。
7. fail-open：Redis 断开回退加权随机（与 SC10 一致），恢复自动回归。
8. 兼容：字段缺省行为与 v1.10 逐字节一致；旧 BFE 加载含新字段文件正常。
9. `cd bfe && make test` 全量通过。

## 六之附、实施记录与验证结果（2026-12-01）

实现与本文 §三 一致，两处实施时细化：

- `FailoverReselect` 在 DTO 中用 `*bool` 承载（区分"缺省默认 true"与"显式 false"）；运行时结构为纯 `bool`。
- SetNX 经 `redis_client.NewScript` + Lua `SET NX EX` 实现（接口无 SetNX）。

验证结果：

- 单元测试：`bfe_modules/mod_ai_route`（+6 用例，含 4 类非法配置拒绝）、`bfe_server`（新增 `reverseproxy_ai_target_affinity_test.go` 15 用例：key 确定性/身份隔离、会话提取三来源与回退、绑定→跟随、过期绑定清理、惩罚过滤、Redis 故障 fail-open、结算四分支、惩罚分档）。`go vet` 与 `gofmt` 干净。
- 集成测试：新增 `tests/integration/implementation/scenario-SC50-route-target-affinity/`（10 用例，对应 `测试设计文档/scenario-SC50`），全部通过；含 miniredis `FastForward` 验证 TTL 过期、`[AIKeyAffinity]` 禁用 fail-open、客户端中断保持绑定。
- 回归：`scenario-SC02/SC07/SC10/SC47` 全绿；`go vet ./...` 干净；全包 `go test -cover`（除 tests/）通过（`TestEPPRuntimeHotUpdate_ConnectTimeout` 一次全量并行抖动失败、隔离重跑 3/3 通过，与本改动无关）。
- 遗留：访问日志四路径字段（`mod_access_pb`）未本期落地，计数器已覆盖可观测，另卡处理；本机无 `make`，以 `go vet ./...` + `go test -cover` 等价执行 `make test`。

## 七、边界与非目标

- 不改：SC10 Key 亲和语义、`buildAiForwardAttempts` 降级链、EPP/cluster 内调度、`ai_route.data` 的 `route_rules` 结构。
- 非目标：集群内实例级 prefix-cache 感知（归 EPP）；语义路由；ai-cache；跨集群 KV 迁移。
- 二期（记录）：控制台可视化、分布偏差告警、热点 Key 会话打散、绑定运维工具、RouteRule 级 opt-out、惩罚 TTL 配置化。
