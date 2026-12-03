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
	"fmt"

	"github.com/bfenetworks/bfe/bfe_basic"
	"github.com/bfenetworks/bfe/bfe_util"
)

const (
	defaultTargetAffinityBindingTTL = 600
	minTargetAffinityBindingTTL     = 1
	maxTargetAffinityBindingTTL     = 86400
)

// convertTargetAffinity validates the TargetAffinity DTO and converts it to
// the runtime representation, applying defaults for absent fields. A nil DTO
// means the feature is disabled and yields a nil runtime config.
func convertTargetAffinity(f *TargetAffinityFile) (*bfe_basic.AiTargetAffinity, error) {
	if f == nil {
		return nil, nil
	}

	aff := &bfe_basic.AiTargetAffinity{
		Enabled:            f.Enabled,
		SessionKeyType:     f.SessionKeyType,
		SessionKeyHeader:   f.SessionKeyHeader,
		SessionKeyFallback: f.SessionKeyFallback,
		BindingTTLSeconds:  f.BindingTTLSeconds,
		FailoverReselect:   true,
	}

	if aff.SessionKeyType == "" {
		aff.SessionKeyType = bfe_basic.AiTargetAffinityKeyAPIKey
	}
	switch aff.SessionKeyType {
	case bfe_basic.AiTargetAffinityKeyHeader, bfe_basic.AiTargetAffinityKeyAPIKey, bfe_basic.AiTargetAffinityKeyIP:
	default:
		return nil, fmt.Errorf("invalid SessionKeyType %q", f.SessionKeyType)
	}

	// SessionKeyHeader is required (and must be a valid header name) when the
	// session key comes from a header. For other sources it may stay empty,
	// but a non-empty value must still be a valid header name.
	if aff.SessionKeyHeader != "" || aff.SessionKeyType == bfe_basic.AiTargetAffinityKeyHeader {
		if !validAffinityHeaderName(aff.SessionKeyHeader) {
			return nil, fmt.Errorf("invalid SessionKeyHeader %q", f.SessionKeyHeader)
		}
	}

	if aff.SessionKeyFallback == "" {
		aff.SessionKeyFallback = bfe_basic.AiTargetAffinityFallbackNone
	}
	switch aff.SessionKeyFallback {
	case bfe_basic.AiTargetAffinityFallbackAPIKey, bfe_basic.AiTargetAffinityFallbackIP, bfe_basic.AiTargetAffinityFallbackNone:
	default:
		return nil, fmt.Errorf("invalid SessionKeyFallback %q", f.SessionKeyFallback)
	}

	if aff.BindingTTLSeconds == 0 {
		aff.BindingTTLSeconds = defaultTargetAffinityBindingTTL
	}
	if aff.BindingTTLSeconds < minTargetAffinityBindingTTL || aff.BindingTTLSeconds > maxTargetAffinityBindingTTL {
		return nil, fmt.Errorf("BindingTTLSeconds %d out of range [%d, %d]",
			aff.BindingTTLSeconds, minTargetAffinityBindingTTL, maxTargetAffinityBindingTTL)
	}

	if f.FailoverReselect != nil {
		aff.FailoverReselect = *f.FailoverReselect
	}

	return aff, nil
}

// validAffinityHeaderName reports whether s is a valid HTTP header name:
// non-empty, at most 64 chars, letters/digits/hyphen only, no leading or
// trailing hyphen.
func validAffinityHeaderName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if !isLetter && !isDigit && c != '-' {
			return false
		}
	}
	return s[0] != '-' && s[len(s)-1] != '-'
}

func AiRouteDataLoad(fileName string) (*AiRouteData, error) {
	var file AiRouteDataFile

	if err := bfe_util.LoadJsonFile(fileName, &file); err != nil {
		return nil, fmt.Errorf("LoadJsonFile(): err[%s]", err.Error())
	}

	aff, err := convertTargetAffinity(file.TargetAffinity)
	if err != nil {
		return nil, fmt.Errorf("TargetAffinity: %s", err.Error())
	}

	data := &AiRouteData{
		Version:                  file.Version,
		TargetAffinity:           aff,
		RouteRules:               make(map[string]RouteTable, len(file.RouteRules)),
		ApikeyRouteTableBindings: file.ApikeyRouteTableBindings,
	}

	for key, tableFile := range file.RouteRules {
		rules := make([]RouteRule, len(tableFile.Rules))
		for i, ruleFile := range tableFile.Rules {
			rules[i] = RouteRule{
				Name:      ruleFile.Name,
				CondStr:   ruleFile.Cond,
				Targets:   ruleFile.Targets,
				Fallbacks: ruleFile.Fallbacks,
			}
		}
		data.RouteRules[key] = RouteTable{
			Type:  tableFile.Type,
			Owner: tableFile.Owner,
			Rules: rules,
		}
	}

	return data, nil
}
