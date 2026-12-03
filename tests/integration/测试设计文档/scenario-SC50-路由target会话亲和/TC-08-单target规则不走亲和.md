# TC-08 单 target 规则不走亲和

## 用例编号与名称

TC-08 单 target 规则不走亲和（零绑定零计数）

## 所属场景

SC50 路由多 Target 会话亲和（Target Affinity）

## 版本声明

- `bfe`：当前源码版本（v1.11.0-dev）

## 测试目的

验证命中规则只有一个 target 时（即使 `TargetAffinity.Enabled=true`），行为完全不变：不读不写 Redis 绑定，不产生亲和计数。

## 运行模式

单组件模式：仅启动真实 `bfe` 进程与嵌入式 Redis。

## 前置条件

1. 同 TC-01，但 `global_default` 的 targets 简化为 `cluster_target_a`(100) 单 target。

## 配置构造

- targets = `cluster_target_a`(100)；`TargetAffinity.Enabled=true` 不变。

## BFE 请求

连续发送 20 次 POST 请求（带 `X-Session-Id`），构造同 TC-01。

## 预期结果

- 20 次请求全部 200，全部由 `cluster_target_a` 服务。
- Redis 无任何 `bfe:ai:target_affinity:*` 键。
- 全部 `ReqAiTargetAffinity*` 计数为 0。

## 清理

停止 `bfe` 进程、mock 后端与嵌入式 Redis，删除临时目录。
