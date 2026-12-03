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
	"encoding/json"
	"errors"
	"io/ioutil"
	"net"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bfenetworks/go-lib/web-monitor/metrics"
	"github.com/gomodule/redigo/redis"

	"github.com/bfenetworks/bfe/bfe_basic"
	"github.com/bfenetworks/bfe/bfe_config/bfe_cluster_conf/cluster_conf"
	"github.com/bfenetworks/bfe/bfe_http"
	"github.com/bfenetworks/bfe/bfe_route"
	"github.com/bfenetworks/bfe/bfe_util/redis_client"
)

func TestSelectTargetSingle(t *testing.T) {
	targets := []bfe_basic.AiRouteTarget{
		{ClusterName: "cluster_a", Model: "model_a", Weight: 100},
	}
	selected := SelectTarget(targets)
	if selected.ClusterName != "cluster_a" {
		t.Errorf("expected cluster_a, got %s", selected.ClusterName)
	}
}

func TestSelectTargetDistribution(t *testing.T) {
	targets := []bfe_basic.AiRouteTarget{
		{ClusterName: "cluster_a", Model: "", Weight: 70},
		{ClusterName: "cluster_b", Model: "", Weight: 30},
	}

	counts := make(map[string]int)
	for i := 0; i < 1000; i++ {
		selected := SelectTarget(targets)
		counts[selected.ClusterName]++
	}

	if counts["cluster_a"] == 0 || counts["cluster_b"] == 0 {
		t.Errorf("expected both targets to be selected, got %v", counts)
	}

	if counts["cluster_a"] < counts["cluster_b"] {
		t.Errorf("expected cluster_a selected more often than cluster_b, got %v", counts)
	}
}

func TestSelectTargetZeroWeightNotSelected(t *testing.T) {
	targets := []bfe_basic.AiRouteTarget{
		{ClusterName: "cluster_a", Model: "", Weight: 100},
		{ClusterName: "cluster_b", Model: "", Weight: 0},
	}

	for i := 0; i < 100; i++ {
		selected := SelectTarget(targets)
		if selected.ClusterName == "cluster_b" {
			t.Error("cluster_b has zero weight and should not be selected")
		}
	}
}

func TestBuildAiForwardAttemptsSingleTarget(t *testing.T) {
	targets := []bfe_basic.AiRouteTarget{
		{ClusterName: "cluster_a", Model: "model_a", Weight: 100},
	}
	selected := SelectTarget(targets)

	attempts := buildAiForwardAttempts(targets, selected, nil)
	if len(attempts) != 1 {
		t.Fatalf("expected 1 attempt, got %d: %v", len(attempts), attempts)
	}
	if attempts[0].ClusterName != "cluster_a" || attempts[0].Model != "model_a" {
		t.Errorf("unexpected attempt: %+v", attempts[0])
	}
	if attempts[0].IsFallback {
		t.Error("selected target must not be marked as fallback")
	}
}

func TestBuildAiForwardAttemptsRemainingTargetsWeightDescending(t *testing.T) {
	targets := []bfe_basic.AiRouteTarget{
		{ClusterName: "cluster_a", Model: "", Weight: 50},
		{ClusterName: "cluster_b", Model: "", Weight: 30},
		{ClusterName: "cluster_c", Model: "", Weight: 20},
	}
	// select cluster_b explicitly: remaining must be ordered by weight desc
	selected := bfe_basic.AiRouteTarget{ClusterName: "cluster_b", Model: "", Weight: 30}

	attempts := buildAiForwardAttempts(targets, selected, nil)
	if len(attempts) != 3 {
		t.Fatalf("expected 3 attempts, got %d: %v", len(attempts), attempts)
	}
	want := []string{"cluster_b", "cluster_a", "cluster_c"}
	for i, w := range want {
		if attempts[i].ClusterName != w {
			t.Errorf("attempts[%d]: expected %s, got %s (chain %v)", i, w, attempts[i].ClusterName, attempts)
		}
		if attempts[i].IsFallback {
			t.Errorf("attempts[%d] (%s): target retry must not be marked as fallback", i, attempts[i].ClusterName)
		}
	}
}

func TestBuildAiForwardAttemptsFallbacksAfterTargets(t *testing.T) {
	targets := []bfe_basic.AiRouteTarget{
		{ClusterName: "cluster_a", Model: "", Weight: 60},
		{ClusterName: "cluster_b", Model: "", Weight: 40},
	}
	selected := bfe_basic.AiRouteTarget{ClusterName: "cluster_a", Model: "", Weight: 60}
	fallbacks := []bfe_basic.AiRouteFallback{
		{ClusterName: "cluster_c", Model: "model_c"},
		{ClusterName: "cluster_d", Model: ""},
	}

	attempts := buildAiForwardAttempts(targets, selected, fallbacks)
	if len(attempts) != 4 {
		t.Fatalf("expected 4 attempts, got %d: %v", len(attempts), attempts)
	}
	want := []struct {
		cluster    string
		isFallback bool
	}{
		{"cluster_a", false},
		{"cluster_b", false},
		{"cluster_c", true},
		{"cluster_d", true},
	}
	for i, w := range want {
		if attempts[i].ClusterName != w.cluster || attempts[i].IsFallback != w.isFallback {
			t.Errorf("attempts[%d]: expected %s(fallback=%v), got %+v", i, w.cluster, w.isFallback, attempts[i])
		}
	}
}

// Cross-group duplicates between targets and fallbacks are legal config
// (ai-gateway-api contract, 00-common.md §6); the chain must dedup them so
// the same (cluster_name, model) is never tried twice in one request.
func TestBuildAiForwardAttemptsCrossGroupDedup(t *testing.T) {
	targets := []bfe_basic.AiRouteTarget{
		{ClusterName: "cluster_a", Model: "model_a", Weight: 100},
	}
	selected := SelectTarget(targets)
	fallbacks := []bfe_basic.AiRouteFallback{
		{ClusterName: "cluster_a", Model: "model_a"}, // duplicate of the selected target
		{ClusterName: "cluster_b", Model: "model_a"}, // same model, different cluster: kept
	}

	attempts := buildAiForwardAttempts(targets, selected, fallbacks)
	if len(attempts) != 2 {
		t.Fatalf("expected 2 attempts after dedup, got %d: %v", len(attempts), attempts)
	}
	if attempts[0].ClusterName != "cluster_a" || attempts[0].IsFallback {
		t.Errorf("attempts[0]: expected selected cluster_a as non-fallback, got %+v", attempts[0])
	}
	if attempts[1].ClusterName != "cluster_b" || !attempts[1].IsFallback {
		t.Errorf("attempts[1]: expected fallback cluster_b, got %+v", attempts[1])
	}
}

func TestBuildAiForwardAttemptsFallbackOnlyWhenNoTargets(t *testing.T) {
	fallbacks := []bfe_basic.AiRouteFallback{
		{ClusterName: "cluster_c", Model: ""},
	}

	attempts := buildAiForwardAttempts(nil, bfe_basic.AiRouteTarget{}, fallbacks)
	if len(attempts) != 1 {
		t.Fatalf("expected 1 attempt, got %d: %v", len(attempts), attempts)
	}
	if attempts[0].ClusterName != "cluster_c" || !attempts[0].IsFallback {
		t.Errorf("unexpected attempt: %+v", attempts[0])
	}
}

func TestSnapshotPrimaryErrorRebuildRoundTrip(t *testing.T) {
	res := &bfe_http.Response{
		StatusCode: 503,
		Header: bfe_http.Header{
			"Content-Type": []string{"application/json"},
			"Retry-After":  []string{"30"},
			// upstream miscellaneous headers must not survive the rebuild
			"X-Upstream-Topology": []string{"internal-dc1"},
		},
		Body: ioutil.NopCloser(strings.NewReader(`{"error":"primary down"}`)),
	}

	snapshot := snapshotPrimaryError(res)
	if snapshot == nil {
		t.Fatal("expected a snapshot")
	}
	if snapshot.status != 503 {
		t.Errorf("snapshot status = %d, want 503", snapshot.status)
	}

	rebuilt := rebuildPrimaryErrorResponse(*snapshot)
	if rebuilt.StatusCode != 503 {
		t.Errorf("rebuilt status = %d, want 503", rebuilt.StatusCode)
	}
	if got := rebuilt.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("rebuilt Content-Type = %q", got)
	}
	if got := rebuilt.Header.Get("Retry-After"); got != "30" {
		t.Errorf("rebuilt Retry-After = %q", got)
	}
	if rebuilt.Header.Get("X-Upstream-Topology") != "" {
		t.Error("upstream miscellaneous headers must not be restored")
	}
	body, err := ioutil.ReadAll(rebuilt.Body)
	if err != nil {
		t.Fatalf("read rebuilt body failed: %v", err)
	}
	if string(body) != `{"error":"primary down"}` {
		t.Errorf("rebuilt body = %q", string(body))
	}
}

func TestSnapshotPrimaryErrorNoResponse(t *testing.T) {
	if snapshot := snapshotPrimaryError(nil); snapshot != nil {
		t.Errorf("nil response must snapshot to nil, got %+v", snapshot)
	}
	res := &bfe_http.Response{StatusCode: 500, Header: make(bfe_http.Header)}
	if snapshot := snapshotPrimaryError(res); snapshot != nil {
		t.Errorf("response without body must snapshot to nil, got %+v", snapshot)
	}
}

func TestSnapshotPrimaryErrorTruncation(t *testing.T) {
	big := strings.Repeat("x", aiPrimaryErrorBodyLimit+100)
	res := &bfe_http.Response{
		StatusCode: 500,
		Header:     make(bfe_http.Header),
		Body:       ioutil.NopCloser(strings.NewReader(big)),
	}

	snapshot := snapshotPrimaryError(res)
	if snapshot == nil {
		t.Fatal("expected a snapshot")
	}
	if len(snapshot.body) != aiPrimaryErrorBodyLimit {
		t.Errorf("snapshot body len = %d, want capped %d", len(snapshot.body), aiPrimaryErrorBodyLimit)
	}

	rebuilt := rebuildPrimaryErrorResponse(*snapshot)
	body, _ := ioutil.ReadAll(rebuilt.Body)
	if len(body) != aiPrimaryErrorBodyLimit {
		t.Errorf("rebuilt body len = %d, want %d", len(body), aiPrimaryErrorBodyLimit)
	}
}

func TestShouldTriggerFallback(t *testing.T) {
	if !shouldTriggerFallback(nil, bfe_http.ConnectError{}, "") {
		t.Error("expected fallback on connect error")
	}

	// Issue #1440 (step 3): (nil, nil) is not a decidable result and must
	// be treated as fallback-eligible (hard invariant).
	if !shouldTriggerFallback(nil, nil, "") {
		t.Error("expected fallback on (nil, nil)")
	}

	// 5xx always triggers fallback
	res := &bfe_http.Response{StatusCode: 500}
	if !shouldTriggerFallback(res, nil, "") {
		t.Error("expected fallback on 5xx")
	}

	res = &bfe_http.Response{StatusCode: 503}
	if !shouldTriggerFallback(res, nil, "") {
		t.Error("expected fallback on 503")
	}

	// 2xx/3xx do not trigger fallback
	res = &bfe_http.Response{StatusCode: 200}
	if shouldTriggerFallback(res, nil, "") {
		t.Error("expected no fallback on 2xx")
	}

	res = &bfe_http.Response{StatusCode: 302}
	if shouldTriggerFallback(res, nil, "") {
		t.Error("expected no fallback on 3xx")
	}

	// Specific 4xx (aligned with issue #1317 and Bifrost classification)
	fallback4xx := []int{400, 401, 402, 403, 422, 429}
	for _, code := range fallback4xx {
		res = &bfe_http.Response{StatusCode: code}
		if !shouldTriggerFallback(res, nil, "") {
			t.Errorf("expected fallback on %d", code)
		}
	}

	// Other 4xx should not trigger fallback
	nonFallback4xx := []int{404, 405, 406, 408, 409, 410, 413}
	for _, code := range nonFallback4xx {
		res = &bfe_http.Response{StatusCode: code}
		if shouldTriggerFallback(res, nil, "") {
			t.Errorf("expected no fallback on %d", code)
		}
	}
}

func TestGetResponseStatus(t *testing.T) {
	if getResponseStatus(nil) != 0 {
		t.Error("expected 0 for nil response")
	}

	res := &bfe_http.Response{StatusCode: 200}
	if getResponseStatus(res) != 200 {
		t.Errorf("expected 200, got %d", getResponseStatus(res))
	}
}

func TestSelectAIKeyDistribution(t *testing.T) {
	keys := []cluster_conf.AIKey{
		{Name: "key-a", Key: "ak-a", Weight: 70},
		{Name: "key-b", Key: "ak-b", Weight: 30},
	}

	counts := make(map[string]int)
	for i := 0; i < 1000; i++ {
		key, _ := selectAIKey(keys)
		counts[key.Name]++
	}

	if counts["key-a"] == 0 || counts["key-b"] == 0 {
		t.Errorf("expected both keys to be selected, got %v", counts)
	}

	if counts["key-a"] < counts["key-b"] {
		t.Errorf("expected key-a selected more often than key-b, got %v", counts)
	}
}

func TestSelectAIKeyZeroWeightNotSelected(t *testing.T) {
	keys := []cluster_conf.AIKey{
		{Name: "key-a", Key: "ak-a", Weight: 100},
		{Name: "key-b", Key: "ak-b", Weight: 0},
	}

	for i := 0; i < 100; i++ {
		key, _ := selectAIKey(keys)
		if key.Name == "key-b" {
			t.Error("key-b has zero weight and should not be selected")
		}
	}
}

func TestChooseNextAIKeyRotateOn429(t *testing.T) {
	keys := []cluster_conf.AIKey{
		{Name: "key-a", Key: "ak-a", Weight: 50},
		{Name: "key-b", Key: "ak-b", Weight: 50},
	}

	state := newAIKeyAttemptState()

	// first selection
	idx1, key1, ok := chooseNextAIKey(keys, nil, state)
	if !ok {
		t.Fatal("expected to select a key")
	}

	// mark first key as 429 used
	state.usedSet[idx1] = struct{}{}

	// second selection should choose the other key
	idx2, key2, ok := chooseNextAIKey(keys, nil, state)
	if !ok {
		t.Fatal("expected to select a key")
	}
	if idx2 == idx1 {
		t.Errorf("expected different key after 429, got same index %d", idx2)
	}
	if key2.Name == key1.Name {
		t.Errorf("expected different key name after 429, got %s", key2.Name)
	}

	// mark second key as 429 used, no eligible keys left
	state.usedSet[idx2] = struct{}{}
	_, _, ok = chooseNextAIKey(keys, nil, state)
	if !ok {
		t.Error("expected reset used_set and reselect when all alive keys used")
	}
}

func TestChooseNextAIKeyDeadOn403(t *testing.T) {
	keys := []cluster_conf.AIKey{
		{Name: "key-a", Key: "ak-a", Weight: 100},
	}

	state := newAIKeyAttemptState()
	state.deadSet[0] = struct{}{}

	_, _, ok := chooseNextAIKey(keys, nil, state)
	if ok {
		t.Error("expected no key available when the only key is dead")
	}
}

func TestCalcBackoff(t *testing.T) {
	// attempt 1: initial value (with ±20% jitter)
	b1 := calcBackoff(100, 1000, 1)
	if b1 < time.Duration(90)*time.Millisecond || b1 > time.Duration(110)*time.Millisecond {
		t.Errorf("expected backoff around 100ms, got %v", b1)
	}

	// attempt 2: doubled (with ±20% jitter)
	b2 := calcBackoff(100, 1000, 2)
	if b2 < time.Duration(180)*time.Millisecond || b2 > time.Duration(220)*time.Millisecond {
		t.Errorf("expected backoff around 200ms, got %v", b2)
	}

	// attempt 5: capped at max (with ±20% jitter)
	b5 := calcBackoff(100, 500, 5)
	if b5 < time.Duration(450)*time.Millisecond || b5 > time.Duration(550)*time.Millisecond {
		t.Errorf("expected backoff capped around 500ms, got %v", b5)
	}
}

func TestDefaultAIKeyPolicy(t *testing.T) {
	policy := defaultAIKeyPolicy()
	if policy.Strategy != "weighted_random" {
		t.Errorf("expected strategy weighted_random, got %s", policy.Strategy)
	}
	if policy.MaxRetries != 0 {
		t.Errorf("expected max_retries 0, got %d", policy.MaxRetries)
	}
	if policy.RetryBackoffInitial != 500 {
		t.Errorf("expected retry_backoff_initial 500, got %d", policy.RetryBackoffInitial)
	}
	if policy.RetryBackoffMax != 5000 {
		t.Errorf("expected retry_backoff_max 5000, got %d", policy.RetryBackoffMax)
	}
	if policy.SessionAffinityPenaltyTTL429 != 60 {
		t.Errorf("expected penalty ttl 429 default 60, got %d", policy.SessionAffinityPenaltyTTL429)
	}
	if policy.SessionAffinityPenaltyTTLAuth != 300 {
		t.Errorf("expected penalty ttl auth default 300, got %d", policy.SessionAffinityPenaltyTTLAuth)
	}
}

func TestStripProviderPrefix(t *testing.T) {
	model := "openrouter/anthropic/claude-sonnet-4.6"
	stripped, ok := stripProviderPrefix(model, "openrouter/")
	if !ok {
		t.Error("expected stripping to succeed")
	}
	if stripped != "anthropic/claude-sonnet-4.6" {
		t.Errorf("expected stripped model anthropic/claude-sonnet-4.6, got %s", stripped)
	}
}

func TestStripProviderPrefixNoMatch(t *testing.T) {
	model := "anthropic/claude-sonnet-4.6"
	stripped, ok := stripProviderPrefix(model, "openrouter/")
	if ok {
		t.Error("expected stripping to be skipped when prefix does not match")
	}
	if stripped != model {
		t.Errorf("expected model unchanged, got %s", stripped)
	}
}

func TestStripProviderPrefixEmptyResult(t *testing.T) {
	model := "openrouter/"
	stripped, ok := stripProviderPrefix(model, "openrouter/")
	if ok {
		t.Error("expected stripping to be skipped when result is empty")
	}
	if stripped != model {
		t.Errorf("expected model unchanged, got %s", stripped)
	}
}

func TestComputeTargetModelNoOverride(t *testing.T) {
	model := computeTargetModel("gpt-4", "", nil)
	if model != "gpt-4" {
		t.Errorf("expected gpt-4, got %s", model)
	}
}

func TestComputeTargetModelAttemptOverride(t *testing.T) {
	model := computeTargetModel("gpt-4", "gpt-3.5", nil)
	if model != "gpt-3.5" {
		t.Errorf("expected gpt-3.5, got %s", model)
	}
}

func TestComputeTargetModelStripPrefix(t *testing.T) {
	aiConf := &cluster_conf.AIConf{
		MatchPrefix: "openrouter/",
		StripPrefix: true,
	}
	model := computeTargetModel("openrouter/modelA", "", aiConf)
	if model != "modelA" {
		t.Errorf("expected modelA, got %s", model)
	}
}

func TestComputeTargetModelStripPrefixAfterOverride(t *testing.T) {
	aiConf := &cluster_conf.AIConf{
		MatchPrefix: "openrouter/",
		StripPrefix: true,
	}
	model := computeTargetModel("clientprefix/mymodel", "openrouter/modelA", aiConf)
	if model != "modelA" {
		t.Errorf("expected modelA, got %s", model)
	}
}

func TestComputeTargetModelModelMapping(t *testing.T) {
	mappings := map[string]string{"modelA": "mapped-model"}
	aiConf := &cluster_conf.AIConf{
		ModelMapping: &mappings,
	}
	model := computeTargetModel("modelA", "", aiConf)
	if model != "mapped-model" {
		t.Errorf("expected mapped-model, got %s", model)
	}
}

func TestComputeTargetModelFullChain(t *testing.T) {
	mappings := map[string]string{"modelA": "mapped-model"}
	aiConf := &cluster_conf.AIConf{
		MatchPrefix:  "openrouter/",
		StripPrefix:  true,
		ModelMapping: &mappings,
	}
	model := computeTargetModel("clientprefix/original", "openrouter/modelA", aiConf)
	if model != "mapped-model" {
		t.Errorf("expected mapped-model, got %s", model)
	}
}

func TestComputeTargetModelFallbackRecompute(t *testing.T) {
	// Simulates fallback scenario: primary cluster mapped clientprefix/mymodel
	// to mapped-primary-model; fallback cluster should recompute from ClientModel.
	primaryMappings := map[string]string{"modelA": "mapped-primary-model"}
	primaryConf := &cluster_conf.AIConf{
		MatchPrefix:  "openrouter/",
		StripPrefix:  true,
		ModelMapping: &primaryMappings,
	}
	primaryModel := computeTargetModel("clientprefix/mymodel", "openrouter/modelA", primaryConf)
	if primaryModel != "mapped-primary-model" {
		t.Errorf("expected mapped-primary-model, got %s", primaryModel)
	}

	fallbackModel := computeTargetModel("clientprefix/mymodel", "", nil)
	if fallbackModel != "clientprefix/mymodel" {
		t.Errorf("expected fallback to recompute from ClientModel, got %s", fallbackModel)
	}
}

func TestComputeTargetModelStripPrefixNoMatch(t *testing.T) {
	aiConf := &cluster_conf.AIConf{
		MatchPrefix: "openrouter/",
		StripPrefix: true,
	}
	model := computeTargetModel("anthropic/claude", "", aiConf)
	if model != "anthropic/claude" {
		t.Errorf("expected anthropic/claude unchanged, got %s", model)
	}
}

func TestComputeTargetModelMappingNoMatch(t *testing.T) {
	mappings := map[string]string{"modelA": "mapped-model"}
	aiConf := &cluster_conf.AIConf{
		ModelMapping: &mappings,
	}
	model := computeTargetModel("modelB", "", aiConf)
	if model != "modelB" {
		t.Errorf("expected modelB unchanged, got %s", model)
	}
}

// mockRedisClient is a simple in-memory redis_client.Client for unit tests.
type mockRedisClient struct {
	data map[string]struct {
		value  []byte
		expire int
	}
	failGet bool
	failSet bool
}

func newMockRedisClient() *mockRedisClient {
	return &mockRedisClient{
		data: make(map[string]struct {
			value  []byte
			expire int
		}),
	}
}

func (m *mockRedisClient) Setex(key string, value []byte, expire int) error {
	if m.failSet {
		return errors.New("redis setex failed")
	}
	m.data[key] = struct {
		value  []byte
		expire int
	}{value: value, expire: expire}
	return nil
}

// Get mirrors the production redis_bns semantics: a missing key is reported as
// redis.ErrNil, not as (nil, nil) (issue #1472). Keeping the mock faithful is
// what makes the affinity miss path testable at all.
func (m *mockRedisClient) Get(key string) (interface{}, error) {
	if m.failGet {
		return nil, errors.New("redis get failed")
	}
	v, ok := m.data[key]
	if !ok {
		return nil, redis.ErrNil
	}
	return v.value, nil
}

func (m *mockRedisClient) Expire(key string, expire int) error {
	if v, ok := m.data[key]; ok {
		v.expire = expire
		m.data[key] = v
	}
	return nil
}

func (m *mockRedisClient) Incr(key string) (int64, error) {
	panic("not implemented")
}

func (m *mockRedisClient) IncrAndExpire(key string, expire int) (int64, error) {
	panic("not implemented")
}

func (m *mockRedisClient) Decr(key string) (int64, error) {
	panic("not implemented")
}

func (m *mockRedisClient) PIncr(keys []string) ([]int64, error) {
	panic("not implemented")
}

func (m *mockRedisClient) GetInt64(key string) (int64, error) {
	panic("not implemented")
}

func (m *mockRedisClient) GetInt64Batch(keys []string) ([]int64, error) {
	panic("not implemented")
}

func (m *mockRedisClient) IncrBy(key string, delta int64) (int64, error) {
	panic("not implemented")
}

func (m *mockRedisClient) Delete(key string) error {
	delete(m.data, key)
	return nil
}

func (m *mockRedisClient) HGetAll(key string) (map[string]string, error) {
	return nil, nil
}

func (m *mockRedisClient) NewScript(src string) redis_client.RedisScript {
	return &mockRedisScript{client: m}
}

// mockRedisScript implements the SET NX EX script used by target affinity:
// Run(key, value, ttl) returns 1 when the key was absent and got written,
// 0 when it already existed.
type mockRedisScript struct {
	client *mockRedisClient
}

func (s *mockRedisScript) Run(key string, args ...interface{}) (interface{}, error) {
	if s.client.failSet {
		return nil, errors.New("redis script failed")
	}
	if _, ok := s.client.data[key]; ok {
		return int64(0), nil
	}
	value, _ := args[0].(string)
	ttl, _ := args[1].(int)
	s.client.data[key] = struct {
		value  []byte
		expire int
	}{value: []byte(value), expire: ttl}
	return int64(1), nil
}

func TestDefaultAIKeyPolicyIncludesAffinityDefaults(t *testing.T) {
	policy := defaultAIKeyPolicy()
	if policy.SessionAffinity != false {
		t.Errorf("expected SessionAffinity false, got %v", policy.SessionAffinity)
	}
	if policy.SessionAffinityTTL != 600 {
		t.Errorf("expected SessionAffinityTTL 600, got %d", policy.SessionAffinityTTL)
	}
	if policy.SessionAffinityRedisPrefix != "bfe:ai:key_affinity" {
		t.Errorf("expected SessionAffinityRedisPrefix bfe:ai:key_affinity, got %s", policy.SessionAffinityRedisPrefix)
	}
	if policy.SessionAffinityPenaltyEnable != true {
		t.Errorf("expected SessionAffinityPenaltyEnable true, got %v", policy.SessionAffinityPenaltyEnable)
	}
	if policy.SessionAffinityPenaltyTTL429 != 60 {
		t.Errorf("expected SessionAffinityPenaltyTTL429 60, got %d", policy.SessionAffinityPenaltyTTL429)
	}
	if policy.SessionAffinityPenaltyTTLAuth != 300 {
		t.Errorf("expected SessionAffinityPenaltyTTLAuth 300, got %d", policy.SessionAffinityPenaltyTTLAuth)
	}
}

func TestChooseAIKeyWithAffinity_SingleKey(t *testing.T) {
	keys := []cluster_conf.AIKey{
		{Name: "key-a", Key: "ak-a", Weight: 100},
	}
	policy := cluster_conf.AIKeyPolicy{
		Strategy:                     "weighted_random",
		SessionAffinity:              true,
		SessionAffinityTTL:           300,
		SessionAffinityRedisPrefix:   "bfe:ai:key_affinity",
		SessionAffinityPenaltyEnable: true,
	}
	state := newAIKeyAttemptState()
	client := newMockRedisClient()

	idx, key, boundName, ok := chooseAIKeyWithAffinity("cluster", keys, policy, state, client, "session-1", nil, nil)
	if !ok {
		t.Fatal("expected to select key")
	}
	if idx != 0 || key.Name != "key-a" {
		t.Errorf("expected key-a, got %s", key.Name)
	}
	if boundName != "key-a" {
		t.Errorf("expected bound name key-a for single key, got %s", boundName)
	}
	// single key should not touch redis
	if len(client.data) != 0 {
		t.Errorf("expected no redis access for single key, got %d entries", len(client.data))
	}
}

func TestChooseAIKeyWithAffinity_Hit(t *testing.T) {
	keys := []cluster_conf.AIKey{
		{Name: "key-a", Key: "ak-a", Weight: 50},
		{Name: "key-b", Key: "ak-b", Weight: 50},
	}
	policy := cluster_conf.AIKeyPolicy{
		Strategy:                     "weighted_random",
		SessionAffinity:              true,
		SessionAffinityTTL:           300,
		SessionAffinityRedisPrefix:   "bfe:ai:key_affinity",
		SessionAffinityPenaltyEnable: true,
	}
	state := newAIKeyAttemptState()
	client := newMockRedisClient()
	client.Setex("bfe:ai:key_affinity:cluster:session-1", []byte("key-b"), 300)

	proxyState := &ProxyState{
		ReqAiKeyAffinityHit: new(metrics.Counter),
	}

	_, key, boundName, ok := chooseAIKeyWithAffinity("cluster", keys, policy, state, client, "session-1", proxyState, nil)
	if !ok {
		t.Fatal("expected to select key")
	}
	if key.Name != "key-b" {
		t.Errorf("expected key-b from binding, got %s", key.Name)
	}
	if boundName != "key-b" {
		t.Errorf("expected boundName key-b, got %s", boundName)
	}
	if proxyState.ReqAiKeyAffinityHit.Get() != 1 {
		t.Errorf("expected affinity hit counter 1, got %d", proxyState.ReqAiKeyAffinityHit.Get())
	}
}

func TestChooseAIKeyWithAffinity_Miss(t *testing.T) {
	keys := []cluster_conf.AIKey{
		{Name: "key-a", Key: "ak-a", Weight: 50},
		{Name: "key-b", Key: "ak-b", Weight: 50},
	}
	policy := cluster_conf.AIKeyPolicy{
		Strategy:                     "weighted_random",
		SessionAffinity:              true,
		SessionAffinityTTL:           300,
		SessionAffinityRedisPrefix:   "bfe:ai:key_affinity",
		SessionAffinityPenaltyEnable: true,
	}
	state := newAIKeyAttemptState()
	client := newMockRedisClient()

	proxyState := &ProxyState{
		ReqAiKeyAffinityMiss: new(metrics.Counter),
	}

	idx, _, boundName, ok := chooseAIKeyWithAffinity("cluster", keys, policy, state, client, "session-1", proxyState, nil)
	if !ok {
		t.Fatal("expected to select key")
	}
	if idx < 0 || idx >= len(keys) {
		t.Errorf("expected valid index, got %d", idx)
	}
	if boundName != "" {
		t.Errorf("expected no previous binding, got %s", boundName)
	}
	if proxyState.ReqAiKeyAffinityMiss.Get() != 1 {
		t.Errorf("expected affinity miss counter 1, got %d", proxyState.ReqAiKeyAffinityMiss.Get())
	}
	// binding should be written
	if _, exists := client.data["bfe:ai:key_affinity:cluster:session-1"]; !exists {
		t.Error("expected binding to be written to redis")
	}
}

func TestChooseAIKeyWithAffinity_RedisErrFallback(t *testing.T) {
	keys := []cluster_conf.AIKey{
		{Name: "key-a", Key: "ak-a", Weight: 50},
		{Name: "key-b", Key: "ak-b", Weight: 50},
	}
	policy := cluster_conf.AIKeyPolicy{
		Strategy:                     "weighted_random",
		SessionAffinity:              true,
		SessionAffinityTTL:           300,
		SessionAffinityRedisPrefix:   "bfe:ai:key_affinity",
		SessionAffinityPenaltyEnable: true,
	}
	state := newAIKeyAttemptState()
	client := newMockRedisClient()
	client.failGet = true

	proxyState := &ProxyState{
		ReqAiKeyAffinityRedisErr: new(metrics.Counter),
	}

	idx, _, _, ok := chooseAIKeyWithAffinity("cluster", keys, policy, state, client, "session-1", proxyState, nil)
	if !ok {
		t.Fatal("expected fallback to random")
	}
	if idx < 0 || idx >= len(keys) {
		t.Errorf("expected valid index, got %d", idx)
	}
	if proxyState.ReqAiKeyAffinityRedisErr.Get() != 1 {
		t.Errorf("expected redis err counter 1, got %d", proxyState.ReqAiKeyAffinityRedisErr.Get())
	}
}

// TestRedisGetBinding_MissIsNotError pins the issue #1472 contract: an absent
// binding is a miss (no error), while a real Redis failure is still an error.
func TestRedisGetBinding_MissIsNotError(t *testing.T) {
	policy := cluster_conf.AIKeyPolicy{
		Strategy:                     "weighted_random",
		SessionAffinity:              true,
		SessionAffinityTTL:           300,
		SessionAffinityRedisPrefix:   "bfe:ai:key_affinity",
		SessionAffinityPenaltyEnable: true,
	}

	bound, err := redisGetBinding("cluster", "session-1", policy, newMockRedisClient())
	if err != nil {
		t.Fatalf("expected miss without error, got err=%v", err)
	}
	if bound != "" {
		t.Errorf("expected empty binding on miss, got %s", bound)
	}

	client := newMockRedisClient()
	client.failGet = true
	if _, err := redisGetBinding("cluster", "session-1", policy, client); err == nil {
		t.Error("expected real redis failure to be reported as an error")
	}
}

// TestChooseAIKeyWithAffinity_MissNotRedisErr covers the first request of a
// fresh session (issue #1472): the missing binding must count as a miss, must
// not be counted as a Redis error, and must be written before the forward.
func TestChooseAIKeyWithAffinity_MissNotRedisErr(t *testing.T) {
	keys := []cluster_conf.AIKey{
		{Name: "key-a", Key: "ak-a", Weight: 50},
		{Name: "key-b", Key: "ak-b", Weight: 50},
	}
	policy := cluster_conf.AIKeyPolicy{
		Strategy:                     "weighted_random",
		SessionAffinity:              true,
		SessionAffinityTTL:           300,
		SessionAffinityRedisPrefix:   "bfe:ai:key_affinity",
		SessionAffinityPenaltyEnable: true,
	}
	state := newAIKeyAttemptState()
	client := newMockRedisClient()

	proxyState := &ProxyState{
		ReqAiKeyAffinityHit:      new(metrics.Counter),
		ReqAiKeyAffinityMiss:     new(metrics.Counter),
		ReqAiKeyAffinityRedisErr: new(metrics.Counter),
	}

	idx, key, boundName, ok := chooseAIKeyWithAffinity("cluster", keys, policy, state, client, "session-1", proxyState, nil)
	if !ok {
		t.Fatal("expected to select key")
	}
	if idx < 0 || idx >= len(keys) || key.Name == "" {
		t.Fatalf("expected a valid selected key, got idx=%d key=%+v", idx, key)
	}
	if boundName != "" {
		t.Errorf("expected no previous binding, got %s", boundName)
	}
	if got := proxyState.ReqAiKeyAffinityMiss.Get(); got != 1 {
		t.Errorf("expected affinity miss counter 1, got %d", got)
	}
	if got := proxyState.ReqAiKeyAffinityRedisErr.Get(); got != 0 {
		t.Errorf("expected no affinity redis error on a plain miss, got %d", got)
	}
	if got := proxyState.ReqAiKeyAffinityHit.Get(); got != 0 {
		t.Errorf("expected no affinity hit on a plain miss, got %d", got)
	}
	bound, exists := client.data["bfe:ai:key_affinity:cluster:session-1"]
	if !exists {
		t.Fatal("expected binding to be written to redis")
	}
	if string(bound.value) != key.Name {
		t.Errorf("expected binding %s, got %s", key.Name, bound.value)
	}
}

// TestRedisGetBatchBinding_MissNotRedisErr is the batch-namespace counterpart
// of the miss normalization: the first operation of a batch has no binding and
// must not be counted as a Redis error.
func TestRedisGetBatchBinding_MissNotRedisErr(t *testing.T) {
	hint := &bfe_basic.AiBatchRouteHint{BatchId: "batch-1"}
	client := newMockRedisClient()
	proxyState := &ProxyState{ReqAiKeyAffinityRedisErr: new(metrics.Counter)}

	if bound := redisGetBatchBinding("cluster", hint, client, proxyState); bound != "" {
		t.Errorf("expected empty batch binding, got %s", bound)
	}
	if got := proxyState.ReqAiKeyAffinityRedisErr.Get(); got != 0 {
		t.Errorf("expected no affinity redis error on a plain miss, got %d", got)
	}

	client.failGet = true
	proxyState = &ProxyState{ReqAiKeyAffinityRedisErr: new(metrics.Counter)}
	if bound := redisGetBatchBinding("cluster", hint, client, proxyState); bound != "" {
		t.Errorf("expected empty batch binding on redis failure, got %s", bound)
	}
	if got := proxyState.ReqAiKeyAffinityRedisErr.Get(); got != 1 {
		t.Errorf("expected redis err counter 1 on a real failure, got %d", got)
	}
}

func TestChooseAIKeyWithAffinity_PenaltySkip(t *testing.T) {
	keys := []cluster_conf.AIKey{
		{Name: "key-a", Key: "ak-a", Weight: 50},
		{Name: "key-b", Key: "ak-b", Weight: 50},
	}
	policy := cluster_conf.AIKeyPolicy{
		Strategy:                     "weighted_random",
		SessionAffinity:              true,
		SessionAffinityTTL:           300,
		SessionAffinityRedisPrefix:   "bfe:ai:key_affinity",
		SessionAffinityPenaltyEnable: true,
	}
	state := newAIKeyAttemptState()
	client := newMockRedisClient()
	client.Setex("bfe:ai:key_affinity:penalty:cluster:key-a", []byte("429"), 60)

	proxyState := &ProxyState{
		ReqAiKeyAffinityPenaltySkip: new(metrics.Counter),
	}

	// force deterministic selection: only key-b is eligible
	_, key, _, ok := chooseAIKeyWithAffinity("cluster", keys, policy, state, client, "session-1", proxyState, nil)
	if !ok {
		t.Fatal("expected to select key")
	}
	if key.Name != "key-b" {
		t.Errorf("expected key-b after penalty skip, got %s", key.Name)
	}
	if proxyState.ReqAiKeyAffinityPenaltySkip.Get() != 1 {
		t.Errorf("expected penalty skip counter 1, got %d", proxyState.ReqAiKeyAffinityPenaltySkip.Get())
	}
}

func TestChooseAIKeyWithAffinity_Disabled(t *testing.T) {
	keys := []cluster_conf.AIKey{
		{Name: "key-a", Key: "ak-a", Weight: 50},
		{Name: "key-b", Key: "ak-b", Weight: 50},
	}
	policy := cluster_conf.AIKeyPolicy{
		Strategy:                     "weighted_random",
		SessionAffinity:              false,
		SessionAffinityTTL:           300,
		SessionAffinityRedisPrefix:   "bfe:ai:key_affinity",
		SessionAffinityPenaltyEnable: true,
	}
	state := newAIKeyAttemptState()
	client := newMockRedisClient()

	idx, _, boundName, ok := chooseAIKeyWithAffinity("cluster", keys, policy, state, client, "session-1", nil, nil)
	if !ok {
		t.Fatal("expected to select key")
	}
	if idx < 0 || idx >= len(keys) {
		t.Errorf("expected valid index, got %d", idx)
	}
	if boundName != "" {
		t.Errorf("expected no binding when disabled, got %s", boundName)
	}
	if len(client.data) != 0 {
		t.Errorf("expected no redis access when disabled, got %d entries", len(client.data))
	}
}

// isBatchPassthroughMode + shouldRewriteBodyModel guard the request-body
// model rewrite for provider-native passthrough traffic (issue #1426):
// /v1/files multipart uploads and /v1/batches create JSON must reach the
// backend byte-for-byte even when the AI route carries a non-empty target
// model.
func TestShouldRewriteBodyModel(t *testing.T) {
	jsonHeader := func(ct string) bfe_http.Header {
		h := make(bfe_http.Header)
		if ct != "" {
			h.Set("Content-Type", ct)
		}
		return h
	}
	chatMeta := &bfe_basic.AiBasicInfo{Mode: bfe_basic.ModeChat}
	fileMeta := &bfe_basic.AiBasicInfo{Mode: bfe_basic.ModeFile}
	batchMeta := &bfe_basic.AiBasicInfo{Mode: bfe_basic.ModeBatch}

	cases := []struct {
		name        string
		meta        *bfe_basic.AiBasicInfo
		contentType string
		target      string
		body        string
		want        bool
	}{
		{"chat json body rewritten", chatMeta, "application/json", "m-a", "m-b", true},
		{"chat json with charset rewritten", chatMeta, "application/json; charset=utf-8", "m-a", "m-b", true},
		{"chat +json suffix rewritten", chatMeta, "application/problem+json", "m-a", "m-b", true},
		// clients that send a JSON body without Content-Type keep working
		{"chat missing content-type rewritten", chatMeta, "", "m-a", "m-b", true},
		{"chat malformed content-type rewritten", chatMeta, "not a media type;==", "m-a", "m-b", true},
		{"equal model not rewritten", chatMeta, "application/json", "m-a", "m-a", false},
		{"empty target not rewritten", chatMeta, "application/json", "", "m-b", false},
		// issue #1426: passthrough modes never rewrite, whatever the Content-Type
		{"file multipart not rewritten", fileMeta, "multipart/form-data; boundary=x", "m-a", "", false},
		{"batch json not rewritten", batchMeta, "application/json", "m-a", "", false},
		// defense in depth: explicit non-JSON Content-Type wins over the mode
		{"chat multipart not rewritten", chatMeta, "multipart/form-data; boundary=x", "m-a", "", false},
		{"chat text not rewritten", chatMeta, "text/plain", "m-a", "", false},
		{"chat octet-stream not rewritten", chatMeta, "application/octet-stream", "m-a", "", false},
	}
	for _, c := range cases {
		if got := shouldRewriteBodyModel(c.meta, jsonHeader(c.contentType), c.target, c.body); got != c.want {
			t.Errorf("%s: shouldRewriteBodyModel = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestAiClusterInvokeExhaustionReturnsSynthetic429 verifies issue #1440:
// when no AI key can be selected (here: the only configured key has
// Weight=0), aiClusterInvoke must return a decidable synthetic 429 response
// instead of (nil, nil), so the outer ServeHTTPForAI fallback decision can
// trigger cluster fallback or hand the client a retryable 429.
func TestAiClusterInvokeExhaustionReturnsSynthetic429(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	boolPtr := func(v bool) *bool { return &v }
	strPtr := func(v string) *string { return &v }

	clusterName := "exhausted-cluster"
	clusterConfs := cluster_conf.BfeClusterConf{
		Version: strPtr("test"),
		Config: &cluster_conf.ClusterToConf{
			clusterName: {
				ClusterBasic: &cluster_conf.ClusterBasicConf{
					TimeoutReadClient:      intPtr(1000),
					TimeoutWriteClient:     intPtr(1000),
					TimeoutReadClientAgain: intPtr(1000),
					ReqWriteBufferSize:     intPtr(4096),
					ReqFlushInterval:       intPtr(0),
					ResFlushInterval:       intPtr(0),
					CancelOnClientClose:    boolPtr(false),
					DisableHostHeader:      boolPtr(false),
					DisableHealthCheck:     boolPtr(true),
				},
				AIConf: &cluster_conf.AIConf{
					Keys: []cluster_conf.AIKey{
						{Name: "key-zero", Key: "ak-zero", Weight: 0},
					},
					// KeyPolicy nil -> defaultAIKeyPolicy(): MaxRetries=0,
					// SessionAffinity=false, no redis needed.
				},
			},
		},
	}
	clusterTable := new(bfe_route.ClusterTable)
	clusterTable.BasicInit(clusterConfs)
	serverConf := &bfe_route.ServerDataConf{ClusterTable: clusterTable}

	conn, _ := net.Pipe()
	defer conn.Close()
	httpReq := &bfe_http.Request{
		Method: "POST",
		URL:    &url.URL{Path: "/v1/chat/completions"},
		Header: bfe_http.Header{},
		Body:   ioutil.NopCloser(strings.NewReader(`{"model":"m"}`)),
	}
	httpReq.Header.Set(bfe_basic.HeaderXRequestId, "tc09-req-id")
	basicReq := &bfe_basic.Request{HttpRequest: httpReq, Connection: conn}

	rp := NewReverseProxy(nil, new(ProxyState))
	// dev branch dereferences srv (AIKeyAffinityRedis) unconditionally
	srv := &BfeServer{}
	attempt := aiForwardAttempt{ClusterName: clusterName, Model: "m"}

	res, _, cluster, err, _ := rp.aiClusterInvoke(srv, serverConf, basicReq, nil, attempt, nil, "m")
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if cluster == nil || cluster.Name != clusterName {
		t.Fatalf("expected cluster %s, got %v", clusterName, cluster)
	}
	if res == nil {
		t.Fatal("expected synthetic 429 response, got nil (issue #1440)")
	}
	if res.StatusCode != 429 {
		t.Fatalf("expected status 429, got %d", res.StatusCode)
	}
	// issue #1441: the ErrCode sentinel carries the error code for access-log
	// attribution; it must NOT be ErrAiRateLimit (that would suppress
	// cluster fallback and stop key rotation).
	if basicReq.ErrCode != bfe_basic.ErrAiNoAvailableKey {
		t.Errorf("expected ErrCode %v, got %v", bfe_basic.ErrAiNoAvailableKey, basicReq.ErrCode)
	}
	if basicReq.ErrCode == bfe_basic.ErrAiRateLimit {
		t.Error("ErrCode must not be ErrAiRateLimit (would suppress fallback)")
	}
	if ct := res.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("expected JSON content type, got %q", ct)
	}
	// The unified AiError form marks the response as gateway-generated so
	// normalizeUpstreamError (AIConf.NormalizeUpstreamError) leaves it alone.
	if res.Header.Get(bfe_basic.HeaderBfeGwError) != "1" {
		t.Errorf("expected %s header on gateway-generated synthetic 429", bfe_basic.HeaderBfeGwError)
	}
	// issue #1441 (round 2): correlation headers (ai_error_codes.md §3.3) so
	// the client can trace this error back to the access log (logid) and the
	// key selection/penalty trail.
	if got := res.Header.Get(bfe_basic.HeaderBfeLogId); got == "" || got != basicReq.LogId {
		t.Errorf("expected non-empty %s back-filled into basicReq.LogId, got header %q logid %q",
			bfe_basic.HeaderBfeLogId, got, basicReq.LogId)
	}
	if got := res.Header.Get(bfe_basic.HeaderXRequestId); got != "tc09-req-id" {
		t.Errorf("expected echoed X-Request-ID %q, got %q", "tc09-req-id", got)
	}
	// issue #1441: unified AiError body with error.code (§3.2 必填),
	// retry_after_seconds detail and a Retry-After header.
	// Issue #1448: the hint follows the 429 penalty TTL. This case has
	// KeyPolicy == nil, so defaultAIKeyPolicy() supplies 60.
	expectedRetryAfter := defaultAIKeyPolicy().SessionAffinityPenaltyTTL429
	if res.Header.Get("Retry-After") != strconv.Itoa(expectedRetryAfter) {
		t.Errorf("expected Retry-After %d, got %q", expectedRetryAfter, res.Header.Get("Retry-After"))
	}
	body, readErr := ioutil.ReadAll(res.Body)
	if readErr != nil {
		t.Fatalf("read body failed: %v", readErr)
	}
	var aiErrBody bfe_basic.AiErrorBody
	if jsonErr := json.Unmarshal(body, &aiErrBody); jsonErr != nil {
		t.Fatalf("body is not a unified AiError JSON: %v, body: %s", jsonErr, body)
	}
	if aiErrBody.Error.Code != bfe_basic.CodeNoAvailableKey {
		t.Errorf("expected error.code %q, got %q", bfe_basic.CodeNoAvailableKey, aiErrBody.Error.Code)
	}
	if aiErrBody.Error.Type != bfe_basic.TypeRateLimitError {
		t.Errorf("expected error.type %q, got %q", bfe_basic.TypeRateLimitError, aiErrBody.Error.Type)
	}
	if aiErrBody.Error.Details == nil || aiErrBody.Error.Details.RetryAfterSeconds != expectedRetryAfter {
		t.Errorf("expected error.details.retry_after_seconds=%d, got %+v", expectedRetryAfter, aiErrBody.Error.Details)
	}
}

// TestAiClusterInvokeSynthetic429RetryAfterFollowsPolicy pins issue #1448: the
// Retry-After hint of the synthetic 429 must follow the cluster's 429 penalty
// TTL instead of a hard-coded constant. The cluster is built directly (bypassing
// AIConfCheck), so the TTL is set explicitly on purpose: this is also the
// "policy not normalized by the loader" boundary.
func TestAiClusterInvokeSynthetic429RetryAfterFollowsPolicy(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	boolPtr := func(v bool) *bool { return &v }
	strPtr := func(v string) *string { return &v }

	const (
		clusterName  = "exhausted-cluster-ttl"
		penaltyTTL   = 30
		wantRetryTTL = 30
	)

	clusterConfs := cluster_conf.BfeClusterConf{
		Version: strPtr("test"),
		Config: &cluster_conf.ClusterToConf{
			clusterName: {
				ClusterBasic: &cluster_conf.ClusterBasicConf{
					TimeoutReadClient:      intPtr(1000),
					TimeoutWriteClient:     intPtr(1000),
					TimeoutReadClientAgain: intPtr(1000),
					ReqWriteBufferSize:     intPtr(4096),
					ReqFlushInterval:       intPtr(0),
					ResFlushInterval:       intPtr(0),
					CancelOnClientClose:    boolPtr(false),
					DisableHostHeader:      boolPtr(false),
					DisableHealthCheck:     boolPtr(true),
				},
				AIConf: &cluster_conf.AIConf{
					Keys: []cluster_conf.AIKey{
						{Name: "key-zero", Key: "ak-zero", Weight: 0},
					},
					KeyPolicy: &cluster_conf.AIKeyPolicy{
						SessionAffinityPenaltyTTL429:  penaltyTTL,
						SessionAffinityPenaltyTTLAuth: 120,
					},
				},
			},
		},
	}
	clusterTable := new(bfe_route.ClusterTable)
	clusterTable.BasicInit(clusterConfs)
	serverConf := &bfe_route.ServerDataConf{ClusterTable: clusterTable}

	conn, _ := net.Pipe()
	defer conn.Close()
	httpReq := &bfe_http.Request{
		Method: "POST",
		URL:    &url.URL{Path: "/v1/chat/completions"},
		Header: bfe_http.Header{},
		Body:   ioutil.NopCloser(strings.NewReader(`{"model":"m"}`)),
	}
	basicReq := &bfe_basic.Request{HttpRequest: httpReq, Connection: conn}

	rp := NewReverseProxy(nil, new(ProxyState))
	srv := &BfeServer{}
	attempt := aiForwardAttempt{ClusterName: clusterName, Model: "m"}

	res, _, _, err, _ := rp.aiClusterInvoke(srv, serverConf, basicReq, nil, attempt, nil, "m")
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if res == nil || res.StatusCode != 429 {
		t.Fatalf("expected synthetic 429, got %+v", res)
	}
	if got := res.Header.Get("Retry-After"); got != strconv.Itoa(wantRetryTTL) {
		t.Errorf("expected Retry-After %d, got %q", wantRetryTTL, got)
	}

	body, readErr := ioutil.ReadAll(res.Body)
	if readErr != nil {
		t.Fatalf("read body failed: %v", readErr)
	}
	var aiErrBody bfe_basic.AiErrorBody
	if jsonErr := json.Unmarshal(body, &aiErrBody); jsonErr != nil {
		t.Fatalf("body is not a unified AiError JSON: %v, body: %s", jsonErr, body)
	}
	if aiErrBody.Error.Details == nil || aiErrBody.Error.Details.RetryAfterSeconds != wantRetryTTL {
		t.Errorf("expected error.details.retry_after_seconds=%d, got %+v", wantRetryTTL, aiErrBody.Error.Details)
	}
}

// TestSetKeyPenaltyTTL verifies issue #1448's write side: the TTL handed to
// Redis comes from the cluster policy, and a non-positive TTL is dropped
// instead of being written (Redis expire=0 means "never expire").
func TestSetKeyPenaltyTTL(t *testing.T) {
	policy := cluster_conf.AIKeyPolicy{
		SessionAffinityRedisPrefix:    "bfe:ai:key_affinity",
		SessionAffinityPenaltyTTL429:  30,
		SessionAffinityPenaltyTTLAuth: 120,
	}

	t.Run("429 uses the 429 ttl", func(t *testing.T) {
		client := newMockRedisClient()
		setKeyPenalty("cluster", "key-a", "429", policy.SessionAffinityPenaltyTTL429, policy, client)
		got, ok := client.data["bfe:ai:key_affinity:penalty:cluster:key-a"]
		if !ok {
			t.Fatal("expected a penalty key")
		}
		if got.expire != 30 {
			t.Errorf("expected expire 30, got %d", got.expire)
		}
	})

	t.Run("auth uses the auth ttl", func(t *testing.T) {
		client := newMockRedisClient()
		setKeyPenalty("cluster", "key-a", "401", policy.SessionAffinityPenaltyTTLAuth, policy, client)
		got, ok := client.data["bfe:ai:key_affinity:penalty:cluster:key-a"]
		if !ok {
			t.Fatal("expected a penalty key")
		}
		if got.expire != 120 {
			t.Errorf("expected expire 120, got %d", got.expire)
		}
	})

	t.Run("non-positive ttl is not written", func(t *testing.T) {
		for _, ttl := range []int{0, -1} {
			client := newMockRedisClient()
			setKeyPenalty("cluster", "key-a", "429", ttl, policy, client)
			if len(client.data) != 0 {
				t.Errorf("ttl %d: expected no penalty key, got %v", ttl, client.data)
			}
		}
	})
}

// TestFilterPenaltyKeys_ExcludesZeroWeight verifies issue #1439: a Weight=0
// key never counts as a penalty-filter candidate, so a penalized usable key
// with only Weight=0 companions yields no candidates (circuit break).
func TestFilterPenaltyKeys_ExcludesZeroWeight(t *testing.T) {
	policy := cluster_conf.AIKeyPolicy{SessionAffinityRedisPrefix: "bfe:ai:key_affinity"}
	client := newMockRedisClient()
	client.Setex("bfe:ai:key_affinity:penalty:cluster:key-a", []byte("429"), 60)

	keys := []cluster_conf.AIKey{
		{Name: "key-a", Key: "ak-a", Weight: 100},
		{Name: "key-z", Key: "ak-z", Weight: 0},
	}
	allowed, skipped := filterPenaltyKeys("cluster", keys, policy, client)
	if len(allowed) != 0 {
		t.Fatalf("expected no candidates (circuit break), got %v", allowed)
	}
	if skipped != 1 {
		t.Errorf("expected skipped=1 (only the penalized usable key), got %d", skipped)
	}
}

// TestFilterPenaltyKeys_CircuitBreakWhenAllPenalized verifies the issue
// #1439 ruling (方案乙): when every usable key is penalized the filter
// returns no candidates, instead of falling back to the penalized list.
func TestFilterPenaltyKeys_CircuitBreakWhenAllPenalized(t *testing.T) {
	policy := cluster_conf.AIKeyPolicy{SessionAffinityRedisPrefix: "bfe:ai:key_affinity"}
	client := newMockRedisClient()
	client.Setex("bfe:ai:key_affinity:penalty:cluster:key-a", []byte("429"), 60)
	client.Setex("bfe:ai:key_affinity:penalty:cluster:key-b", []byte("429"), 60)

	keys := []cluster_conf.AIKey{
		{Name: "key-a", Key: "ak-a", Weight: 50},
		{Name: "key-b", Key: "ak-b", Weight: 50},
	}
	allowed, skipped := filterPenaltyKeys("cluster", keys, policy, client)
	if len(allowed) != 0 {
		t.Fatalf("expected no candidates when all usable keys penalized, got %v", allowed)
	}
	if skipped != 2 {
		t.Errorf("expected skipped=2, got %d", skipped)
	}
}

// TestChooseAIKeyWithAffinity_PenalizedSiblingNotSkipped is the regression for
// the index-space mismatch: with key-a (index 0) penalized and marked dead, the
// healthy key-b must still be selectable. Before the fix the filtered
// candidates were re-indexed, so deadSet[0] hit key-b and the request ended in a
// synthetic 429 without trying it.
func TestChooseAIKeyWithAffinity_PenalizedSiblingNotSkipped(t *testing.T) {
	keys := []cluster_conf.AIKey{
		{Name: "key-a", Key: "ak-a", Weight: 50},
		{Name: "key-b", Key: "ak-b", Weight: 50},
	}
	policy := cluster_conf.AIKeyPolicy{
		SessionAffinity:              true,
		SessionAffinityPenaltyEnable: true,
		SessionAffinityRedisPrefix:   "bfe:ai:key_affinity",
	}
	client := newMockRedisClient()
	client.Setex("bfe:ai:key_affinity:penalty:cluster:key-a", []byte("401"), 300)

	state := newAIKeyAttemptState()
	state.deadSet[0] = struct{}{} // key-a failed in this request

	idx, key, _, ok := chooseAIKeyWithAffinity("cluster", keys, policy, state, client, "session-1", nil, nil)
	if !ok {
		t.Fatal("expected key-b to be selectable, got no candidate (index mismatch)")
	}
	if key.Name != "key-b" || idx != 1 {
		t.Fatalf("expected key-b at index 1, got %s at %d", key.Name, idx)
	}
}

// TestChooseNextAIKey_AllowedKeepsOriginalIndex pins the index contract of
// chooseNextAIKey: `allowed` is interpreted in the keys space, and nil means
// "every index" while an empty slice means "no candidate".
func TestChooseNextAIKey_AllowedKeepsOriginalIndex(t *testing.T) {
	keys := []cluster_conf.AIKey{
		{Name: "key-a", Key: "ak-a", Weight: 50},
		{Name: "key-b", Key: "ak-b", Weight: 50},
	}
	state := newAIKeyAttemptState()
	state.deadSet[0] = struct{}{} // key-a dead, and it is not in allowed anyway

	idx, key, ok := chooseNextAIKey(keys, []int{1}, state)
	if !ok || idx != 1 || key.Name != "key-b" {
		t.Fatalf("expected key-b at index 1, got %s at %d (ok=%v)", key.Name, idx, ok)
	}

	if _, _, ok := chooseNextAIKey(keys, []int{}, state); ok {
		t.Error("an empty allowed slice must mean no candidate")
	}
}

// TestChooseAIKeyWithAffinity_WeightZeroBeforeUsable covers the other shifting
// shape: a Weight=0 key before the usable one. The returned index must point at
// the usable key, so the caller's dead mark lands on the right entry.
func TestChooseAIKeyWithAffinity_WeightZeroBeforeUsable(t *testing.T) {
	keys := []cluster_conf.AIKey{
		{Name: "key-z", Key: "ak-z", Weight: 0},
		{Name: "key-a", Key: "ak-a", Weight: 100},
	}
	policy := cluster_conf.AIKeyPolicy{
		SessionAffinity:              true,
		SessionAffinityPenaltyEnable: true,
		SessionAffinityRedisPrefix:   "bfe:ai:key_affinity",
	}
	client := newMockRedisClient()
	state := newAIKeyAttemptState()

	idx, key, _, ok := chooseAIKeyWithAffinity("cluster", keys, policy, state, client, "session-1", nil, nil)
	if !ok || idx != 1 || key.Name != "key-a" {
		t.Fatalf("expected key-a at index 1, got %s at %d (ok=%v)", key.Name, idx, ok)
	}

	state.deadSet[idx] = struct{}{}
	if _, _, _, ok := chooseAIKeyWithAffinity("cluster", keys, policy, state, client, "session-1", nil, nil); ok {
		t.Error("expected no candidate once the only usable key is marked dead")
	}
}

// TestFilterPenaltyKeys_ZeroWeightNotCandidate verifies a Weight=0 key alone
// cannot keep the filter non-empty (it is excluded before penalty checks).
func TestFilterPenaltyKeys_ZeroWeightNotCandidate(t *testing.T) {
	policy := cluster_conf.AIKeyPolicy{SessionAffinityRedisPrefix: "bfe:ai:key_affinity"}
	client := newMockRedisClient()

	keys := []cluster_conf.AIKey{
		{Name: "key-z", Key: "ak-z", Weight: 0},
		{Name: "key-a", Key: "ak-a", Weight: 100},
	}
	allowed, skipped := filterPenaltyKeys("cluster", keys, policy, client)
	// The surviving index must stay in the caller's key space: key-a is the
	// second entry of `keys`, so the filter has to return 1, not 0.
	if len(allowed) != 1 || allowed[0] != 1 {
		t.Fatalf("expected [1] (key-a keeps its original index), got %v", allowed)
	}
	if skipped != 0 {
		t.Errorf("expected skipped=0 (Weight=0 exclusion is not a penalty skip), got %d", skipped)
	}
}

// TestChooseAIKeyWithAffinity_CircuitBreak verifies the end-to-end selection
// path: the only usable key penalized (with only Weight=0 companions) means
// no key can be selected, and the caller (aiClusterInvoke, issue #1440)
// turns ok=false into a synthetic 429 for cluster fallback.
func TestChooseAIKeyWithAffinity_CircuitBreak(t *testing.T) {
	keys := []cluster_conf.AIKey{
		{Name: "key-a", Key: "ak-a", Weight: 100},
		{Name: "key-z", Key: "ak-z", Weight: 0},
	}
	policy := cluster_conf.AIKeyPolicy{
		Strategy:                     "weighted_random",
		SessionAffinity:              true,
		SessionAffinityTTL:           300,
		SessionAffinityRedisPrefix:   "bfe:ai:key_affinity",
		SessionAffinityPenaltyEnable: true,
	}
	state := newAIKeyAttemptState()
	client := newMockRedisClient()
	client.Setex("bfe:ai:key_affinity:penalty:cluster:key-a", []byte("429"), 60)

	proxyState := &ProxyState{
		ReqAiKeyAffinityPenaltySkip: new(metrics.Counter),
	}

	_, _, _, ok := chooseAIKeyWithAffinity("cluster", keys, policy, state, client, "session-1", proxyState, nil)
	if ok {
		t.Fatal("expected circuit break (no key selected), but a key was selected")
	}
	if proxyState.ReqAiKeyAffinityPenaltySkip.Get() != 1 {
		t.Errorf("expected penalty skip counter 1, got %d", proxyState.ReqAiKeyAffinityPenaltySkip.Get())
	}
}

// TestBackendUnavailableErrorResponseContract verifies issue #1441 step 3:
// the gateway-side synthesized failures (no cluster, backend
// connect/transport error, ...) now return the unified AiError body
// (BACKEND_UNAVAILABLE / 502 / application/json) instead of a bare empty-body
// 500.
func TestBackendUnavailableErrorResponseContract(t *testing.T) {
	basicReq := &bfe_basic.Request{HttpRequest: &bfe_http.Request{Header: bfe_http.Header{}}}
	basicReq.HttpRequest.Header.Set(bfe_basic.HeaderXRequestId, "be-req-id")
	res := bfe_basic.NewAiError(bfe_basic.CodeBackendUnavailable, bfe_basic.TypeInternalError,
		"upstream backend unavailable for this request").CreateErrorResponse(basicReq)

	if res.StatusCode != 502 {
		t.Fatalf("expected status 502, got %d", res.StatusCode)
	}
	if ct := res.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("expected application/json, got %q", ct)
	}
	// issue #1441 regression guard: other error codes must NOT get a
	// Retry-After header (only the key-exhaustion call site sets it).
	if res.Header.Get("Retry-After") != "" {
		t.Errorf("BACKEND_UNAVAILABLE must not carry Retry-After, got %q", res.Header.Get("Retry-After"))
	}
	// issue #1441 (round 2): the same correlation headers as every other
	// gateway-generated error (proof this is not a 429-only patch).
	if got := res.Header.Get(bfe_basic.HeaderBfeLogId); got == "" || got != basicReq.LogId {
		t.Errorf("expected non-empty %s back-filled into basicReq.LogId, got header %q logid %q",
			bfe_basic.HeaderBfeLogId, got, basicReq.LogId)
	}
	if got := res.Header.Get(bfe_basic.HeaderXRequestId); got != "be-req-id" {
		t.Errorf("expected echoed X-Request-ID %q, got %q", "be-req-id", got)
	}
	body, err := ioutil.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read body failed: %v", err)
	}
	var aiErrBody bfe_basic.AiErrorBody
	if jsonErr := json.Unmarshal(body, &aiErrBody); jsonErr != nil {
		t.Fatalf("body is not a unified AiError JSON: %v, body: %s", jsonErr, body)
	}
	if aiErrBody.Error.Code != bfe_basic.CodeBackendUnavailable {
		t.Errorf("expected error.code %q, got %q", bfe_basic.CodeBackendUnavailable, aiErrBody.Error.Code)
	}
	if aiErrBody.Error.Type != bfe_basic.TypeInternalError {
		t.Errorf("expected error.type %q, got %q", bfe_basic.TypeInternalError, aiErrBody.Error.Type)
	}
	if aiErrBody.Error.Message == "" {
		t.Error("expected non-empty error.message")
	}
}

// TestAIGatewayFailureResponseNoBackend verifies issue #1453: a gateway-side
// failure whose balance layer reported ErrBkNoBackend keeps the
// BK_NO_BACKEND business contract (500) instead of being rewritten into the
// #1441 BACKEND_UNAVAILABLE / 502 contract, so "empty pool" stays
// distinguishable from "backend failure". Every other error code keeps the
// #1441 contract.
func TestAIGatewayFailureResponseNoBackend(t *testing.T) {
	if bfe_basic.CodeNoBackend != bfe_basic.ErrBkNoBackend.Error() {
		t.Fatalf("CodeNoBackend %q must match the balance-layer sentinel %q",
			bfe_basic.CodeNoBackend, bfe_basic.ErrBkNoBackend.Error())
	}

	decode := func(t *testing.T, res *bfe_http.Response) bfe_basic.AiErrorBody {
		t.Helper()
		body, err := ioutil.ReadAll(res.Body)
		if err != nil {
			t.Fatalf("read body failed: %v", err)
		}
		var aiErrBody bfe_basic.AiErrorBody
		if jsonErr := json.Unmarshal(body, &aiErrBody); jsonErr != nil {
			t.Fatalf("body is not a unified AiError JSON: %v, body: %s", jsonErr, body)
		}
		return aiErrBody
	}

	t.Run("no backend", func(t *testing.T) {
		basicReq := &bfe_basic.Request{
			HttpRequest: &bfe_http.Request{Header: bfe_http.Header{}},
			ErrCode:     bfe_basic.ErrBkNoBackend,
		}
		basicReq.HttpRequest.Header.Set(bfe_basic.HeaderXRequestId, "no-backend-req-id")
		res := aiGatewayFailureResponse(basicReq)

		if res.StatusCode != 500 {
			t.Fatalf("expected status 500, got %d", res.StatusCode)
		}
		if got := res.Header.Get(bfe_basic.HeaderBfeGwError); got != "1" {
			t.Errorf("expected gateway-generated marker, got %q", got)
		}
		if got := res.Header.Get(bfe_basic.HeaderXRequestId); got != "no-backend-req-id" {
			t.Errorf("expected echoed X-Request-ID, got %q", got)
		}
		if got := res.Header.Get("Retry-After"); got != "" {
			t.Errorf("BK_NO_BACKEND must not carry Retry-After, got %q", got)
		}
		aiErrBody := decode(t, res)
		if aiErrBody.Error.Code != bfe_basic.CodeNoBackend {
			t.Errorf("expected error.code %q, got %q", bfe_basic.CodeNoBackend, aiErrBody.Error.Code)
		}
		if aiErrBody.Error.Type != bfe_basic.TypeInternalError {
			t.Errorf("expected error.type %q, got %q", bfe_basic.TypeInternalError, aiErrBody.Error.Type)
		}
	})

	t.Run("backend failure keeps unified contract", func(t *testing.T) {
		basicReq := &bfe_basic.Request{
			HttpRequest: &bfe_http.Request{Header: bfe_http.Header{}},
			ErrCode:     bfe_basic.ErrBkConnectBackend,
		}
		res := aiGatewayFailureResponse(basicReq)

		if res.StatusCode != 502 {
			t.Fatalf("expected status 502, got %d", res.StatusCode)
		}
		aiErrBody := decode(t, res)
		if aiErrBody.Error.Code != bfe_basic.CodeBackendUnavailable {
			t.Errorf("expected error.code %q, got %q", bfe_basic.CodeBackendUnavailable, aiErrBody.Error.Code)
		}
	})

	t.Run("no error code keeps unified contract", func(t *testing.T) {
		basicReq := &bfe_basic.Request{HttpRequest: &bfe_http.Request{Header: bfe_http.Header{}}}
		res := aiGatewayFailureResponse(basicReq)

		if res.StatusCode != 502 {
			t.Fatalf("expected status 502, got %d", res.StatusCode)
		}
	})
}

// TestIsAIClientAbort verifies the issue #1441 boundary predicate: only
// client-write/close/reset sentinels keep the legacy bare-500 record; other
// error codes (backend failures, exhaustion) get the unified AiError body.
func TestIsAIClientAbort(t *testing.T) {
	for _, code := range []error{bfe_basic.ErrClientWrite, bfe_basic.ErrClientClose, bfe_basic.ErrClientReset} {
		if !isAIClientAbort(code) {
			t.Errorf("expected %v to be treated as client abort", code)
		}
	}
	for _, code := range []error{nil, bfe_basic.ErrBkNoCluster, bfe_basic.ErrBkConnectBackend, bfe_basic.ErrAiRateLimit, bfe_basic.ErrAiNoAvailableKey} {
		if isAIClientAbort(code) {
			t.Errorf("expected %v NOT to be treated as client abort", code)
		}
	}
}

// TestSanitizeOutboundCredentials verifies issue #1447 at the forwarding
// layer: the outbound request keeps exactly the credential header the adapter
// is about to inject, the inbound request is left untouched (the aliased
// header map is detached instead of mutated, like hopByHopHeaderRemove does),
// and the dropped names are reported for logging.
func TestSanitizeOutboundCredentials(t *testing.T) {
	// Case 1: the outbound header map aliases the inbound one, exactly as
	// after the shallow copy in doSingleAIForward.
	inbound := &bfe_http.Request{Header: bfe_http.Header{}}
	inbound.Header.Set("Authorization", "Bearer client-key")
	inbound.Header.Set("x-api-key", "client-key")
	inbound.Header.Set("Content-Type", "application/json")
	outreq := new(bfe_http.Request)
	*outreq = *inbound

	dropped := sanitizeOutboundCredentials(outreq, "Authorization")
	if want := []string{"X-Api-Key"}; !reflect.DeepEqual(dropped, want) {
		t.Fatalf("expected %v dropped, got %v", want, dropped)
	}
	if got := outreq.Header.Get("x-api-key"); got != "" {
		t.Errorf("expected x-api-key dropped from the outbound request, got %q", got)
	}
	if got := inbound.Header.Get("x-api-key"); got != "client-key" {
		t.Errorf("the inbound client credential must stay intact, got %q", got)
	}
	if got := outreq.Header.Get("Authorization"); got != "Bearer client-key" {
		t.Errorf("expected the keep header to survive, got %q", got)
	}
	if got := outreq.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("expected unrelated headers to survive, got %q", got)
	}

	// Case 2: nothing to drop -> no detachment (no allocation) and nothing
	// reported. The header map must still be the aliased one, which is
	// observable by writing through the outbound map.
	inbound2 := &bfe_http.Request{Header: bfe_http.Header{}}
	inbound2.Header.Set("Authorization", "Bearer client-key")
	outreq2 := new(bfe_http.Request)
	*outreq2 = *inbound2

	if dropped := sanitizeOutboundCredentials(outreq2, "Authorization"); dropped != nil {
		t.Errorf("expected no dropped headers, got %v", dropped)
	}
	if got := outreq2.Header.Get("Authorization"); got != "Bearer client-key" {
		t.Errorf("expected Authorization untouched, got %q", got)
	}
	outreq2.Header.Set("X-Same-Map", "1")
	if got := inbound2.Header.Get("X-Same-Map"); got != "1" {
		t.Error("expected the header map to stay aliased when nothing is dropped")
	}

	// Case 3: the anthropic and gemini adapters drop the other two headers.
	outreq3 := new(bfe_http.Request)
	outreq3.Header = bfe_http.Header{}
	outreq3.Header.Set("Authorization", "Bearer client-key")
	outreq3.Header.Set("x-goog-api-key", "client-key")
	if dropped := sanitizeOutboundCredentials(outreq3, "X-Api-Key"); !reflect.DeepEqual(dropped, []string{"Authorization", "X-Goog-Api-Key"}) {
		t.Errorf("expected [Authorization X-Goog-Api-Key] dropped, got %v", dropped)
	}
	if outreq3.Header.Get("Authorization") != "" || outreq3.Header.Get("x-goog-api-key") != "" {
		t.Errorf("expected both foreign credentials dropped, got %v", outreq3.Header)
	}
}
