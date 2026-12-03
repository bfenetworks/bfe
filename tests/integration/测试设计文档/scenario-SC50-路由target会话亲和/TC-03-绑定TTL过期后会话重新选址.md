# TC-03 绑定 TTL 过期后会话重新选址

## 用例编号与名称

TC-03 绑定 TTL 过期后会话重新选址

## 所属场景

SC50 路由多 Target 会话亲和（Target Affinity）

## 版本声明

- `bfe`：当前源码版本（v1.11.0-dev）

## 测试目的

验证绑定 `BindingTTLSeconds` 到期后绑定自然消失，同会话后续请求重新加权随机选址（写新绑定），实现闲置会话的缓慢再均衡。

## 运行模式

单组件模式：仅启动真实 `bfe` 进程与嵌入式 Redis。

## 前置条件

1. 同 TC-01，但 `TargetAffinity.BindingTTLSeconds=2`。

## 配置构造

- `BindingTTLSeconds=2`；其余同 TC-01。

## BFE 请求

1. 发送 10 次请求（`X-Session-Id: sess-tc03`），记录被命中的 cluster。
2. 等待 3 秒（超过 TTL）。
3. 再发送 10 次请求（同一会话 ID）。

## 预期结果

- 步骤 1 与步骤 3 的请求全部 200，且各自内部 10 次全部落在同一 cluster（步骤 3 为重新选址后的新绑定，可与步骤 1 相同或不同，取决于加权随机结果）。
- 步骤 2 之后、步骤 3 之前，原绑定键已过期消失（TTL=2）。
- `ReqAiTargetAffinityBindMiss = 2`（两次首访各一次），`BindHit = 18`。

## 清理

停止 `bfe` 进程、mock 后端与嵌入式 Redis，删除临时目录。
