# TC-09 AIKeyAffinity 未配置时 fail-open

## 用例编号与名称

TC-09 AIKeyAffinity 未配置时 fail-open

## 所属场景

SC50 路由多 Target 会话亲和（Target Affinity）

## 版本声明

- `bfe`：当前源码版本（v1.11.0-dev）

## 测试目的

验证 `bfe.conf` 未配置 `[AIKeyAffinity]` 段（`srv.AIKeyAffinityRedis == nil`）时，target 亲和静默不生效：请求走加权随机，不报错、不启动失败。

## 运行模式

单组件模式：仅启动真实 `bfe` 进程（本用例不启动 Redis）。

## 前置条件

1. `bfe.conf` **不含** `[AIKeyAffinity]` 段；其余同 TC-01（`TargetAffinity.Enabled=true`）。
2. mock 后端 `cluster_target_a`、`cluster_target_b` 启动。

## 配置构造

- 无 `[AIKeyAffinity]` 段；`ai_route.data` 同 TC-01。

## BFE 请求

连续发送 100 次 POST 请求（带 `X-Session-Id`），构造同 TC-01。

## 预期结果

- BFE 正常启动，100 次请求全部 200。
- 两个 cluster 均收到请求（加权随机分散）。
- 全部 `ReqAiTargetAffinity*` 计数为 0（亲和未接入）。

## 清理

停止 `bfe` 进程与 mock 后端，删除临时目录。
