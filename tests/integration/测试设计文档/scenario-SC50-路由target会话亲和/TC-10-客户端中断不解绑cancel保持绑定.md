# TC-10 客户端中断不解绑（cancel 保持绑定）

## 用例编号与名称

TC-10 客户端中断不解绑（cancel 保持绑定）

## 所属场景

SC50 路由多 Target 会话亲和（Target Affinity）

## 版本声明

- `bfe`：当前源码版本（v1.11.0-dev）

## 测试目的

验证客户端主动断开（连接被客户端中止）时，不解绑、不惩罚：绑定保持，同会话下一请求仍落在原 target（取消不代表 target 不可用）。

## 运行模式

单组件模式：仅启动真实 `bfe` 进程与嵌入式 Redis。

## 前置条件

1. 同 TC-01。
2. `cluster_target_a` 的 mock 后端支持"挂起不响应"模式（用于触发客户端等待后断开）。

## 配置构造

- 同 TC-01。

## BFE 请求

1. 发送 1 次正常请求（`X-Session-Id: sess-tc10`），确认绑定到 `cluster_target_a`。
2. 将 `cluster_target_a` 切换为挂起模式（接收请求后不返回）。
3. 发送 1 次请求（`sess-tc10`，流式），在首 token 前由客户端主动断开连接。
4. 将 `cluster_target_a` 切回 200。
5. 再发送 1 次请求（`sess-tc10`）。

## 预期结果

- 步骤 3：客户端断开，请求失败（客户端侧）。
- 步骤 4 检查：会话绑定键仍存在，无 `penalty:cluster_target_a` 键；`ReqAiTargetAffinityUnbind` 相对步骤 1 后无增长。
- 步骤 5：200，仍由 `cluster_target_a` 服务（绑定未被取消清除）。

## 清理

停止 `bfe` 进程、mock 后端与嵌入式 Redis，删除临时目录。
