package main

import (
	"encoding/json"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// globalSchedulerState is the package-level state instance.
// Initialized once; all goroutine access is safe.
var globalSchedulerState = newSchedulerState()

// handleSchedulerMethod dispatches scheduler.pick RPC.
func handleSchedulerMethod(_ string, raw []byte) ([]byte, error) {
	var req pluginapi.SchedulerPickRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return errorEnvelopeStatus("invalid_request", "invalid scheduler pick request", http.StatusBadRequest), nil
	}
	resp := schedulerPick(req)
	return okEnvelope(resp)
}

func schedulerPick(req pluginapi.SchedulerPickRequest) pluginapi.SchedulerPickResponse {
	candidates := ownCandidates(usableCandidates(req.Candidates))
	if len(candidates) == 0 {
		return delegate()
	}

	model := req.Model
	nonCooling := filterCooling(candidates, model)
	if len(nonCooling) == 0 {
		return delegate()
	}

	availableIDs := make([]string, 0, len(nonCooling))
	for _, candidate := range nonCooling {
		availableIDs = append(availableIDs, candidate.ID)
	}
	// The host ranks larger priority numbers higher; rotate only within that tier.
	sort.Slice(nonCooling, func(i, j int) bool {
		if nonCooling[i].Priority != nonCooling[j].Priority {
			return nonCooling[i].Priority > nonCooling[j].Priority
		}
		return nonCooling[i].ID < nonCooling[j].ID
	})
	priority := nonCooling[0].Priority
	candidateIDs := make([]string, 0, len(nonCooling))
	for _, candidate := range nonCooling {
		if candidate.Priority != priority {
			break
		}
		candidateIDs = append(candidateIDs, candidate.ID)
	}
	key, _ := deriveStickyKey(req)
	chosen := globalSchedulerState.selectAuth(priority, key, availableIDs, candidateIDs)
	// 已有会话可能仍绑定在较低优先级，只有实际命中的账号才随最高组续期。
	if !slices.Contains(candidateIDs, chosen) {
		candidateIDs = append(candidateIDs, chosen)
	}
	if globalSchedulerState.markActive(candidateIDs) {
		ops.requestQuotaRefresh()
	}
	return pick(chosen)
}

// usableCandidates filters to non-empty-ID candidates with usable status.
// Status "active", "", or any unknown status is treated as usable (host owns
// status management; we only skip clearly disabled if we can identify one).
// Per host code, the host already filters disabled records before sending.
func usableCandidates(all []pluginapi.SchedulerAuthCandidate) []pluginapi.SchedulerAuthCandidate {
	var out []pluginapi.SchedulerAuthCandidate
	for _, c := range all {
		if strings.TrimSpace(c.ID) == "" {
			continue
		}
		out = append(out, c)
	}
	return out
}

// ownCandidates keeps only candidates whose Provider is this plugin's provider id.
// The host fills Provider for every candidate (lower-cased auth provider), so an
// empty result means the request belongs to another provider and must be delegated.
func ownCandidates(all []pluginapi.SchedulerAuthCandidate) []pluginapi.SchedulerAuthCandidate {
	var out []pluginapi.SchedulerAuthCandidate
	for _, c := range all {
		if c.Provider == pluginID {
			out = append(out, c)
		}
	}
	return out
}

// filterCooling removes candidates currently in cooldown for the model.
func filterCooling(candidates []pluginapi.SchedulerAuthCandidate, model string) []pluginapi.SchedulerAuthCandidate {
	var out []pluginapi.SchedulerAuthCandidate
	for _, c := range candidates {
		if !globalSchedulerState.isCoolingDown(c.ID, model) {
			out = append(out, c)
		}
	}
	return out
}

// deriveStickyKey extracts a sticky key from request headers or metadata.
// Priority: X-Conversation-ID header > x-session-id header > "conversation_id"
// metadata field. Returns ("", false) if no key derivable.
func deriveStickyKey(req pluginapi.SchedulerPickRequest) (string, bool) {
	if value := schedulerHeaderValue(req.Options.Headers, "X-Conversation-ID"); value != "" {
		return "conv:" + value, true
	}
	if value := schedulerHeaderValue(req.Options.Headers, "X-Session-ID"); value != "" {
		return "sess:" + value, true
	}
	if v, ok := req.Options.Metadata["conversation_id"]; ok {
		if s, ok := v.(string); ok && s != "" {
			return "conv:" + s, true
		}
	}
	return "", false
}

func schedulerHeaderValue(headers map[string][]string, name string) string {
	for key, values := range headers {
		if strings.EqualFold(key, name) && len(values) > 0 && values[0] != "" {
			return values[0]
		}
	}
	return ""
}

func delegate() pluginapi.SchedulerPickResponse {
	return pluginapi.SchedulerPickResponse{
		DelegateBuiltin: pluginapi.SchedulerBuiltinRoundRobin,
		Handled:         false,
	}
}

func pick(authID string) pluginapi.SchedulerPickResponse {
	return pluginapi.SchedulerPickResponse{
		AuthID:  authID,
		Handled: true,
	}
}
