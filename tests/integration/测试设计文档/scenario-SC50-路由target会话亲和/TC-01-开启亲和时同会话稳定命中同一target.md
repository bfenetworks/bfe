# TC-01 开启亲和时同会话稳定命中同一 target

## 用例编号与名称

TC-01 开启亲和时同会话稳定命中同一 target

## 所属场景

SC50 路由多 Target 会话亲和（Target Affinity）

## 版本声明

- `bfe`：当前源码版本（v1.11.0-dev）

## 测试目的

验证 `TargetAffinity.Enabled=true` 时，同一 `X-Session-Id` 的连续请求被绑定到同一 `(cluster, model)`，不再逐请求加权随机分散。

## 运行模式

单组件模式：仅启动真实 `bfe` 进程与嵌入式 Redis。

## 前置条件

1. 已编译 `bfe` 可执行文件，`bfe.conf` 已配置 `[AIKeyAffinity]` 指向嵌入式 Redis。
2. mock 后端 `cluster_target_a`、`cluster_target_b` 已启动，返回 200。
3. `ai_route.data`：`global_default` 的 targets 为 `cluster_target_a`(70) / `cluster_target_b`(30)，顶层 `TargetAffinity.Enabled=true`、`SessionKeyType=header`、`SessionKeyHeader=X-Session-Id`、`SessionKeyFallback=api_key`、`BindingTTLSeconds=600`、`FailoverReselect=true`。
4. `ak_target_affinity` 已绑定到 `global_default`。

## 配置构造

- 见前置条件 3；两个 cluster 各配单把 Key（`key-a` / `key-b`）。

## BFE 请求

连续发送 50 次 POST 请求（同一 `X-Session-Id: sess-tc01`）：

| Host | Path | Authorization | Header | Body |
|------|------|---------------|--------|------|
| `target-affinity.example.org` | `/v1/chat/completions` | `Bearer ak_target_affinity` | `X-Session-Id: sess-tc01` | `{"model":"gpt-4"}` |

## 预期结果

- 50 次请求全部返回 200。
- 50 次请求全部由 `cluster_target_a`、`cluster_target_b` 两者之一服务（mock 命中计数一个为 50、一个为 0）。
- Redis 存在一条 `bfe:ai:target_affinity:*` 绑定，value 为被命中 cluster 的身份（`cluster_target_x|`）。
- `proxy_state` 计数：`ReqAiTargetAffinityBindMiss ≥ 1`（首访选址写绑定），`ReqAiTargetAffinityBindHit = 49`，`ReqAiTargetAffinitySessionMiss = 0`。

## 清理

停止 `bfe` 进程、mock 后端与嵌入式 Redis，删除临时目录。
