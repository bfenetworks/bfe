# BFE AI 路由多 Target 会话亲和（Target Affinity）

## 1. 背景与目标

### 1.1 背景

AI 路由规则支持多 `targets` 各配 `weight`（和=100），现状是**逐请求加权随机**选 target（`SelectTarget`）。同一会话（多轮对话）的连续请求被概率性打散到不同 `(cluster, model)`，推理实例侧的 prefix cache（KV cache）无法复用：每轮重新 prefill 全部历史 token，长会话 TTFT 线性恶化、prefill 算力重复消耗。

三层选址中，Key 级亲和（[multi_api_key.md](./multi_api_key.md) §3.5，SC10）只管 cluster 内选 Key，EPP picker 只管 cluster 内选实例；**cluster 间的 target 选择没有亲和机制**，本文补齐该层。

### 1.2 目标

1. 开启亲和后，同一会话的请求稳定路由到同一 target，全局分布按 weight 统计收敛；
2. 全局单点配置，随 `ai_route.data` 热加载，不改降级链语义；
3. 复用 SC10 Key 亲和的 Redis 连接与绑定/惩罚基础设施；
4. 默认关闭，完全向后兼容。

## 2. 方案选型：Redis 绑定制，无一致性哈希

**结论：不引入一致性哈希。** 机制为"读绑定 → 未命中加权随机 + SetNX 写绑定 → 失败分档惩罚并解绑"，理由：

- 绑定未命中只发生在会话**首个请求**，哈希"多实例收敛到同一初始 target"的收益窗口仅一个请求；SetNX 首写者胜出已能低成本解决并发首请求竞争；
- Redis 故障时亲和退化为加权随机，与 SC10 的 fail-open 行为完全一致，属可接受降级；无需为低频故障维护一套需永久冻结的散列算法与种子；
- 移除哈希即移除"散列实现变更 / 规则改名导致全量重映射"的兼容性包袱。

竞品旁证：Higress `ai-load-balancer` 的 `cluster_hash` 是纯哈希路线的最小实现（FNV-1a % 静态槽位表），无故障逃逸、无闲置再均衡、配置变更全量重映射；Bifrost `SessionAffinity` 为绑定制（成功才写绑定、跟随失败即解绑），与本方案同族。

## 3. 配置设计

`ai_route.data` 顶层新增全局字段 `TargetAffinity`（字段含义与合法性详见 [ai_route.data 配置文档](../configuration/mod_ai_route/ai_route.data.md)）：

```json
{
  "Version": "...",
  "TargetAffinity": {
    "Enabled": true,
    "SessionKeyType": "header",
    "SessionKeyHeader": "X-Session-Id",
    "SessionKeyFallback": "api_key",
    "BindingTTLSeconds": 600,
    "FailoverReselect": true
  },
  "route_rules": { "...": "..." }
}
```

语义边界：

- `Enabled=true` 对**所有路由规则**生效，但仅作用于命中规则中 **target 数 ≥ 2** 的请求；单 target 规则行为不变；
- 字段级校验失败（枚举非法、TTL 越界、`type=header` 缺头名等）→ **整个数据文件加载失败、旧配置保留**（复用现有 reload 原子性语义）；
- 字段缺省或 `Enabled=false` = 现状；旧版 BFE 的 `json.Unmarshal` 忽略未知字段，滚动升级无顺序要求。

## 4. 会话标识提取

泛化 `clientKeySessionID`（SC10）为可配置来源，按全局配置提取：

| 来源（`SessionKeyType`） | 提取规则 |
|--------------------------|----------|
| `header` | 读取 `SessionKeyHeader` 指定请求头，trim 后非空则用之 |
| `api_key` | `ClientKeyId`，缺失时 sha256(raw api key)（与 SC10 同口径） |
| `ip` | 客户端源 IP |

提取不到时按 `SessionKeyFallback` 回退一次（`api_key` / `ip` / `none`）；仍为空 → 该请求回退加权随机（不报错，记监控）。推荐使用专用请求头（如 `X-Session-Id`）获得对话级粒度；按 api_key 回退时热点 Key 可能造成分布倾斜（见 §9）。

## 5. Redis 数据结构设计

- **连接**：复用 `bfe.conf [AIKeyAffinity]` 配置的 Redis 连接（`srv.AIKeyAffinityRedis`）；未配置（nil）→ 亲和整体不可用，等同关闭（fail-open）；
- **命名空间**：`bfe:ai:target_affinity`，与 SC10 Key 亲和的 `bfe:ai:key_affinity` 完全隔离；
- **key 格式**：

```
bfe:ai:target_affinity:<sha256(rule_name, owner_identity, session_id)>
```

  - value：`cluster_name + "|" + model`（target 身份，model 空串 = 透传）；
  - `owner_identity`：请求的 ClientKeyId（缺失时 sha256(raw api key)）。会话 ID 由调用方自选、可能碰撞，混入身份维度后**不同 API-Key / 租户的同会话 ID 互不串绑**；key 整体 sha256 化，长度有界、不携带调用方原文（日志安全）；
- **TTL**：`BindingTTLSeconds`（默认 600s），命中滑动续期；闲置到期自然释放（缓慢再均衡）。

## 6. 绑定状态机

接入点在 `ServeHTTPForAI()` 的 target 选择处（`reverseproxy.go` 加权随机前分流）：`Enabled=true` 且命中规则 target 数 ≥2 且会话标识非空 → 走绑定状态机；否则 → 原加权随机。

```
读绑定
  ├─ 命中（且 target 仍合法）→ EXPIRE 续期 → 以绑定 target 为首选
  └─ 未命中 / Redis 错误
        → 候选集 = 规则 targets − weight=0 − 惩罚中
        → SelectTarget 加权随机选址
        → SETNX 写绑定（首写者胜出，TTL 见 §5）
              ├─ 写入成功 → 以所选 target 为首选
              └─ 已存在（并发竞争）→ 读回既有绑定并续期
```

请求结束后的结算：

| 结果 | 行为 |
|------|------|
| 首选 target 成功（2xx/3xx） | 绑定已在写阶段建立/续期，无需动作 |
| 首选 target 失败（耗尽降级链，含降级链救回） | 分档置惩罚（429→60s / 鉴权类→300s / 5xx→300s，默认对齐 SC10）并删除本会话绑定；`FailoverReselect=false` 时仅走降级链、不动绑定（不推荐） |
| 客户端主动断开（context cancel） | **不解绑、不惩罚**——取消不代表 target 不可用 |
| 网关等待超时 | 按失败处理（解绑 + 惩罚） |
| 其他会话绑定到惩罚/摘除中的 target | 下次重选时该 target 不在候选集，按剩余候选集重新加权随机 |

降级链语义完全不变：绑定只决定"首选 target"，失败逃逸仍走 `buildAiForwardAttempts`（其余 targets 权重降序互备 → fallbacks，全链去重）。

## 7. 与 SC10 Key 亲和的关系

| 项 | SC10 Key 亲和 | 本特性 Target 亲和 |
|----|----------------|---------------------|
| 粒度 | `cluster × session → API Key` | `rule × session → (cluster, model)` |
| 目的 | 凭证一致性（上游按 Key 计费/限流） | KV cache / prefix cache 复用 |
| 是否改请求体 | 否（选凭证） | 可能（model 覆盖，现状已有） |
| Redis 命名空间 | `bfe:ai:key_affinity` | `bfe:ai:target_affinity` |

两层正交叠加、互不感知：Target 亲和先决定 cluster，SC10 在该 cluster 内决定 Key。

## 8. Redis 故障降级（fail-open）

Redis 不可用（连接池耗尽、超时、实例故障）时亲和逻辑整体跳过：

- 读失败 → 视为未命中 → 回退现有 `SelectTarget` 加权随机（亲和暂时丧失，与 SC10 在 Redis 故障时行为一致）；
- 写绑定 / 惩罚失败 → 跳过，记 `ReqAiTargetAffinityRedisErr`；
- 全程不报错、不阻断请求；Redis 恢复后绑定机制自动回归。

## 9. 监控与日志

计数器（仿 SC10 命名风格）：

| 指标 | 含义 |
|------|------|
| `ReqAiTargetAffinityEnabled` | 亲和规则处理的请求数 |
| `ReqAiTargetAffinityBindHit` / `BindMiss` | 绑定命中 / 未命中（选址写绑定）次数 |
| `ReqAiTargetAffinitySessionMiss` | 会话标识提取失败回退随机的请求数 |
| `ReqAiTargetAffinityPenalty{reason}` | 惩罚置位 / 解绑次数（429 / 5xx / auth） |
| `ReqAiTargetAffinityRedisErr` | Redis 操作失败次数 |
| `ReqAiTargetAffinityTargetSelected{rule,cluster,model,mode}` | 各 target 选中次数，`mode=affinity/random/fallback` |

访问日志：记录亲和选中 target、重绑/惩罚事件，且**必须能区分四种路径**——亲和未开启 / 无会话标识 / 绑定缺失（首次选址）/ 跟随绑定（"沉默不可与未咨询区分"）；不含 session 标识明文。另解析响应 `usage.prompt_cache_hit_tokens` 按 target 统计 cache 命中 token 占比，用于验证亲和收益。

## 10. 注意事项

1. **热点 Key 倾斜**：按 `api_key` 回退会话标识时，同一 Key 的并发会话全部被钉在同一 target；引导调用方传专用会话头，并观察分布偏差指标。
2. **权重变更不即时迁移**：存量绑定维持到 TTL 过期或 target 失效，与 SC10 一致；如需加速再均衡，运维批量删除绑定（`bfe:ai:target_affinity:*`）。
3. **Redis 压力**：每请求 1 次 GET + 低频 SETNX/DELETE/EXPIRE；网关 Redis 已有配额/限流/SC10 等高吞吐访问，增量占比小；监控 `RedisErr` 与延迟。
4. **规则删除/改名**：绑定 key 含 `rule_name`，规则删除后其绑定成为孤儿，靠 TTL 自然过期（前缀隔离，不影响其他规则）。
5. **惩罚粒度**：一期惩罚按 SC10 分档语义平移，无独立的集群健康信号联动；集群健康联动列为远期方向。
