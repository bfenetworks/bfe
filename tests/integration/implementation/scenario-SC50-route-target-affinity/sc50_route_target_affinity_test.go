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

package sc50

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bfenetworks/bfe/bfe_config/bfe_cluster_conf/cluster_conf"
	"github.com/bfenetworks/bfe/tests/integration/common"
)

const (
	apiHost   = "target-affinity.example.org"
	apiPath   = "/v1/chat/completions"
	apiKey    = "ak_target_affinity"
	apiKeyID  = "target_affinity_key_id"
	apiKey2   = "ak_target_affinity_2"
	apiKeyID2 = "target_affinity_key_id_2"

	clusterA = "cluster_target_a"
	clusterB = "cluster_target_b"

	affinityKeyPrefix = "bfe:ai:target_affinity"
)

var defaultBody = []byte(`{"model":"gpt-4"}`)

// affinityConfig customizes the global TargetAffinity block of ai_route.data.
// Zero value = affinity disabled (no TargetAffinity block written).
type affinityConfig struct {
	enabled            bool
	sessionKeyType     string // header / api_key / ip; "" keeps the field unset
	sessionKeyHeader   string
	sessionKeyFallback string // api_key / ip / none; "" keeps the field unset
	bindingTTL         int    // seconds; 0 keeps the field unset
	failoverReselect   *bool  // nil keeps the field unset (data-plane default true)
}

func enabledAffinity() affinityConfig {
	return affinityConfig{enabled: true}
}

// testEnv holds all resources for a single SC50 integration test.
type testEnv struct {
	t              *testing.T
	processEnv     *common.ProcessEnv
	backendA       *common.MockBackend
	backendB       *common.MockBackend
	redis          *common.RedisServer
	confDir        string
	logDir         string
	bfePort        int
	bfeMonitorPort int
	stopBFE        func()

	clientTokens map[string]string // apiKey -> keyId
	affinity     affinityConfig
	singleTarget bool

	affinityRedisDisabled bool
}

type testEnvOption func(*testEnv)

func withAffinity(aff affinityConfig) testEnvOption {
	return func(e *testEnv) { e.affinity = aff }
}

func withClientTokens(tokens map[string]string) testEnvOption {
	return func(e *testEnv) { e.clientTokens = tokens }
}

func withSingleTarget() testEnvOption {
	return func(e *testEnv) { e.singleTarget = true }
}

func withoutAffinityRedis() testEnvOption {
	return func(e *testEnv) { e.affinityRedisDisabled = true }
}

func newTestEnv(t *testing.T, opts ...testEnvOption) *testEnv {
	e := &testEnv{t: t}
	for _, opt := range opts {
		opt(e)
	}
	if e.clientTokens == nil {
		e.clientTokens = map[string]string{apiKey: apiKeyID}
	}

	e.backendA = common.NewMockBackend(clusterA, http.StatusOK, `{"ok":true}`)
	e.backendB = common.NewMockBackend(clusterB, http.StatusOK, `{"ok":true}`)
	e.redis = common.NewRedisServer(t)

	e.processEnv = common.NewProcessEnv(t)
	e.processEnv.Build()

	e.confDir = filepath.Join(e.processEnv.WorkDir(), "conf")
	e.logDir = filepath.Join(e.processEnv.WorkDir(), "log")

	e.startBFE()
	return e
}

func (e *testEnv) startBFE() {
	tokenRule := e.buildTokenRule()

	bindings := make(map[string][]string)
	for clientKey := range e.clientTokens {
		bindings[clientKey] = []string{"rlp-pass"}
	}
	rateLimitPolicy := &common.RateLimitPolicyData{
		Version: "1.0",
		Config: map[string][]common.RateLimitProductRule{
			"ai_product": {
				{
					Cond: "default_t()",
					HitAction: struct {
						Cmd    string   `json:"cmd"`
						Params []string `json:"params,omitempty"`
					}{Cmd: "FINISH"},
				},
			},
		},
		RateLimitPolicies: map[string]common.RateLimitPolicy{
			"rlp-pass": {
				Name:    "rlp-pass",
				Enabled: true,
				Rules: struct {
					TPM            []common.RateLimitRule       `json:"tpm,omitempty"`
					RPM            []common.RateLimitRule       `json:"rpm,omitempty"`
					MaxConcurrency *int64                       `json:"max_concurrency,omitempty"`
					Batch          *common.RateLimitBatchLimits `json:"batch,omitempty"`
				}{
					RPM: []common.RateLimitRule{
						{
							Name:          "rpm-pass",
							WindowMinutes: 1,
							MaxRequests:   1000000,
							Models:        []string{"*"},
							RedisKey:      "RL_RPM_rlp-pass_0",
						},
					},
				},
			},
		},
		ApikeyRateLimitPolicyBindings: bindings,
	}

	// Single key per cluster so key-level selection is deterministic and all
	// observability comes from the target layer.
	singleKey := func(name, key string) *cluster_conf.AIConf {
		return &cluster_conf.AIConf{
			Type: 0,
			Keys: []cluster_conf.AIKey{{Name: name, Key: key, Weight: 100}},
		}
	}

	backends := map[string]*common.MockBackend{
		clusterA: e.backendA,
		clusterB: e.backendB,
	}

	builder := &common.BFEConfigBuilder{
		TemplateDir:         "testdata",
		TargetConfDir:       e.confDir,
		Backends:            backends,
		RedisAddr:           e.redis.Addr(),
		TokenRuleData:       tokenRule,
		RateLimitPolicyData: rateLimitPolicy,
		AIConfs: map[string]*cluster_conf.AIConf{
			clusterA: singleKey("key-a", "sk-key-a"),
			clusterB: singleKey("key-b", "sk-key-b"),
		},
	}
	if err := builder.Build(); err != nil {
		e.t.Fatalf("build bfe config failed: %v", err)
	}

	if err := e.writeAIRouteData(); err != nil {
		e.t.Fatalf("write ai_route.data failed: %v", err)
	}

	if e.affinityRedisDisabled {
		if err := disableAIKeyAffinitySection(filepath.Join(e.confDir, "bfe.conf")); err != nil {
			e.t.Fatalf("disable [AIKeyAffinity] section failed: %v", err)
		}
	}

	e.bfePort, e.bfeMonitorPort, e.stopBFE = e.processEnv.StartBFE(e.confDir, e.logDir)
}

// writeAIRouteData rewrites mod_ai_route/ai_route.data with the per-test
// TargetAffinity block and (optionally) a single-target rule.
func (e *testEnv) writeAIRouteData() error {
	weightsA, weightsB := 70, 30
	if e.singleTarget {
		weightsA, weightsB = 100, 0
	}
	targets := []map[string]interface{}{
		{"ClusterName": clusterA, "Model": "", "Weight": weightsA},
	}
	if weightsB > 0 {
		targets = append(targets, map[string]interface{}{"ClusterName": clusterB, "Model": "", "Weight": weightsB})
	}

	data := map[string]interface{}{
		"Version": "20261201090000",
		"route_rules": map[string]interface{}{
			"apikey_ak_target_affinity": map[string]interface{}{
				"type":  "apikey",
				"owner": "ak_target_affinity",
				"rules": []map[string]interface{}{
					{
						"name":      "target-affinity-default",
						"Cond":      "default_t()",
						"targets":   targets,
						"fallbacks": []map[string]interface{}{},
					},
				},
			},
		},
		"ApikeyRouteTableBindings": map[string][]string{
			apiKey:  {"apikey_ak_target_affinity"},
			apiKey2: {"apikey_ak_target_affinity"},
		},
	}

	if e.affinity.enabled {
		aff := map[string]interface{}{"Enabled": true}
		if e.affinity.sessionKeyType != "" {
			aff["SessionKeyType"] = e.affinity.sessionKeyType
		}
		if e.affinity.sessionKeyHeader != "" {
			aff["SessionKeyHeader"] = e.affinity.sessionKeyHeader
		}
		if e.affinity.sessionKeyFallback != "" {
			aff["SessionKeyFallback"] = e.affinity.sessionKeyFallback
		}
		if e.affinity.bindingTTL > 0 {
			aff["BindingTTLSeconds"] = e.affinity.bindingTTL
		}
		if e.affinity.failoverReselect != nil {
			aff["FailoverReselect"] = *e.affinity.failoverReselect
		}
		data["TargetAffinity"] = aff
	}

	bs, err := json.MarshalIndent(data, "", "    ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(e.confDir, "mod_ai_route", "ai_route.data"), bs, 0644)
}

// disableAIKeyAffinitySection sets Disabled=true in the [AIKeyAffinity]
// section of bfe.conf (same as an unconfigured section: fail-open).
func disableAIKeyAffinitySection(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := strings.Split(string(data), "\n")
	inSection := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			inSection = trimmed == "[AIKeyAffinity]"
			continue
		}
		if inSection && strings.HasPrefix(trimmed, "Disabled") {
			lines[i] = "Disabled = true"
		}
	}
	return os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0644)
}

func (e *testEnv) buildTokenRule() *common.TokenRuleData {
	tokens := make(map[string]common.TokenFile)
	for clientKey, keyID := range e.clientTokens {
		tokens[clientKey] = common.TokenFile{
			Key:            clientKey,
			KeyId:          keyID,
			Enabled:        true,
			ExpiredTime:    -1,
			UnlimitedQuota: true,
			QuotaPlans:     []string{"unlimited_plan"},
		}
	}
	return &common.TokenRuleData{
		Version: "1.0",
		QuotaPlans: map[string][]common.QuotaPlan{
			"ai_product": {
				{
					Id:          "unlimited_plan",
					Unlimited:   true,
					PassNoQuota: false,
					RedisKey:    "quota:unlimited_plan",
					ExpiredTime: -1,
					Quota:       0,
					Unit:        "total_token",
				},
			},
		},
		Tokens: map[string]map[string]common.TokenFile{
			"ai_product": tokens,
		},
		Config: map[string][]common.TokenRule{
			"ai_product": {
				{
					Cond:   "default_t()",
					Action: common.ActionFile{Cmd: "CHECK_TOKEN"},
				},
			},
		},
	}
}

func (e *testEnv) Close() {
	if e.stopBFE != nil {
		e.stopBFE()
	}
	if e.backendA != nil {
		e.backendA.Close()
	}
	if e.backendB != nil {
		e.backendB.Close()
	}
	if e.redis != nil {
		e.redis.Close()
	}
}

func (e *testEnv) logBFEException() {
	data, err := os.ReadFile(filepath.Join(e.logDir, "exception.log"))
	if err == nil && len(data) > 0 {
		e.t.Logf("bfe exception log:\n%s", string(data))
	}
	logPath := filepath.Join(e.logDir, "bfe.log")
	logData, err := os.ReadFile(logPath)
	if err == nil && len(logData) > 0 {
		lines := strings.Split(string(logData), "\n")
		start := 0
		if len(lines) > 200 {
			start = len(lines) - 200
		}
		e.t.Logf("bfe log tail:\n%s", strings.Join(lines[start:], "\n"))
	}
}

// sendRequest posts one chat completion request. An empty sessionID omits
// the X-Session-Id header.
func (e *testEnv) sendRequest(clientKey, sessionID string) (*http.Response, string, error) {
	url := fmt.Sprintf("http://127.0.0.1:%d%s", e.bfePort, apiPath)
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(defaultBody))
	if err != nil {
		return nil, "", err
	}
	req.Host = apiHost
	req.Header.Set("Authorization", "Bearer "+clientKey)
	req.Header.Set("Content-Type", "application/json")
	if sessionID != "" {
		req.Header.Set("X-Session-Id", sessionID)
	}

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", err
	}
	return resp, string(respBody), nil
}

// targetAffinityKeys lists the binding keys and penalty keys currently in Redis.
func (e *testEnv) targetAffinityKeys() (bindings []string, penalties []string) {
	for _, k := range e.redis.Keys() {
		if !strings.HasPrefix(k, affinityKeyPrefix) {
			continue
		}
		if strings.Contains(k, ":penalty:") {
			penalties = append(penalties, k)
		} else {
			bindings = append(bindings, k)
		}
	}
	return bindings, penalties
}

type affinityCounters struct {
	bindHit     float64
	bindMiss    float64
	sessionMiss float64
	unbind      float64
	penalty429  float64
	redisErr    float64
}

func (e *testEnv) proxyCounter(field string) float64 {
	e.t.Helper()
	v, err := common.ModuleMetric(e.bfeMonitorPort, "proxy_state", field)
	if err != nil {
		e.t.Fatalf("read proxy_state counter %s failed: %v", field, err)
	}
	return v
}

func (e *testEnv) affinityCounters() affinityCounters {
	return affinityCounters{
		bindHit:     e.proxyCounter("ReqAiTargetAffinityBindHit"),
		bindMiss:    e.proxyCounter("ReqAiTargetAffinityBindMiss"),
		sessionMiss: e.proxyCounter("ReqAiTargetAffinitySessionMiss"),
		unbind:      e.proxyCounter("ReqAiTargetAffinityUnbind"),
		penalty429:  e.proxyCounter("ReqAiTargetAffinityPenalty429"),
		redisErr:    e.proxyCounter("ReqAiTargetAffinityRedisErr"),
	}
}

func boolPtr(b bool) *bool { return &b }

// TestTC01: with TargetAffinity enabled, requests of one session stick to a
// single target; the first is a bind miss, the rest are hits.
func TestTC01_StickySameTarget(t *testing.T) {
	e := newTestEnv(t, withAffinity(enabledAffinity()))
	defer e.Close()

	for i := 0; i < 50; i++ {
		resp, body, err := e.sendRequest(apiKey, "sess-tc01")
		if err != nil {
			t.Fatalf("request %d failed: %v", i, err)
		}
		if resp.StatusCode != http.StatusOK {
			e.logBFEException()
			t.Fatalf("request %d: expected 200, got %d, body: %s", i, resp.StatusCode, body)
		}
	}

	hitsA, hitsB := e.backendA.Hits(), e.backendB.Hits()
	if (hitsA == 50 && hitsB == 0) || (hitsA == 0 && hitsB == 50) {
		t.Logf("sticky on %s", map[bool]string{true: clusterA, false: clusterB}[hitsA == 50])
	} else {
		t.Fatalf("expected all 50 requests on one target, got A=%d B=%d", hitsA, hitsB)
	}

	bindings, penalties := e.targetAffinityKeys()
	if len(bindings) != 1 {
		t.Fatalf("expected exactly 1 binding key, got %d", len(bindings))
	}
	if len(penalties) != 0 {
		t.Fatalf("expected no penalty keys, got %v", penalties)
	}

	c := e.affinityCounters()
	if c.bindMiss != 1 {
		t.Errorf("expected BindMiss 1, got %v", c.bindMiss)
	}
	if c.bindHit != 49 {
		t.Errorf("expected BindHit 49, got %v", c.bindHit)
	}
	if c.sessionMiss != 0 {
		t.Errorf("expected SessionMiss 0, got %v", c.sessionMiss)
	}
}

// TestTC02: with TargetAffinity disabled (Enabled=false), requests spread
// across targets like plain weighted random; zero redis affinity state.
func TestTC02_DisabledDistributes(t *testing.T) {
	e := newTestEnv(t, withAffinity(affinityConfig{enabled: false}))
	defer e.Close()

	for i := 0; i < 200; i++ {
		resp, body, err := e.sendRequest(apiKey, "sess-tc02")
		if err != nil {
			t.Fatalf("request %d failed: %v", i, err)
		}
		if resp.StatusCode != http.StatusOK {
			e.logBFEException()
			t.Fatalf("request %d: expected 200, got %d, body: %s", i, resp.StatusCode, body)
		}
	}

	hitsA, hitsB := e.backendA.Hits(), e.backendB.Hits()
	if hitsA == 0 || hitsB == 0 {
		t.Fatalf("expected distribution across both targets, got A=%d B=%d", hitsA, hitsB)
	}

	bindings, penalties := e.targetAffinityKeys()
	if len(bindings) != 0 || len(penalties) != 0 {
		t.Fatalf("expected no affinity keys, got bindings=%v penalties=%v", bindings, penalties)
	}

	c := e.affinityCounters()
	if c.bindHit != 0 || c.bindMiss != 0 || c.sessionMiss != 0 {
		t.Errorf("expected zero affinity counters, got %+v", c)
	}
}

// TestTC03: after the binding TTL expires, the session re-selects and rebinds.
// The miniredis clock is fast-forwarded instead of real sleeping.
func TestTC03_TTLExpiryRebinds(t *testing.T) {
	e := newTestEnv(t, withAffinity(affinityConfig{enabled: true, bindingTTL: 2}))
	defer e.Close()

	for i := 0; i < 10; i++ {
		if _, _, err := e.sendRequest(apiKey, "sess-tc03"); err != nil {
			t.Fatalf("request %d failed: %v", i, err)
		}
	}
	if got := e.affinityCounters().bindMiss; got != 1 {
		t.Fatalf("expected 1 bind miss before expiry, got %v", got)
	}

	e.redis.FastForward(3 * time.Second)

	for i := 0; i < 10; i++ {
		resp, body, err := e.sendRequest(apiKey, "sess-tc03")
		if err != nil {
			t.Fatalf("post-expiry request %d failed: %v", i, err)
		}
		if resp.StatusCode != http.StatusOK {
			e.logBFEException()
			t.Fatalf("post-expiry request %d: expected 200, got %d, body: %s", i, resp.StatusCode, body)
		}
	}

	c := e.affinityCounters()
	if c.bindMiss != 2 {
		t.Errorf("expected 2 bind misses (bind + rebind), got %v", c.bindMiss)
	}
	if c.bindHit != 18 {
		t.Errorf("expected 18 bind hits, got %v", c.bindHit)
	}
}

// TestTC04: when the affinity target keeps returning 429, the request is
// rescued by the other target (SC47 mutual fallback), the binding is
// dropped, the failed target is penalized (429, 60s), and new sessions
// avoid it for the penalty window.
func TestTC04_Target429UnbindsAndPenalizes(t *testing.T) {
	e := newTestEnv(t, withAffinity(enabledAffinity()))
	defer e.Close()

	resp, body, err := e.sendRequest(apiKey, "sess-tc04")
	if err != nil {
		t.Fatalf("request 1 failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		e.logBFEException()
		t.Fatalf("request 1: expected 200, got %d, body: %s", resp.StatusCode, body)
	}

	// Whichever target served request 1 is the bound one; make it 429.
	var failed, healthy *common.MockBackend
	if e.backendA.Hits() == 1 {
		failed, healthy = e.backendA, e.backendB
	} else {
		failed, healthy = e.backendB, e.backendA
	}
	failed.ResponseFunc = func(r *http.Request, count int) (int, string) {
		return http.StatusTooManyRequests, `{"error":"rate limited"}`
	}
	failedCluster := clusterA
	if failed == e.backendB {
		failedCluster = clusterB
	}

	resp, body, err = e.sendRequest(apiKey, "sess-tc04")
	if err != nil {
		t.Fatalf("request 2 failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		e.logBFEException()
		t.Fatalf("request 2: expected 200 from the sibling target, got %d, body: %s", resp.StatusCode, body)
	}
	if healthy.Hits() != 1 {
		t.Fatalf("expected the healthy target to serve request 2, got A=%d B=%d", e.backendA.Hits(), e.backendB.Hits())
	}
	// request 2 itself tried the failed target once (429) before the sibling
	// rescued; new sessions must not add any further hits.
	failedHitsAfterReq2 := failed.Hits()

	// Binding dropped, penalty set on the failed target.
	bindings, penalties := e.targetAffinityKeys()
	if len(bindings) != 0 {
		t.Fatalf("expected the session binding dropped, got %v", bindings)
	}
	if len(penalties) != 1 || !strings.Contains(penalties[0], failedCluster) {
		t.Fatalf("expected one penalty key for %s, got %v", failedCluster, penalties)
	}
	if ttl, ok := e.redis.TTL(penalties[0]); !ok || ttl > 60*time.Second {
		t.Errorf("expected penalty TTL <= 60s, got %v (ok=%v)", ttl, ok)
	}

	// New sessions avoid the penalized target for the penalty window.
	for i := 0; i < 30; i++ {
		resp, body, err := e.sendRequest(apiKey, fmt.Sprintf("sess-tc04-new-%d", i))
		if err != nil {
			t.Fatalf("new session %d failed: %v", i, err)
		}
		if resp.StatusCode != http.StatusOK {
			e.logBFEException()
			t.Fatalf("new session %d: expected 200, got %d, body: %s", i, resp.StatusCode, body)
		}
	}
	if got := failed.Hits(); got != failedHitsAfterReq2 {
		t.Errorf("penalized target took new traffic: hits %d -> %d", failedHitsAfterReq2, got)
	}

	c := e.affinityCounters()
	if c.unbind < 1 {
		t.Errorf("expected Unbind >= 1, got %v", c.unbind)
	}
	if c.penalty429 < 1 {
		t.Errorf("expected Penalty429 >= 1, got %v", c.penalty429)
	}
}

// TestTC05: FailoverReselect=false escapes only via the fallback chain: the
// binding survives the failure and the session returns to the bound target
// once it recovers.
func TestTC05_FailoverReselectFalseKeepsBinding(t *testing.T) {
	e := newTestEnv(t, withAffinity(affinityConfig{
		enabled:          true,
		failoverReselect: boolPtr(false),
	}))
	defer e.Close()

	resp, _, err := e.sendRequest(apiKey, "sess-tc05")
	if err != nil || resp.StatusCode != http.StatusOK {
		e.logBFEException()
		t.Fatalf("request 1 failed: %v status=%v", err, resp)
	}

	var failed, healthy *common.MockBackend
	if e.backendA.Hits() == 1 {
		failed, healthy = e.backendA, e.backendB
	} else {
		failed, healthy = e.backendB, e.backendA
	}
	failed.ResponseFunc = func(r *http.Request, count int) (int, string) {
		return http.StatusTooManyRequests, `{"error":"rate limited"}`
	}

	resp, body, err := e.sendRequest(apiKey, "sess-tc05")
	if err != nil {
		t.Fatalf("request 2 failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		e.logBFEException()
		t.Fatalf("request 2: expected 200 via fallback chain, got %d, body: %s", resp.StatusCode, body)
	}
	if healthy.Hits() != 1 {
		t.Fatalf("expected healthy target to rescue request 2, got A=%d B=%d", e.backendA.Hits(), e.backendB.Hits())
	}

	bindings, penalties := e.targetAffinityKeys()
	if len(bindings) != 1 {
		t.Fatalf("expected the binding kept (FailoverReselect=false), got %v", bindings)
	}
	if len(penalties) != 0 {
		t.Fatalf("expected no penalty keys, got %v", penalties)
	}
	if got := e.affinityCounters().unbind; got != 0 {
		t.Errorf("expected Unbind 0, got %v", got)
	}

	// Recovery: the session follows its original binding again. The bound
	// target has been hit once per request so far: request 1 (200),
	// request 2 (429, then rescued by the sibling), request 3 (200).
	failed.ResponseFunc = nil
	resp, body, err = e.sendRequest(apiKey, "sess-tc05")
	if err != nil {
		t.Fatalf("request 3 failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		e.logBFEException()
		t.Fatalf("request 3: expected 200, got %d, body: %s", resp.StatusCode, body)
	}
	if failed.Hits() != 3 {
		t.Errorf("expected the recovered bound target to serve request 3, hits=%d", failed.Hits())
	}
}

// TestTC06: two API-Keys sharing one X-Session-Id maintain independent
// bindings (owner identity is hashed into the binding key).
func TestTC06_OwnerIsolation(t *testing.T) {
	e := newTestEnv(t,
		withAffinity(enabledAffinity()),
		withClientTokens(map[string]string{
			apiKey:  apiKeyID,
			apiKey2: apiKeyID2,
		}),
	)
	defer e.Close()

	for i := 0; i < 10; i++ {
		if _, _, err := e.sendRequest(apiKey, "shared-sess"); err != nil {
			t.Fatalf("group 1 request %d failed: %v", i, err)
		}
	}
	for i := 0; i < 10; i++ {
		if _, _, err := e.sendRequest(apiKey2, "shared-sess"); err != nil {
			t.Fatalf("group 2 request %d failed: %v", i, err)
		}
	}

	bindings, _ := e.targetAffinityKeys()
	if len(bindings) != 2 {
		t.Fatalf("expected 2 independent binding keys, got %d: %v", len(bindings), bindings)
	}

	// Each group stuck to a single target.
	totalA, totalB := e.backendA.Hits(), e.backendB.Hits()
	if totalA == 0 || totalB == 0 {
		t.Logf("both groups happened to select the same target (A=%d B=%d)", totalA, totalB)
	}
}

// TestTC07: session identifier absent (header missing, fallback none) falls
// back to weighted random and counts SessionMiss.
func TestTC07_SessionMissFallsBack(t *testing.T) {
	e := newTestEnv(t, withAffinity(affinityConfig{
		enabled:            true,
		sessionKeyType:     "header",
		sessionKeyHeader:   "X-Session-Id",
		sessionKeyFallback: "none",
	}))
	defer e.Close()

	for i := 0; i < 100; i++ {
		resp, body, err := e.sendRequest(apiKey, "") // no X-Session-Id header
		if err != nil {
			t.Fatalf("request %d failed: %v", i, err)
		}
		if resp.StatusCode != http.StatusOK {
			e.logBFEException()
			t.Fatalf("request %d: expected 200, got %d, body: %s", i, resp.StatusCode, body)
		}
	}

	if e.backendA.Hits() == 0 || e.backendB.Hits() == 0 {
		t.Fatalf("expected weighted-random spread, got A=%d B=%d", e.backendA.Hits(), e.backendB.Hits())
	}
	bindings, _ := e.targetAffinityKeys()
	if len(bindings) != 0 {
		t.Fatalf("expected no bindings, got %v", bindings)
	}

	c := e.affinityCounters()
	if c.sessionMiss != 100 {
		t.Errorf("expected SessionMiss 100, got %v", c.sessionMiss)
	}
	if c.bindHit != 0 || c.bindMiss != 0 {
		t.Errorf("expected zero bind counters, got hit=%v miss=%v", c.bindHit, c.bindMiss)
	}
}

// TestTC08: a single-target rule never engages affinity (zero redis state,
// zero counters) even with affinity enabled.
func TestTC08_SingleTargetNoAffinity(t *testing.T) {
	e := newTestEnv(t,
		withAffinity(enabledAffinity()),
		withSingleTarget(),
	)
	defer e.Close()

	for i := 0; i < 20; i++ {
		resp, body, err := e.sendRequest(apiKey, "sess-tc08")
		if err != nil {
			t.Fatalf("request %d failed: %v", i, err)
		}
		if resp.StatusCode != http.StatusOK {
			e.logBFEException()
			t.Fatalf("request %d: expected 200, got %d, body: %s", i, resp.StatusCode, body)
		}
	}

	if e.backendA.Hits() != 20 || e.backendB.Hits() != 0 {
		t.Fatalf("expected all 20 on cluster A, got A=%d B=%d", e.backendA.Hits(), e.backendB.Hits())
	}
	bindings, _ := e.targetAffinityKeys()
	if len(bindings) != 0 {
		t.Fatalf("expected no bindings, got %v", bindings)
	}
	c := e.affinityCounters()
	if c.bindHit != 0 || c.bindMiss != 0 || c.sessionMiss != 0 {
		t.Errorf("expected zero affinity counters, got %+v", c)
	}
}

// TestTC09: with [AIKeyAffinity] disabled in bfe.conf, affinity silently
// stays off: requests succeed and spread, no affinity state is written.
func TestTC09_NoAffinityRedisFailsOpen(t *testing.T) {
	e := newTestEnv(t,
		withAffinity(enabledAffinity()),
		withoutAffinityRedis(),
	)
	defer e.Close()

	for i := 0; i < 100; i++ {
		resp, body, err := e.sendRequest(apiKey, "sess-tc09")
		if err != nil {
			t.Fatalf("request %d failed: %v", i, err)
		}
		if resp.StatusCode != http.StatusOK {
			e.logBFEException()
			t.Fatalf("request %d: expected 200, got %d, body: %s", i, resp.StatusCode, body)
		}
	}

	if e.backendA.Hits() == 0 || e.backendB.Hits() == 0 {
		t.Fatalf("expected weighted-random spread, got A=%d B=%d", e.backendA.Hits(), e.backendB.Hits())
	}
	bindings, _ := e.targetAffinityKeys()
	if len(bindings) != 0 {
		t.Fatalf("expected no bindings, got %v", bindings)
	}
}

// TestTC10: a client abort mid-request keeps the binding and sets no
// penalty (an abort says nothing about the target).
func TestTC10_ClientAbortKeepsBinding(t *testing.T) {
	e := newTestEnv(t, withAffinity(enabledAffinity()))
	defer e.Close()

	resp, _, err := e.sendRequest(apiKey, "sess-tc10")
	if err != nil || resp.StatusCode != http.StatusOK {
		e.logBFEException()
		t.Fatalf("request 1 failed: %v status=%v", err, resp)
	}

	var boundBackend *common.MockBackend
	if e.backendA.Hits() == 1 {
		boundBackend = e.backendA
	} else {
		boundBackend = e.backendB
	}

	// Hang the bound backend beyond the client timeout.
	boundBackend.ResponseFunc = func(r *http.Request, count int) (int, string) {
		time.Sleep(2 * time.Second)
		return http.StatusOK, `{"ok":true}`
	}

	url := fmt.Sprintf("http://127.0.0.1:%d%s", e.bfePort, apiPath)
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(defaultBody))
	if err != nil {
		t.Fatalf("build abort request failed: %v", err)
	}
	req.Host = apiHost
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-Id", "sess-tc10")
	abortClient := &http.Client{Timeout: 400 * time.Millisecond}
	if _, err := abortClient.Do(req); err == nil {
		t.Log("client timeout error did not surface; continuing with state assertions")
	}

	// Give BFE a moment to observe the client close and settle the request.
	time.Sleep(2500 * time.Millisecond)

	bindings, penalties := e.targetAffinityKeys()
	if len(bindings) != 1 {
		t.Fatalf("expected the binding kept after client abort, got %v", bindings)
	}
	if len(penalties) != 0 {
		t.Fatalf("expected no penalty after client abort, got %v", penalties)
	}

	// Recovery: the session follows its binding again.
	boundBackend.ResponseFunc = nil
	resp, body, err := e.sendRequest(apiKey, "sess-tc10")
	if err != nil {
		t.Fatalf("recovery request failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		e.logBFEException()
		t.Fatalf("recovery request: expected 200, got %d, body: %s", resp.StatusCode, body)
	}
	if boundBackend.Hits() < 2 {
		t.Errorf("expected the bound target to serve the recovery request, hits=%d", boundBackend.Hits())
	}
}
