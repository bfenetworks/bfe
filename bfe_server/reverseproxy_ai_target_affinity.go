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

// target affinity: session-level binding from (rule, session) to one route
// target, replacing per-request weighted random selection for multi-target
// rules so that a conversation keeps hitting the same (cluster, model) and
// the upstream prefix cache stays warm. See
// docs/zh_cn/sys_design/ai_route_target_affinity.md.

package bfe_server

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/bfenetworks/bfe/bfe_basic"
	"github.com/bfenetworks/bfe/bfe_util/redis_client"
	"github.com/bfenetworks/go-lib/log"
)

const (
	// aiTargetAffinityRedisPrefix namespaces all state of this feature;
	// isolated from SC10 key affinity (bfe:ai:key_affinity).
	aiTargetAffinityRedisPrefix = "bfe:ai:target_affinity"

	// Penalty TTLs mirror the SC10 key-affinity defaults: a 429 cools down
	// fast, everything else (auth failures, 5xx, transport errors) sits out
	// longer. Configuration of these TTLs is a phase-2 option.
	aiTargetAffinityPenaltyTTL429   = 60
	aiTargetAffinityPenaltyTTLOther = 300
)

// aiTargetAffinitySetNXScript binds a session to a target only when no
// binding exists yet (first writer wins), with a TTL. redis_client.Client
// has no SetNX, so the SET NX EX pair runs as a Lua script returning 1 when
// the binding was written and 0 when a racing request got there first.
const aiTargetAffinitySetNXScript = `
if redis.call("SET", KEYS[1], ARGV[1], "NX", "EX", tonumber(ARGV[2])) then
	return 1
end
return 0`

// aiTargetAffinityBindingKey builds the Redis key for one session binding.
// The session id is caller-chosen and may collide across tenants, so the
// key mixes in the request owner identity (ClientKeyId); everything is
// hashed, keeping the key bounded and free of caller-controlled text.
func aiTargetAffinityBindingKey(ruleName, ownerIdentity, sessionID string) string {
	h := sha256.New()
	for _, part := range []string{ruleName, ownerIdentity, sessionID} {
		_, _ = h.Write([]byte(part))
		_, _ = h.Write([]byte{0})
	}
	return aiTargetAffinityRedisPrefix + ":" + hex.EncodeToString(h.Sum(nil))
}

// aiTargetAffinityPenaltyKey returns the Redis key marking a target as
// penalized. Penalties are shared across sessions of a rule.
func aiTargetAffinityPenaltyKey(targetIdentity string) string {
	return aiTargetAffinityRedisPrefix + ":penalty:" + targetIdentity
}

// aiTargetIdentity spells a target as a binding value / penalty subject.
// ClusterName never contains '|' (charset [a-zA-Z0-9_.-]), so the first one
// separates cluster from model.
func aiTargetIdentity(t bfe_basic.AiRouteTarget) string {
	return t.ClusterName + "|" + t.Model
}

func parseAiTargetIdentity(s string) (bfe_basic.AiRouteTarget, bool) {
	clusterName, model, found := strings.Cut(s, "|")
	if !found || clusterName == "" {
		return bfe_basic.AiRouteTarget{}, false
	}
	return bfe_basic.AiRouteTarget{ClusterName: clusterName, Model: model}, true
}

func findAiTargetByIdentity(targets []bfe_basic.AiRouteTarget, identity string) (bfe_basic.AiRouteTarget, bool) {
	t, ok := parseAiTargetIdentity(identity)
	if !ok {
		return bfe_basic.AiRouteTarget{}, false
	}
	for _, candidate := range targets {
		if candidate.ClusterName == t.ClusterName && candidate.Model == t.Model {
			return candidate, true
		}
	}
	return bfe_basic.AiRouteTarget{}, false
}

// aiTargetSessionID extracts the session identifier for target affinity per
// the global configuration, falling back once per SessionKeyFallback. An
// empty result means the request proceeds with plain weighted random.
func aiTargetSessionID(basicReq *bfe_basic.Request, cfg *bfe_basic.AiTargetAffinity) string {
	if id := aiTargetSessionIDByType(basicReq, cfg.SessionKeyType, cfg.SessionKeyHeader); id != "" {
		return id
	}
	switch cfg.SessionKeyFallback {
	case bfe_basic.AiTargetAffinityFallbackAPIKey:
		return aiTargetSessionIDByType(basicReq, bfe_basic.AiTargetAffinityKeyAPIKey, "")
	case bfe_basic.AiTargetAffinityFallbackIP:
		return aiTargetSessionIDByType(basicReq, bfe_basic.AiTargetAffinityKeyIP, "")
	}
	return ""
}

func aiTargetSessionIDByType(basicReq *bfe_basic.Request, keyType, headerName string) string {
	switch keyType {
	case bfe_basic.AiTargetAffinityKeyHeader:
		if headerName == "" || basicReq.HttpRequest == nil {
			return ""
		}
		return strings.TrimSpace(basicReq.HttpRequest.Header.Get(headerName))
	case bfe_basic.AiTargetAffinityKeyAPIKey:
		return clientKeySessionID(basicReq)
	case bfe_basic.AiTargetAffinityKeyIP:
		if basicReq.RemoteAddr == nil {
			return ""
		}
		return basicReq.RemoteAddr.IP.String()
	}
	return ""
}

func isTargetPenalized(identity string, client redis_client.Client) (bool, error) {
	val, err := client.Get(aiTargetAffinityPenaltyKey(identity))
	if err != nil {
		if redis_client.IsKeyNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return val != nil, nil
}

// filterPenalizedTargets returns the positive-weight targets whose identity
// is not under penalty. Penalty GETs run only on the binding-miss path, so
// the steady-state hit path costs a single GET. On a Redis error a target
// is treated as not penalized (fail-open).
func filterPenalizedTargets(targets []bfe_basic.AiRouteTarget, client redis_client.Client, proxyState *ProxyState) []bfe_basic.AiRouteTarget {
	var out []bfe_basic.AiRouteTarget
	for _, t := range targets {
		if t.Weight <= 0 {
			continue
		}
		penalized, err := isTargetPenalized(aiTargetIdentity(t), client)
		if err != nil {
			proxyState.ReqAiTargetAffinityRedisErr.Inc(1)
		}
		if !penalized {
			out = append(out, t)
		}
	}
	return out
}

func positiveWeightTargets(targets []bfe_basic.AiRouteTarget) []bfe_basic.AiRouteTarget {
	var out []bfe_basic.AiRouteTarget
	for _, t := range targets {
		if t.Weight > 0 {
			out = append(out, t)
		}
	}
	return out
}

// aiTargetAffinitySession records what the selector settled on for one
// request, so the post-loop settle step can drop the right binding.
type aiTargetAffinitySession struct {
	bindingKey string
	boundTo    string // identity the request followed ("" on a fresh bind)
	selected   bfe_basic.AiRouteTarget
}

// selectTargetWithAffinity picks the primary target for a request under
// global target affinity: follow the session binding when one exists and
// still names a usable target; otherwise weighted-randomly select from the
// non-penalized candidates and bind first-writer-wins.
//
// Fail-open: any Redis error degrades to plain weighted random without
// breaking the request; the returned session is nil in that case so the
// settle step stays a no-op.
func selectTargetWithAffinity(
	basicReq *bfe_basic.Request,
	ruleName string,
	targets []bfe_basic.AiRouteTarget,
	cfg *bfe_basic.AiTargetAffinity,
	sessionID string,
	client redis_client.Client,
	proxyState *ProxyState,
) (bfe_basic.AiRouteTarget, *aiTargetAffinitySession) {
	sess := &aiTargetAffinitySession{
		bindingKey: aiTargetAffinityBindingKey(ruleName, clientKeySessionID(basicReq), sessionID),
	}

	b, found, err := redisGetOrMiss(client, sess.bindingKey)
	if err != nil {
		proxyState.ReqAiTargetAffinityRedisErr.Inc(1)
		log.Logger.Warn("aiTargetAffinity: get binding error[%v], fallback to random", err)
		return SelectTarget(targets), nil
	}
	if found {
		identity := string(b)
		if t, ok := findAiTargetByIdentity(targets, identity); ok && t.Weight > 0 {
			sess.boundTo = identity
			sess.selected = t
			if err := client.Expire(sess.bindingKey, cfg.BindingTTLSeconds); err != nil {
				proxyState.ReqAiTargetAffinityRedisErr.Inc(1)
			}
			proxyState.ReqAiTargetAffinityBindHit.Inc(1)
			return t, sess
		}
		// Stale binding: target left the rule or its weight dropped to 0.
		// Drop it so the session rebinds on this request instead of drifting
		// until expiry.
		if err := client.Delete(sess.bindingKey); err != nil {
			proxyState.ReqAiTargetAffinityRedisErr.Inc(1)
		}
	}

	// Binding miss (or stale binding dropped): select and bind.
	candidates := filterPenalizedTargets(targets, client, proxyState)
	if len(candidates) == 0 {
		// All usable targets penalized (circuit saturated): ignore penalties
		// rather than leaving nothing to route to.
		candidates = positiveWeightTargets(targets)
	}
	if len(candidates) == 0 {
		return SelectTarget(targets), nil
	}
	selected := SelectTarget(candidates)
	proxyState.ReqAiTargetAffinityBindMiss.Inc(1)

	script := client.NewScript(aiTargetAffinitySetNXScript)
	res, err := script.Run(sess.bindingKey, aiTargetIdentity(selected), cfg.BindingTTLSeconds)
	if err != nil {
		proxyState.ReqAiTargetAffinityRedisErr.Inc(1)
		sess.selected = selected
		return selected, sess
	}
	if v, _ := res.(int64); v == 1 {
		sess.selected = selected
		return selected, sess
	}

	// Lost the first-writer race: follow the binding the winner wrote.
	b2, found2, err2 := redisGetOrMiss(client, sess.bindingKey)
	if err2 != nil {
		proxyState.ReqAiTargetAffinityRedisErr.Inc(1)
		sess.selected = selected
		return selected, sess
	}
	if found2 {
		if t, ok := findAiTargetByIdentity(targets, string(b2)); ok && t.Weight > 0 {
			sess.boundTo = string(b2)
			sess.selected = t
			if err := client.Expire(sess.bindingKey, cfg.BindingTTLSeconds); err != nil {
				proxyState.ReqAiTargetAffinityRedisErr.Inc(1)
			}
			return t, sess
		}
	}
	sess.selected = selected
	return selected, sess
}

// settleTargetAffinity runs once after the fallback loop. It keeps the
// binding when the affinity-selected attempt served the request, and on
// client abort (an abort says nothing about the target). When the settled
// target is not the affinity-selected one, the target failed this session:
// drop the binding and, unless FailoverReselect says otherwise, penalize
// the target with a TTL bucket derived from the primary attempt's status.
func settleTargetAffinity(
	sess *aiTargetAffinitySession,
	cfg *bfe_basic.AiTargetAffinity,
	servedOnAffinityTarget bool,
	clientAbort bool,
	primaryStatus int,
	client redis_client.Client,
	proxyState *ProxyState,
) {
	if sess == nil || clientAbort {
		return
	}
	if servedOnAffinityTarget {
		return
	}
	if !cfg.FailoverReselect {
		return
	}
	if err := client.Delete(sess.bindingKey); err != nil {
		proxyState.ReqAiTargetAffinityRedisErr.Inc(1)
	}
	proxyState.ReqAiTargetAffinityUnbind.Inc(1)
	reason, ttl := targetAffinityPenaltyForStatus(primaryStatus)
	if err := client.Setex(aiTargetAffinityPenaltyKey(aiTargetIdentity(sess.selected)), []byte(reason), ttl); err != nil {
		proxyState.ReqAiTargetAffinityRedisErr.Inc(1)
	}
	if reason == "429" {
		proxyState.ReqAiTargetAffinityPenalty429.Inc(1)
	} else {
		proxyState.ReqAiTargetAffinityPenaltyOther.Inc(1)
	}
	log.Logger.Info("aiTargetAffinity: unbind session[%s] from target[%s] reason[%s]",
		sess.bindingKey, aiTargetIdentity(sess.selected), reason)
}

func targetAffinityPenaltyForStatus(status int) (reason string, ttl int) {
	if status == 429 {
		return "429", aiTargetAffinityPenaltyTTL429
	}
	return fmt.Sprintf("%d", status), aiTargetAffinityPenaltyTTLOther
}

// selectAiTarget decides the primary target for one request: plain weighted
// random unless global target affinity applies (enabled config, multi-target
// rule, session id present, and the AIKeyAffinity Redis available). The
// returned session state drives the post-loop settle; it is nil whenever
// affinity did not engage, keeping the settle a no-op.
func (p *ReverseProxy) selectAiTarget(srv *BfeServer, basicReq *bfe_basic.Request,
	aiResult *bfe_basic.AiRouteResult) (bfe_basic.AiRouteTarget, *aiTargetAffinitySession) {

	ta := aiResult.TargetAffinity
	if ta == nil || !ta.Enabled || len(aiResult.Targets) < 2 || srv.AIKeyAffinityRedis == nil {
		return SelectTarget(aiResult.Targets), nil
	}
	sessionID := aiTargetSessionID(basicReq, ta)
	if sessionID == "" {
		p.proxyState.ReqAiTargetAffinitySessionMiss.Inc(1)
		return SelectTarget(aiResult.Targets), nil
	}
	return selectTargetWithAffinity(basicReq, aiResult.RuleName, aiResult.Targets, ta, sessionID,
		srv.AIKeyAffinityRedis, p.proxyState)
}
