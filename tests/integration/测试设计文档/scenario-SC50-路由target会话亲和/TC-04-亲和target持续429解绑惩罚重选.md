# TC-04 亲和 target 持续 429：解绑 + 惩罚 + 重选

## 用例编号与名称

TC-04 亲和 target 持续 429：解绑 + 惩罚 + 重选（FailoverReselect=true）

## 所属场景

SC50 路由多 Target 会话亲和（Target Affinity）

## 版本声明

- `bfe`：当前源码版本（v1.11.0-dev）

## 测试目的

验证首选 target 故障时：请求经降级链由其余 target 救回；会话绑定被删除；失败 target 被分档惩罚（429→60s）；惩罚期内新会话不再选中该 target。

## 运行模式

单组件模式：仅启动真实 `bfe` 进程与嵌入式 Redis。

## 前置条件

1. 同 TC-01（`FailoverReselect=true`）。
2. `cluster_target_a` 的 mock 后端可切换为持续返回 429（OpenAI 错误体）。

## 配置构造

- 同 TC-01；`cluster_target_b` 返回 200。

## BFE 请求

1. 发送 1 次请求（`X-Session-Id: sess-tc04`），确认绑定到 `cluster_target_a`（可通过先发请求观测或直接向 Redis 预写绑定 `cluster_target_a|`）。
2. 将 `cluster_target_a` 切换为 429。
3. 再发送 1 次请求（同一会话 ID）。
4. 发送 30 次新会话请求（不同 `X-Session-Id`）。

## 预期结果

- 步骤 3：请求最终返回 200，由 `cluster_target_b` 服务（降级链：其余 targets 互备）。
- 步骤 3 后：原会话绑定键已删除；Redis 存在 `bfe:ai:target_affinity:penalty:cluster_target_a|`，TTL ≤ 60。
- 步骤 4：30 次请求全部落在 `cluster_target_b`（`cluster_target_a` 惩罚期内被剔除候选集）。
- 计数：`ReqAiTargetAffinityUnbind ≥ 1`、`ReqAiTargetAffinityPenalty429 ≥ 1`。

## 清理

停止 `bfe` 进程、mock 后端与嵌入式 Redis，删除临时目录。
