// Copyright (c) 2026 The BFE Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package mod_ai_route

import (
	"encoding/json"
	"fmt"

	"github.com/bfenetworks/bfe/bfe_basic"
	"github.com/bfenetworks/bfe/bfe_basic/condition"
)

// route table types
const (
	RouteTypeApikey = "apikey"
	RouteTypeEntity = "entity"
	RouteTypeGlobal = "global"
)

// RouteRuleFile is the JSON DTO for a single route rule.
type RouteRuleFile struct {
	Name      string                      `json:"name"`
	Cond      string                      `json:"Cond"`
	Targets   []bfe_basic.AiRouteTarget   `json:"targets"`
	Fallbacks []bfe_basic.AiRouteFallback `json:"fallbacks"`
}

// RouteTableFile is the JSON DTO for a route table.
type RouteTableFile struct {
	Type  string          `json:"type"`
	Owner string          `json:"owner"`
	Rules []RouteRuleFile `json:"rules"`
}

// AiRouteDataFile is the JSON DTO for the whole AI route data file.
type AiRouteDataFile struct {
	Version                  string                    `json:"Version"`
	TargetAffinity           *TargetAffinityFile       `json:"TargetAffinity"`
	RouteRules               map[string]RouteTableFile `json:"route_rules"`
	ApikeyRouteTableBindings map[string][]string       `json:"ApikeyRouteTableBindings"`
}

// TargetAffinityFile is the JSON DTO for the global multi-target session
// affinity configuration. Pointer fields distinguish "absent" from an
// explicit zero value so defaults can be applied (FailoverReselect defaults
// to true).
type TargetAffinityFile struct {
	Enabled            bool   `json:"Enabled"`
	SessionKeyType     string `json:"SessionKeyType"`
	SessionKeyHeader   string `json:"SessionKeyHeader"`
	SessionKeyFallback string `json:"SessionKeyFallback"`
	BindingTTLSeconds  int    `json:"BindingTTLSeconds"`
	FailoverReselect   *bool  `json:"FailoverReselect"`
}

// UnmarshalJSON accepts both the canonical BFE field name "route_rules" and
// the ai-gateway-api InnerAPI field name "RouteRules". It also normalizes
// route table type values ("api_key" -> "apikey") for compatibility.
func (f *AiRouteDataFile) UnmarshalJSON(data []byte) error {
	type rawFile AiRouteDataFile
	raw := &struct {
		*rawFile
		RouteRulesUpper map[string]RouteTableFile `json:"RouteRules"`
	}{
		rawFile: (*rawFile)(f),
	}

	if err := json.Unmarshal(data, raw); err != nil {
		return err
	}

	if f.RouteRules == nil && raw.RouteRulesUpper != nil {
		f.RouteRules = raw.RouteRulesUpper
	}

	for key, table := range f.RouteRules {
		if table.Type == "api_key" {
			table.Type = RouteTypeApikey
		}
		f.RouteRules[key] = table
	}

	return nil
}

// RouteRule is the runtime representation of a route rule with compiled condition.
type RouteRule struct {
	Name      string
	CondStr   string
	Cond      condition.Condition
	Targets   []bfe_basic.AiRouteTarget
	Fallbacks []bfe_basic.AiRouteFallback
}

// RouteTable is the runtime representation of a route table.
type RouteTable struct {
	Type  string
	Owner string
	Rules []RouteRule
}

// AiRouteData is the runtime representation of the whole AI route data.
type AiRouteData struct {
	Version                  string
	TargetAffinity           *bfe_basic.AiTargetAffinity
	RouteRules               map[string]RouteTable
	ApikeyRouteTableBindings map[string][]string
}

func (rt *RouteTable) Match(req *bfe_basic.Request) *RouteRule {
	for i := range rt.Rules {
		rule := &rt.Rules[i]
		if rule.Cond != nil && rule.Cond.Match(req) {
			return rule
		}
	}
	return nil
}

func ValidateRouteTable(table *RouteTable) error {
	switch table.Type {
	case RouteTypeApikey, RouteTypeEntity, RouteTypeGlobal:
	default:
		return fmt.Errorf("invalid route table type: %s", table.Type)
	}

	for i := range table.Rules {
		rule := &table.Rules[i]
		if rule.Name == "" {
			return fmt.Errorf("rule name empty")
		}
		if rule.CondStr == "" {
			return fmt.Errorf("rule[%s] Cond empty", rule.Name)
		}
		cond, err := condition.Build(rule.CondStr)
		if err != nil {
			return fmt.Errorf("rule[%s] build cond[%s] err: %s", rule.Name, rule.CondStr, err)
		}
		rule.Cond = cond

		if len(rule.Targets) == 0 {
			return fmt.Errorf("rule[%s] targets empty", rule.Name)
		}

		totalWeight := 0
		for _, target := range rule.Targets {
			totalWeight += target.Weight
		}
		if totalWeight != 100 {
			return fmt.Errorf("rule[%s] total weight %d != 100", rule.Name, totalWeight)
		}
	}
	return nil
}
