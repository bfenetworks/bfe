# TC-06 不同 API-Key 同会话 ID 绑定隔离

## 用例编号与名称

TC-06 不同 API-Key 同会话 ID 绑定隔离

## 所属场景

SC50 路由多 Target 会话亲和（Target Affinity）

## 版本声明

- `bfe`：当前源码版本（v1.11.0-dev）

## 测试目的

验证绑定 key 混入 API-Key 身份哈希：不同 API-Key（ClientKeyId）使用相同 `X-Session-Id` 时各自独立绑定，互不影响（防串绑）。

## 运行模式

单组件模式：仅启动真实 `bfe` 进程与嵌入式 Redis。

## 前置条件

1. 同 TC-01；`ak_target_affinity` 与 `ak_target_affinity_2` 均绑定 `global_default`，在 `token_rule.data` 中对应不同 `key_id`。

## 配置构造

- 同 TC-01。

## BFE 请求

1. `Bearer ak_target_affinity` + `X-Session-Id: shared-sess`，发送 10 次。
2. `Bearer ak_target_affinity_2` + `X-Session-Id: shared-sess`，发送 10 次。

## 预期结果

- 两组请求各自内部 10 次全部落在同一 cluster。
- Redis 存在**两条**不同的 `bfe:ai:target_affinity:*` 绑定键（sha256 因 owner_identity 不同而不同）。
- 两组命中的 cluster 可以不同（各自独立加权随机选址），互不受对方绑定影响。

## 清理

停止 `bfe` 进程、mock 后端与嵌入式 Redis，删除临时目录。
