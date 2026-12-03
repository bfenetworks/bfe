# TC-05 FailoverReselect=false 时仅降级链逃逸、绑定不变

## 用例编号与名称

TC-05 FailoverReselect=false 时仅降级链逃逸、绑定不变

## 所属场景

SC50 路由多 Target 会话亲和（Target Affinity）

## 版本声明

- `bfe`：当前源码版本（v1.11.0-dev）

## 测试目的

验证 `FailoverReselect=false` 时，首选 target 故障仅通过既有降级链逃逸请求层面，不解绑、不惩罚，同会话下一请求的首选仍是原绑定 target。

## 运行模式

单组件模式：仅启动真实 `bfe` 进程与嵌入式 Redis。

## 前置条件

1. 同 TC-04，但 `TargetAffinity.FailoverReselect=false`。

## 配置构造

- `FailoverReselect=false`；其余同 TC-01。

## BFE 请求

1. 预写/确认会话 `sess-tc05` 绑定到 `cluster_target_a`。
2. 将 `cluster_target_a` 切换为 429。
3. 发送 1 次请求（`sess-tc05`）——预期由 `cluster_target_b` 救回 200。
4. 检查 Redis：绑定键仍存在（value 不变），无 `penalty:cluster_target_a` 键。
5. 将 `cluster_target_a` 切回 200。
6. 再发送 1 次请求（`sess-tc05`）。

## 预期结果

- 步骤 3：200，由 `cluster_target_b` 服务。
- 步骤 4：绑定键保持，无惩罚键；`ReqAiTargetAffinityUnbind = 0`。
- 步骤 6：200，由 `cluster_target_a` 服务（绑定仍生效，亲和回归）。

## 清理

停止 `bfe` 进程、mock 后端与嵌入式 Redis，删除临时目录。
