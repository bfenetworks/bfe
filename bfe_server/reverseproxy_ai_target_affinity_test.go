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

package bfe_server

import (
	"net"
	"strings"
	"testing"

	"github.com/bfenetworks/bfe/bfe_basic"
	"github.com/bfenetworks/bfe/bfe_http"
	"github.com/bfenetworks/go-lib/web-monitor/metrics"
)

func newAffinityTestRequest() *bfe_basic.Request {
	return &bfe_basic.Request{
		HttpRequest: &bfe_http.Request{Header: bfe_http.Header{}},
		Context:     make(map[interface{}]interface{}),
	}
}

func newAffinityTestProxyState() *ProxyState {
	return &ProxyState{
		ReqAiTargetAffinityBindHit:      new(metrics.Counter),
		ReqAiTargetAffinityBindMiss:     new(metrics.Counter),
		ReqAiTargetAffinitySessionMiss:  new(metrics.Counter),
		ReqAiTargetAffinityUnbind:       new(metrics.Counter),
		ReqAiTargetAffinityPenalty429:   new(metrics.Counter),
		ReqAiTargetAffinityPenaltyOther: new(metrics.Counter),
		ReqAiTargetAffinityRedisErr:     new(metrics.Counter),
	}
}

func affinityTestTargets() []bfe_basic.AiRouteTarget {
	return []bfe_basic.AiRouteTarget{
		{ClusterName: "cluster_a", Model: "", Weight: 70},
		{ClusterName: "cluster_b", Model: "", Weight: 30},
	}
}

func affinityTestConfig() *bfe_basic.AiTargetAffinity {
	return &bfe_basic.AiTargetAffinity{
		Enabled:            true,
		SessionKeyType:     bfe_basic.AiTargetAffinityKeyAPIKey,
		SessionKeyFallback: bfe_basic.AiTargetAffinityFallbackNone,
		BindingTTLSeconds:  600,
		FailoverReselect:   true,
	}
}

func TestAiTargetAffinityBindingKey(t *testing.T) {
	k1 := aiTargetAffinityBindingKey("rule1", "owner1", "session-1")
	k2 := aiTargetAffinityBindingKey("rule1", "owner1", "session-1")
	if k1 != k2 {
		t.Error("expected deterministic binding key")
	}
	k3 := aiTargetAffinityBindingKey("rule1", "owner1", "session-2")
	if k1 == k3 {
		t.Error("expected distinct keys for distinct sessions")
	}
	k4 := aiTargetAffinityBindingKey("rule1", "owner2", "session-1")
	if k1 == k4 {
		t.Error("expected distinct keys for distinct owners (collision isolation)")
	}
	if !strings.HasPrefix(k1, "bfe:ai:target_affinity:") {
		t.Errorf("expected namespace prefix, got %s", k1)
	}
	if strings.Contains(k1, "session-1") {
		t.Error("binding key must not carry caller-controlled text")
	}
}

func TestAiTargetIdentityRoundTrip(t *testing.T) {
	target := bfe_basic.AiRouteTarget{ClusterName: "cluster_a", Model: "m1"}
	identity := aiTargetIdentity(target)
	parsed, ok := parseAiTargetIdentity(identity)
	if !ok {
		t.Fatal("expected identity to parse")
	}
	if parsed.ClusterName != target.ClusterName || parsed.Model != target.Model {
		t.Errorf("round trip mismatch: got %+v", parsed)
	}
	if _, ok := parseAiTargetIdentity("no-separator"); ok {
		t.Error("expected no-separator identity to fail")
	}
}

func TestAiTargetSessionID_Header(t *testing.T) {
	basicReq := newAffinityTestRequest()
	basicReq.HttpRequest.Header.Set("X-Session-Id", "  session-42  ")
	cfg := &bfe_basic.AiTargetAffinity{
		SessionKeyType:     bfe_basic.AiTargetAffinityKeyHeader,
		SessionKeyHeader:   "X-Session-Id",
		SessionKeyFallback: bfe_basic.AiTargetAffinityFallbackNone,
	}
	if id := aiTargetSessionID(basicReq, cfg); id != "session-42" {
		t.Errorf("expected trimmed header value, got %q", id)
	}

	// header absent, fallback none -> empty
	basicReq2 := newAffinityTestRequest()
	if id := aiTargetSessionID(basicReq2, cfg); id != "" {
		t.Errorf("expected empty session id, got %q", id)
	}
}

func TestAiTargetSessionID_HeaderFallbackAPIKey(t *testing.T) {
	basicReq := newAffinityTestRequest()
	basicReq.InitAiBasicInfo().ClientKeyId = "ck-9"
	cfg := &bfe_basic.AiTargetAffinity{
		SessionKeyType:     bfe_basic.AiTargetAffinityKeyHeader,
		SessionKeyHeader:   "X-Session-Id",
		SessionKeyFallback: bfe_basic.AiTargetAffinityFallbackAPIKey,
	}
	if id := aiTargetSessionID(basicReq, cfg); id != "ck-9" {
		t.Errorf("expected fallback to ClientKeyId, got %q", id)
	}
}

func TestAiTargetSessionID_IP(t *testing.T) {
	basicReq := newAffinityTestRequest()
	basicReq.RemoteAddr = &net.TCPAddr{IP: net.ParseIP("10.0.0.7"), Port: 1234}
	cfg := &bfe_basic.AiTargetAffinity{
		SessionKeyType: bfe_basic.AiTargetAffinityKeyIP,
	}
	if id := aiTargetSessionID(basicReq, cfg); id != "10.0.0.7" {
		t.Errorf("expected client ip, got %q", id)
	}
}

// First request binds, second follows the same binding.
func TestSelectTargetWithAffinity_BindThenHit(t *testing.T) {
	client := newMockRedisClient()
	proxyState := newAffinityTestProxyState()
	cfg := affinityTestConfig()
	basicReq := newAffinityTestRequest()
	basicReq.InitAiBasicInfo().ClientKeyId = "ck-1"

	t1, sess1 := selectTargetWithAffinity(basicReq, "rule1", affinityTestTargets(), cfg, "s-1", client, proxyState)
	if sess1 == nil {
		t.Fatal("expected session state on bind")
	}
	if proxyState.ReqAiTargetAffinityBindMiss.Get() != 1 {
		t.Errorf("expected bind miss 1, got %d", proxyState.ReqAiTargetAffinityBindMiss.Get())
	}
	if _, ok := client.data[sess1.bindingKey]; !ok {
		t.Fatal("expected binding written to redis")
	}

	t2, sess2 := selectTargetWithAffinity(basicReq, "rule1", affinityTestTargets(), cfg, "s-1", client, proxyState)
	if sess2 == nil {
		t.Fatal("expected session state on hit")
	}
	if t2.ClusterName != t1.ClusterName {
		t.Errorf("expected sticky target %s, got %s", t1.ClusterName, t2.ClusterName)
	}
	if proxyState.ReqAiTargetAffinityBindHit.Get() != 1 {
		t.Errorf("expected bind hit 1, got %d", proxyState.ReqAiTargetAffinityBindHit.Get())
	}
	if sess2.boundTo == "" {
		t.Error("expected boundTo recorded on a followed binding")
	}
}

// A binding pointing at a target that left the rule is stale: dropped and
// rebound instead of being followed forever.
func TestSelectTargetWithAffinity_StaleBinding(t *testing.T) {
	client := newMockRedisClient()
	proxyState := newAffinityTestProxyState()
	cfg := affinityTestConfig()
	basicReq := newAffinityTestRequest()
	basicReq.InitAiBasicInfo().ClientKeyId = "ck-1"

	key := aiTargetAffinityBindingKey("rule1", "ck-1", "s-1")
	client.Setex(key, []byte("cluster_gone|"), 600)

	target, sess := selectTargetWithAffinity(basicReq, "rule1", affinityTestTargets(), cfg, "s-1", client, proxyState)
	if sess == nil {
		t.Fatal("expected session state after rebind")
	}
	if target.ClusterName != "cluster_a" && target.ClusterName != "cluster_b" {
		t.Errorf("expected rebind to a live target, got %s", target.ClusterName)
	}
	if _, ok := client.data[key]; !ok {
		t.Error("expected stale binding to be replaced by the new one")
	}
	if v := client.data[key].value; string(v) != aiTargetIdentity(target) {
		t.Errorf("expected binding re-written to %s, got %s", aiTargetIdentity(target), v)
	}
}

// A penalized target is excluded from selection on the miss path.
func TestSelectTargetWithAffinity_SkipsPenalized(t *testing.T) {
	client := newMockRedisClient()
	proxyState := newAffinityTestProxyState()
	cfg := affinityTestConfig()
	basicReq := newAffinityTestRequest()
	basicReq.InitAiBasicInfo().ClientKeyId = "ck-1"

	penaltyKey := aiTargetAffinityPenaltyKey("cluster_a|")
	client.Setex(penaltyKey, []byte("429"), 60)

	for i := 0; i < 20; i++ {
		target, _ := selectTargetWithAffinity(basicReq, "rule1", affinityTestTargets(), cfg, "s-pen", client, proxyState)
		if target.ClusterName == "cluster_a" {
			t.Fatalf("penalized target selected on iteration %d", i)
		}
	}
}

// Redis read failure degrades to plain weighted random: no session state, no
// binding write, error counted.
func TestSelectTargetWithAffinity_RedisFailOpen(t *testing.T) {
	client := newMockRedisClient()
	client.failGet = true
	proxyState := newAffinityTestProxyState()
	cfg := affinityTestConfig()
	basicReq := newAffinityTestRequest()
	basicReq.InitAiBasicInfo().ClientKeyId = "ck-1"

	t1, sess := selectTargetWithAffinity(basicReq, "rule1", affinityTestTargets(), cfg, "s-1", client, proxyState)
	if sess != nil {
		t.Error("expected nil session state on redis failure")
	}
	if t1.ClusterName == "" {
		t.Error("expected a usable target on redis failure")
	}
	if proxyState.ReqAiTargetAffinityRedisErr.Get() == 0 {
		t.Error("expected redis error counter incremented")
	}
	if len(client.data) != 0 {
		t.Error("expected no binding written on redis failure")
	}
}

func TestSettleTargetAffinity_ServedOnAffinityTargetKeepsBinding(t *testing.T) {
	client := newMockRedisClient()
	proxyState := newAffinityTestProxyState()
	cfg := affinityTestConfig()
	sess := &aiTargetAffinitySession{
		bindingKey: aiTargetAffinityBindingKey("rule1", "ck-1", "s-1"),
		selected:   bfe_basic.AiRouteTarget{ClusterName: "cluster_a", Model: "", Weight: 70},
	}
	client.Setex(sess.bindingKey, []byte("cluster_a|"), 600)

	settleTargetAffinity(sess, cfg, true, false, 200, client, proxyState)
	if _, ok := client.data[sess.bindingKey]; !ok {
		t.Error("expected binding kept when the affinity target served")
	}
	if proxyState.ReqAiTargetAffinityUnbind.Get() != 0 {
		t.Error("expected no unbind when the affinity target served")
	}
}

// A fallback attempt serving the request means the affinity target failed
// this session: binding dropped and the target penalized.
func TestSettleTargetAffinity_FallbackServedUnbinds(t *testing.T) {
	client := newMockRedisClient()
	proxyState := newAffinityTestProxyState()
	cfg := affinityTestConfig()
	sess := &aiTargetAffinitySession{
		bindingKey: aiTargetAffinityBindingKey("rule1", "ck-1", "s-1"),
		selected:   bfe_basic.AiRouteTarget{ClusterName: "cluster_a", Model: "", Weight: 70},
	}
	client.Setex(sess.bindingKey, []byte("cluster_a|"), 600)

	settleTargetAffinity(sess, cfg, false, false, 429, client, proxyState)
	if _, ok := client.data[sess.bindingKey]; ok {
		t.Error("expected binding dropped after fallback served")
	}
	penaltyKey := aiTargetAffinityPenaltyKey("cluster_a|")
	v, ok := client.data[penaltyKey]
	if !ok {
		t.Fatal("expected penalty set on the failed target")
	}
	if string(v.value) != "429" || v.expire != aiTargetAffinityPenaltyTTL429 {
		t.Errorf("expected 429 penalty ttl %d, got %s/%d", aiTargetAffinityPenaltyTTL429, v.value, v.expire)
	}
	if proxyState.ReqAiTargetAffinityPenalty429.Get() != 1 {
		t.Error("expected penalty429 counter 1")
	}
}

func TestSettleTargetAffinity_ClientAbortKeepsBinding(t *testing.T) {
	client := newMockRedisClient()
	proxyState := newAffinityTestProxyState()
	cfg := affinityTestConfig()
	sess := &aiTargetAffinitySession{
		bindingKey: aiTargetAffinityBindingKey("rule1", "ck-1", "s-1"),
		selected:   bfe_basic.AiRouteTarget{ClusterName: "cluster_a", Model: "", Weight: 70},
	}
	client.Setex(sess.bindingKey, []byte("cluster_a|"), 600)

	settleTargetAffinity(sess, cfg, false, true, 0, client, proxyState)
	if _, ok := client.data[sess.bindingKey]; !ok {
		t.Error("expected binding kept on client abort")
	}
}

func TestSettleTargetAffinity_FailoverReselectFalseKeepsBinding(t *testing.T) {
	client := newMockRedisClient()
	proxyState := newAffinityTestProxyState()
	cfg := affinityTestConfig()
	cfg.FailoverReselect = false
	sess := &aiTargetAffinitySession{
		bindingKey: aiTargetAffinityBindingKey("rule1", "ck-1", "s-1"),
		selected:   bfe_basic.AiRouteTarget{ClusterName: "cluster_a", Model: "", Weight: 70},
	}
	client.Setex(sess.bindingKey, []byte("cluster_a|"), 600)

	settleTargetAffinity(sess, cfg, false, false, 500, client, proxyState)
	if _, ok := client.data[sess.bindingKey]; !ok {
		t.Error("expected binding kept when FailoverReselect is false")
	}
}

func TestSettleTargetAffinity_NilSessionNoop(t *testing.T) {
	client := newMockRedisClient()
	proxyState := newAffinityTestProxyState()
	settleTargetAffinity(nil, affinityTestConfig(), false, false, 500, client, proxyState)
	if len(client.data) != 0 {
		t.Error("expected no redis writes for a nil session")
	}
}

func TestTargetAffinityPenaltyForStatus(t *testing.T) {
	reason, ttl := targetAffinityPenaltyForStatus(429)
	if reason != "429" || ttl != aiTargetAffinityPenaltyTTL429 {
		t.Errorf("429: got %s/%d", reason, ttl)
	}
	reason, ttl = targetAffinityPenaltyForStatus(500)
	if reason != "500" || ttl != aiTargetAffinityPenaltyTTLOther {
		t.Errorf("500: got %s/%d", reason, ttl)
	}
	reason, ttl = targetAffinityPenaltyForStatus(0)
	if ttl != aiTargetAffinityPenaltyTTLOther {
		t.Errorf("transport error: got ttl %d", ttl)
	}
}
