# mod_ai_route Rule Configuration

## Introduction

`ai_route.data` is the rule configuration file of the `mod_ai_route` module, used to configure AI routing tables and apikey-to-routing-table bindings.

## Configuration Description

| Configuration Item | Type | Meaning | Required | Supplementary Description | Validity Condition |
| ------------------ | ---- | ------- | -------- | ------------------------- | ------------------ |
| Version | String | Version of the configuration file | Y | Usually a timestamp, e.g. `20260720150000` | Type is [Version](../00-common.md#5-version) |
| TargetAffinity | Object | Global configuration for multi-target session affinity | N | Absent means disabled (behavior identical to per-request weighted random); see "TargetAffinity Configuration" below | A field-level validation failure rejects the whole data file |
| TargetAffinity.Enabled | Bool | Enable multi-target session affinity | N | Default `false` | - |
| TargetAffinity.SessionKeyType | String | Source of the session identifier | N | Valid values: `header`, `api_key`, `ip`; default `api_key` | Must be one of `header`, `api_key`, `ip` |
| TargetAffinity.SessionKeyHeader | String | Request header carrying the session identifier | Conditional | Required when `SessionKeyType=header`; otherwise may be empty, but a non-empty value must still be a valid header name | Valid HTTP header name (`[A-Za-z0-9-]`, no leading/trailing `-`) |
| TargetAffinity.SessionKeyFallback | String | Fallback source when the session identifier is absent | N | Valid values: `api_key`, `ip`, `none`; default `none` (the request falls back to weighted random) | Must be one of `api_key`, `ip`, `none` |
| TargetAffinity.BindingTTLSeconds | Integer | TTL of the session binding in seconds, renewed on hit | N | Default `600` | Range [1, 86400] |
| TargetAffinity.FailoverReselect | Bool | When the bound target is penalized/removed, whether to drop the binding and re-select | N | Default `true`; `false` escapes only via the fallback chain and keeps the binding | - |
| route_rules | Object | Collection of routing tables | Y | - | - |
| route_rules{k} | String | Routing table name | Y | - | - |
| route_rules{v} | Object | Detailed routing table information | Y | - | - |
| route_rules{v}.type | String | Routing table type | Y | Valid values: `apikey`, `entity`, `global` | Value must be one of `apikey`, `entity`, `global` |
| route_rules{v}.owner | String | Owner of routing table | Y | - | - |
| route_rules{v}.rules | Array | List of routing rules | Y | - | - |
| route_rules{v}.rules[] | Object | A routing rule | Y | - | - |
| route_rules{v}.rules[].name | String | Rule name | Y | - | - |
| route_rules{v}.rules[].Cond | String | Condition to match the request | Y | Syntax see [Condition](../../condition/condition_grammar.md) | - |
| route_rules{v}.rules[].targets | Array | List of target backend clusters and models | Y | - | - |
| route_rules{v}.rules[].targets[] | Object | A target backend cluster and model | Y | - | - |
| route_rules{v}.rules[].targets[].ClusterName | String | Target cluster name | Y | - | - |
| route_rules{v}.rules[].targets[].Model | String | Target model name | N | Empty means no specific model | - |
| route_rules{v}.rules[].targets[].Weight | Integer | Weight | Y | - | Type is [Weight](../00-common.md#8-weight); the sum of weights under the same rule must be greater than 0 |
| route_rules{v}.rules[].fallbacks | Array | List of fallback targets | N | Empty means no fallback | - |
| route_rules{v}.rules[].fallbacks[] | Object | A fallback target | N | - | - |
| route_rules{v}.rules[].fallbacks[].ClusterName | String | Fallback cluster name | Y | - | - |
| route_rules{v}.rules[].fallbacks[].Model | String | Fallback model name | N | Empty means no specific model | - |
| ApikeyRouteTableBindings | Object | Binding from apikey to list of routing table names | N | Empty means no apikey binding | - |
| ApikeyRouteTableBindings{k} | String | apikey | Y | - | - |
| ApikeyRouteTableBindings{v} | Array | List of routing table names bound to the apikey | Y | Match routing tables in order | - |
| ApikeyRouteTableBindings{v}[] | String | Routing table name | Y | Must be a name defined in `route_rules` | - |

## TargetAffinity Configuration

`TargetAffinity` is a global switch. When enabled it applies to **all routing rules**, but only to requests whose matched rule has **2 or more targets** (single-target rules are unaffected). Enabled requests carrying a session identifier are routed via a **Redis session binding** to the same target consistently, instead of per-request weighted random, improving cross-cluster KV cache (prefix cache) hit rate.

Behavior:

- **Session binding**: on a binding miss, one target is selected by weighted random from the candidate set (rule targets excluding zero-weight and penalized ones) and written with SETNX (first writer wins). On a hit, the binding is renewed with TTL `BindingTTLSeconds`. Expired bindings of idle sessions are released naturally, enabling slow rebalancing.
- **Session identifier**: extracted per `SessionKeyType` (`header`: read the `SessionKeyHeader` request header; `api_key`: API-Key level identifier; `ip`: client source IP); on absence, falls back once per `SessionKeyFallback`; if still empty, the request falls back to weighted random (no error).
- **Failure escape**: when the bound target fails (fallback chain exhausted), a typed penalty is applied (429→60s, auth→300s, 5xx→300s) and the session binding is dropped; with `FailoverReselect=false` the request escapes only via the fallback chain and the binding is kept (not recommended). A client-initiated abort (cancel) neither drops nor penalizes the binding.
- **Redis dependency and fail-open**: reuses the Redis connection configured in `bfe.conf [AIKeyAffinity]`; binding keys live in the `bfe:ai:target_affinity` namespace (isolated from key affinity's `bfe:ai:key_affinity`). When Redis is unavailable, affinity is skipped entirely and selection falls back to weighted random — no error, no interruption.
- **Compatibility**: with the field absent or `Enabled=false`, behavior is identical to an unconfigured system; older BFE versions ignore the unknown field, so rolling upgrades require no ordering.

## Configuration Example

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
