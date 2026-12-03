# mod_ai_route 规则配置

## 配置简介

`ai_route.data` 是 `mod_ai_route` 模块的规则配置文件。

## 配置描述

| 配置项                                       | 类型    | 参数含义                             | 必填 | 补充描述                                                     | 合法性条件                                                   |
| -------------------------------------------- | ------- | ------------------------------------ | ---- | ------------------------------------------------------------ | ------------------------------------------------------------ |
| Version                                      | String  | 配置文件版本                         | Y    | 通常采用时间戳格式，如 `20260720150000`                      | 类型为 [Version](../00-common.md#5-配置文件版本version)         |
| TargetAffinity                               | Object  | 多 target 会话亲和全局配置           | N    | 缺省表示关闭，行为同逐请求加权随机；详见下文「TargetAffinity 配置说明」 | 字段级校验失败则整个数据文件加载失败 |
| TargetAffinity.Enabled                       | Bool    | 是否启用多 target 会话亲和           | N    | 默认 `false`                                                 | -                                                            |
| TargetAffinity.SessionKeyType                | String  | 会话标识来源                         | N    | 可选值：`header`、`api_key`、`ip`，默认 `api_key`            | 取值范围为 `header`、`api_key`、`ip`                         |
| TargetAffinity.SessionKeyHeader              | String  | 会话标识请求头名称                   | 条件必填 | `SessionKeyType=header` 时必填；其他取值时可为空，非空仍须为合法头名 | 合法 HTTP 头名（`[A-Za-z0-9-]`，不以 `-` 开头/结尾）         |
| TargetAffinity.SessionKeyFallback            | String  | 取不到会话标识时的回退来源           | N    | 可选值：`api_key`、`ip`、`none`，默认 `none`（取不到则该请求走加权随机） | 取值范围为 `api_key`、`ip`、`none`                           |
| TargetAffinity.BindingTTLSeconds             | Integer | 会话绑定 TTL（秒），滑动续期         | N    | 默认 `600`                                                   | 取值范围 [1, 86400]                                          |
| TargetAffinity.FailoverReselect              | Bool    | 首选 target 被惩罚/摘除时，是否删除本会话绑定并重新选址 | N | 默认 `true`；`false` 时仅降级链逃逸、绑定不变               | -                                                            |
| route_rules                                  | Object  | 路由表集合                           | Y    | -                                                            | -                                                            |
| route_rules{k}                               | String  | 路由表名称                           | Y    | -                                                            | -                                                            |
| route_rules{v}                               | Object  | 路由表详细信息                       | Y    | -                                                            | -                                                            |
| route_rules{v}.type                          | String  | 路由表类型                           | Y    | 可选值：`apikey`、`entity`、`global`                         | 取值范围为 `apikey`、`entity`、`global`                      |
| route_rules{v}.owner                         | String  | 路由表所有者                         | Y    | -                                                            | -                                                            |
| route_rules{v}.rules                         | Array   | 路由规则列表                         | Y    | -                                                            | -                                                            |
| route_rules{v}.rules[]                       | Object  | 路由规则                             | Y    | -                                                            | -                                                            |
| route_rules{v}.rules[].name                  | String  | 规则名称                             | Y    | -                                                            | -                                                            |
| route_rules{v}.rules[].Cond                  | String  | 匹配请求的条件                       | Y    | 语法详见 [Condition](../../condition/condition_grammar.md)   | -                                                            |
| route_rules{v}.rules[].targets               | Array   | 目标后端集群和模型列表               | Y    | -                                                            | -                                                            |
| route_rules{v}.rules[].targets[]             | Object  | 目标后端集群和模型                   | Y    | -                                                            | -                                                            |
| route_rules{v}.rules[].targets[].ClusterName | String  | 目标集群名称                         | Y    | -                                                            | -                                                            |
| route_rules{v}.rules[].targets[].Model       | String  | 目标模型名称                         | N    | 为空表示不指定模型                                           | -                                                            |
| route_rules{v}.rules[].targets[].Weight      | Integer | 权重                                 | Y    | -                                                            | 类型为 [Weight](../00-common.md#8-权重weight)；同一规则下权重之和须大于 0 |
| route_rules{v}.rules[].fallbacks             | Array   | fallback 目标列表                    | N    | 为空表示无 fallback                                          | -                                                            |
| route_rules{v}.rules[].fallbacks[]           | Object  | fallback 目标                        | N    | -                                                            | -                                                            |
| route_rules{v}.rules[].fallbacks[].ClusterName | String | fallback 集群名称                   | Y    | -                                                            | -                                                            |
| route_rules{v}.rules[].fallbacks[].Model     | String  | fallback 模型名称                    | N    | 为空表示不指定模型                                           | -                                                            |
| ApikeyRouteTableBindings                     | Object  | apikey 到路由表名称列表的绑定关系    | N    | 为空表示无 apikey 绑定                                       | -                                                            |
| ApikeyRouteTableBindings{k}                  | String  | apikey                               | Y    | -                                                            | -                                                            |
| ApikeyRouteTableBindings{v}                  | Array   | 该 apikey 绑定的路由表名称列表       | Y    | 按顺序匹配对应路由表                                         | -                                                            |
| ApikeyRouteTableBindings{v}[]                | String  | 路由表名称                           | Y    | 须为 `route_rules` 中已定义的名称                           | -                                                            |

## TargetAffinity 配置说明

`TargetAffinity` 是全局开关，开启后对**所有路由规则**生效，但仅作用于命中规则中 **target 数 ≥ 2** 的请求（单 target 规则无调度问题，行为不变）。开启后，携带会话标识的请求不再逐请求加权随机，而是经 **Redis 会话绑定**稳定路由到同一 target，以提升跨集群 KV cache（prefix cache）命中率。

行为语义：

- **会话绑定**：绑定未命中时在候选集（规则 targets 剔除零权重与惩罚中的 target）上加权随机选址，并以 SETNX 写入绑定（首写者胜出）；绑定命中后滑动续期，TTL 由 `BindingTTLSeconds` 决定。绑定闲置到期自动释放，实现缓慢再均衡。
- **会话标识**：按 `SessionKeyType` 提取（`header`：读取 `SessionKeyHeader` 指定请求头；`api_key`：API-Key 维度标识；`ip`：客户端源 IP）；取不到时按 `SessionKeyFallback` 回退一次；仍为空则该请求回退加权随机（不报错）。
- **故障逃逸**：首选 target 转发失败（耗尽降级链）时按失败类型分档惩罚（429→60s、鉴权类→300s、5xx→300s）并删除会话绑定；`FailoverReselect=false` 时仅降级链逃逸、绑定不变（不推荐）。客户端主动断开（cancel）不解绑、不惩罚。
- **Redis 依赖与 fail-open**：复用 `bfe.conf [AIKeyAffinity]` 配置的 Redis 连接；绑定 key 命名空间为 `bfe:ai:target_affinity`（与 Key 亲和的 `bfe:ai:key_affinity` 隔离）。Redis 不可用时亲和逻辑整体跳过，回退为加权随机，不报错、不断流。
- **兼容性**：字段缺省或 `Enabled=false` 时行为与未配置完全一致；旧版本 BFE 忽略该未知字段，滚动升级无顺序要求。

## 配置示例

```json
{
    "Version": "20260720150000",
    "TargetAffinity": {
        "Enabled": true,
        "SessionKeyType": "header",
        "SessionKeyHeader": "X-Session-Id",
        "SessionKeyFallback": "api_key",
        "BindingTTLSeconds": 600,
        "FailoverReselect": true
    },
    "route_rules": {
        "apikey_ak_user_a": {
            "type": "apikey",
            "owner": "ak_user_a",
            "rules": [
                {
                    "name": "user_a-rule1",
                    "Cond": "req_host_in(\"api.example.org\")",
                    "targets": [
                        {
                            "ClusterName": "cluster_deepseek_a",
                            "Model": "deepseek-v4-pro",
                            "Weight": 70
                        },
                        {
                            "ClusterName": "cluster_deepseek_b",
                            "Model": "deepseek-v4-pro",
                            "Weight": 30
                        }
                    ],
                    "fallbacks": [
                        {
                            "ClusterName": "cluster_deepseek_c",
                            "Model": "deepseek-v3.2"
                        }
                    ]
                }
            ]
        },
        "entity_dept_ai": {
            "type": "entity",
            "owner": "dept_ai",
            "rules": [
                {
                    "name": "dept_ai-default",
                    "Cond": "default_t()",
                    "targets": [
                        {
                            "ClusterName": "cluster_dept_ai",
                            "Model": "",
                            "Weight": 100
                        }
                    ],
                    "fallbacks": []
                }
            ]
        },
        "global_default": {
            "type": "global",
            "owner": "global",
            "rules": [
                {
                    "name": "global-default",
                    "Cond": "default_t()",
                    "targets": [
                        {
                            "ClusterName": "cluster_global",
                            "Model": "",
                            "Weight": 100
                        }
                    ],
                    "fallbacks": []
                }
            ]
        }
    },
    "ApikeyRouteTableBindings": {
        "ak_user_a": [
            "apikey_ak_user_a",
            "global_default"
        ],
        "ak_user_b": [
            "entity_dept_ai",
            "global_default"
        ]
    }
}
```
