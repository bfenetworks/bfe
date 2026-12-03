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
	"testing"

	"github.com/bfenetworks/bfe/bfe_basic"
)

func TestAiRouteDataLoadValid(t *testing.T) {
	fileName := "testdata/mod_ai_route/ai_route.data"
	data, err := AiRouteDataLoad(fileName)
	if err != nil {
		t.Fatalf("expected no error, got: %s", err)
	}

	if data.Version != "20260720150000" {
		t.Errorf("Version mismatch: expected 20260720150000, got %s", data.Version)
	}

	if len(data.RouteRules) != 3 {
		t.Errorf("RouteRules count: expected 3, got %d", len(data.RouteRules))
	}

	if len(data.ApikeyRouteTableBindings) != 3 {
		t.Errorf("Bindings count: expected 3, got %d", len(data.ApikeyRouteTableBindings))
	}

	apikeyTable, ok := data.RouteRules["apikey_ak_user_a"]
	if !ok {
		t.Fatal("route rule apikey_ak_user_a not found")
	}
	if apikeyTable.Type != RouteTypeApikey {
		t.Errorf("apikey_ak_user_a type: expected apikey, got %s", apikeyTable.Type)
	}
	if len(apikeyTable.Rules) != 1 {
		t.Errorf("apikey_ak_user_a rules count: expected 1, got %d", len(apikeyTable.Rules))
	}
}

func TestAiRouteDataLoadFileNotFound(t *testing.T) {
	if _, err := AiRouteDataLoad("testdata/mod_ai_route/non_existent.data"); err == nil {
		t.Error("expected error for non-existent file")
	}
}

func TestAiRouteDataLoadTargetAffinity(t *testing.T) {
	data, err := AiRouteDataLoad("testdata/mod_ai_route/ai_route.data.target_affinity")
	if err != nil {
		t.Fatalf("expected no error, got: %s", err)
	}

	aff := data.TargetAffinity
	if aff == nil {
		t.Fatal("expected TargetAffinity to be set")
	}
	if !aff.Enabled {
		t.Error("expected Enabled true")
	}
	if aff.SessionKeyType != bfe_basic.AiTargetAffinityKeyHeader {
		t.Errorf("SessionKeyType: expected header, got %s", aff.SessionKeyType)
	}
	if aff.SessionKeyHeader != "X-Session-Id" {
		t.Errorf("SessionKeyHeader: expected X-Session-Id, got %s", aff.SessionKeyHeader)
	}
	if aff.SessionKeyFallback != bfe_basic.AiTargetAffinityFallbackAPIKey {
		t.Errorf("SessionKeyFallback: expected api_key, got %s", aff.SessionKeyFallback)
	}
	if aff.BindingTTLSeconds != 600 {
		t.Errorf("BindingTTLSeconds: expected 600, got %d", aff.BindingTTLSeconds)
	}
	if !aff.FailoverReselect {
		t.Error("expected FailoverReselect true")
	}
}

func TestAiRouteDataLoadTargetAffinityDefaults(t *testing.T) {
	data, err := AiRouteDataLoad("testdata/mod_ai_route/ai_route.data.target_affinity_defaults")
	if err != nil {
		t.Fatalf("expected no error, got: %s", err)
	}

	aff := data.TargetAffinity
	if aff == nil {
		t.Fatal("expected TargetAffinity to be set")
	}
	if aff.SessionKeyType != bfe_basic.AiTargetAffinityKeyAPIKey {
		t.Errorf("SessionKeyType default: expected api_key, got %s", aff.SessionKeyType)
	}
	if aff.SessionKeyFallback != bfe_basic.AiTargetAffinityFallbackNone {
		t.Errorf("SessionKeyFallback default: expected none, got %s", aff.SessionKeyFallback)
	}
	if aff.BindingTTLSeconds != defaultTargetAffinityBindingTTL {
		t.Errorf("BindingTTLSeconds default: expected %d, got %d", defaultTargetAffinityBindingTTL, aff.BindingTTLSeconds)
	}
	if !aff.FailoverReselect {
		t.Error("FailoverReselect default: expected true")
	}
}

func TestAiRouteDataLoadNoTargetAffinity(t *testing.T) {
	data, err := AiRouteDataLoad("testdata/mod_ai_route/ai_route.data")
	if err != nil {
		t.Fatalf("expected no error, got: %s", err)
	}
	if data.TargetAffinity != nil {
		t.Error("expected nil TargetAffinity for legacy data file")
	}
}

func TestAiRouteDataLoadTargetAffinityInvalid(t *testing.T) {
	cases := []struct {
		file string
	}{
		{"ai_route.data.target_affinity_bad_type"},
		{"ai_route.data.target_affinity_bad_ttl"},
		{"ai_route.data.target_affinity_header_missing"},
		{"ai_route.data.target_affinity_bad_header"},
	}
	for _, c := range cases {
		if _, err := AiRouteDataLoad("testdata/mod_ai_route/" + c.file); err == nil {
			t.Errorf("%s: expected validation error, got nil", c.file)
		}
	}
}
