package main

import (
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbauth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func installQuotaFixture(t *testing.T, remains ...int64) {
	t.Helper()
	previousCall, previousLedger := hostJSONCall, globalLedger
	globalLedger = newCreditsLedger(ledgerCap)
	index := 0
	hostJSONCall = func(method string, _ any) (json.RawMessage, error) {
		if method != pluginabi.MethodHostHTTPDo {
			return nil, errors.New("unexpected host callback")
		}
		if index == len(remains) {
			return nil, errors.New("quota fixture exhausted")
		}
		remain := remains[index]
		index++
		body, err := json.Marshal(map[string]any{
			"code": 0,
			"msg":  "",
			"data": map[string]any{
				"Response": map[string]any{
					"Data": map[string]any{
						"TotalDosage": 10000,
						"Accounts": []any{map[string]any{
							"CycleCapacitySize":   10000,
							"CycleCapacityRemain": remain,
						}},
					},
				},
			},
		})
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{
			"StatusCode": 200,
			"Headers":    map[string][]string{"Content-Type": {"application/json"}},
			"Body":       body,
		})
	}
	t.Cleanup(func() { hostJSONCall, globalLedger = previousCall, previousLedger })
}

func fetchQuotaSnapshot(t *testing.T, authID string, authIndex ...string) float64 {
	t.Helper()
	index := ""
	if len(authIndex) != 0 {
		index = authIndex[0]
	}
	cred := wbauth.Credential{AccessToken: "test-token", Realm: wbauth.RealmGlobal}
	raw, err := json.Marshal(rpcQuotaFetchRequest{
		QuotaFetchRequest: pluginapi.QuotaFetchRequest{
			Provider:    pluginID,
			AuthID:      authID,
			AuthIndex:   index,
			StorageJSON: cred.AuthData(authID + ".json").StorageJSON,
		},
		HostCallbackID: "quota-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	response, err := handleMethod(pluginabi.MethodQuotaFetch, raw)
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		OK     bool `json:"ok"`
		Result struct {
			Summary []struct {
				Key   string  `json:"key"`
				Value float64 `json:"value"`
			} `json:"summary"`
		} `json:"result"`
	}
	if err := json.Unmarshal(response, &envelope); err != nil {
		t.Fatal(err)
	}
	if !envelope.OK {
		t.Fatalf("quota fetch failed: %s", response)
	}
	for _, metric := range envelope.Result.Summary {
		if metric.Key == "remain" {
			return metric.Value
		}
	}
	t.Fatalf("quota fetch response omitted remaining credits: %s", response)
	return 0
}

func TestQuotaFetchUsesAuthIDForSchedulingAndAuthIndexForLedger(t *testing.T) {
	testState(42)
	defer restoreState()
	installQuotaFixture(t, 321)
	if got := fetchQuotaSnapshot(t, "runtime-auth-id", "stable-auth-index"); got != 321 {
		t.Fatalf("quota=%v, want 321", got)
	}
	globalSchedulerState.mu.RLock()
	byID, hasID := globalSchedulerState.credits["runtime-auth-id"]
	byIndex, hasIndex := globalSchedulerState.credits["stable-auth-index"]
	globalSchedulerState.mu.RUnlock()
	if !hasID || byID.credits != 321 || hasIndex {
		t.Fatalf("scheduler snapshots by auth ID=%+v/%v auth index=%+v/%v", byID, hasID, byIndex, hasIndex)
	}
	entries := globalLedger.snapshotByAuth("stable-auth-index")
	if len(entries) != 1 || entries[0].Balance != 321 {
		t.Fatalf("ledger entries=%+v, want display index stable-auth-index", entries)
	}
}

func TestQuotaFetchWithoutIdentifiersDoesNotCreateAnonymousBalance(t *testing.T) {
	testState(42)
	defer restoreState()
	installQuotaFixture(t, 321)
	if got := fetchQuotaSnapshot(t, ""); got != 321 || len(globalSchedulerState.credits) != 0 || len(globalLedger.snapshot()) != 0 {
		t.Fatalf("anonymous quota: got=%v snapshots=%v ledger=%v", got, globalSchedulerState.credits, globalLedger.snapshot())
	}
}

func TestSchedulerPick_RoundRobinAfterPartialQuotaSnapshot(t *testing.T) {
	testState(42)
	defer restoreState()
	installQuotaFixture(t, 1)
	if remain := fetchQuotaSnapshot(t, "auth-low"); remain != 1 {
		t.Fatalf("quota remaining=%v, want 1", remain)
	}

	candidates := []pluginapi.SchedulerAuthCandidate{
		{ID: "auth-low", Provider: pluginID, Priority: 0},
		{ID: "auth-mid", Provider: pluginID, Priority: 0},
		{ID: "auth-high", Provider: pluginID, Priority: 0},
	}
	counts := map[string]int{}
	for i := range 9 {
		resp := schedulerPick(pluginapi.SchedulerPickRequest{
			Model: "gpt-5",
			Options: pluginapi.SchedulerOptions{Headers: map[string][]string{
				"X-Conversation-ID": {"new-session-" + strconv.Itoa(i)},
			}},
			Candidates: candidates,
		})
		if !resp.Handled {
			t.Fatalf("session %d: expected handled, got %+v", i, resp)
		}
		counts[resp.AuthID]++
	}
	for _, authID := range []string{"auth-low", "auth-mid", "auth-high"} {
		if counts[authID] != 3 {
			t.Fatalf("new sessions are not evenly distributed after a single low-balance snapshot: counts=%v", counts)
		}
	}
}

func TestSchedulerPick_SmoothWeightedRotationWithFreshSnapshots(t *testing.T) {
	testState(42)
	defer restoreState()
	installQuotaFixture(t, 1, 3)
	if remain := fetchQuotaSnapshot(t, "auth-low"); remain != 1 {
		t.Fatalf("auth-low remaining=%v, want 1", remain)
	}
	if remain := fetchQuotaSnapshot(t, "auth-high"); remain != 3 {
		t.Fatalf("auth-high remaining=%v, want 3", remain)
	}
	candidates := []pluginapi.SchedulerAuthCandidate{
		{ID: "auth-low", Provider: pluginID, Priority: 0},
		{ID: "auth-high", Provider: pluginID, Priority: 0},
	}
	counts := map[string]int{}
	for i := range 42 {
		resp := schedulerPick(pluginapi.SchedulerPickRequest{
			Model: "gpt-5",
			Options: pluginapi.SchedulerOptions{Headers: map[string][]string{
				"X-Conversation-ID": {"weighted-session-" + strconv.Itoa(i)},
			}},
			Candidates: candidates,
		})
		if !resp.Handled {
			t.Fatalf("session %d: expected handled, got %+v", i, resp)
		}
		counts[resp.AuthID]++
	}
	if counts["auth-low"] != 11 || counts["auth-high"] != 31 {
		t.Fatalf("42 picks with remaining-credit weights 1:3 yielded %v, want low=11 high=31", counts)
	}
}

func TestSchedulerPick_WeightedRotationKeepsCandidateGroupsIndependent(t *testing.T) {
	testState(42)
	defer restoreState()
	installQuotaFixture(t, 1, 3, 1, 3)
	for _, authID := range []string{"auth-a-low", "auth-a-high", "auth-b-low", "auth-b-high"} {
		fetchQuotaSnapshot(t, authID)
	}
	groups := [][]pluginapi.SchedulerAuthCandidate{
		{
			{ID: "auth-a-low", Provider: pluginID, Priority: 0},
			{ID: "auth-a-high", Provider: pluginID, Priority: 0},
		},
		{
			{ID: "auth-b-low", Provider: pluginID, Priority: 0},
			{ID: "auth-b-high", Provider: pluginID, Priority: 0},
		},
	}
	counts := []map[string]int{{}, {}}
	for i := range 42 {
		for group, candidates := range groups {
			resp := schedulerPick(pluginapi.SchedulerPickRequest{Model: "gpt-5", Candidates: candidates})
			if !resp.Handled {
				t.Fatalf("group %d pick %d: expected handled, got %+v", group, i, resp)
			}
			counts[group][resp.AuthID]++
		}
	}
	for group, prefix := range []string{"auth-a", "auth-b"} {
		if counts[group][prefix+"-low"] != 11 || counts[group][prefix+"-high"] != 31 {
			t.Fatalf("group %d weighted distribution=%v, want low=11 high=31", group, counts[group])
		}
	}
}

func TestSchedulerPick_RefreshResetsWeightedRotation(t *testing.T) {
	testState(42)
	defer restoreState()
	installQuotaFixture(t, 1, 3, 3, 1)
	fetchQuotaSnapshot(t, "auth-low")
	fetchQuotaSnapshot(t, "auth-high")
	candidates := []pluginapi.SchedulerAuthCandidate{
		{ID: "auth-low", Provider: pluginID, Priority: 0},
		{ID: "auth-high", Provider: pluginID, Priority: 0},
	}
	for i := range 2 {
		resp := schedulerPick(pluginapi.SchedulerPickRequest{Model: "gpt-5", Candidates: candidates})
		if !resp.Handled {
			t.Fatalf("initial pick %d: expected handled, got %+v", i, resp)
		}
	}
	fetchQuotaSnapshot(t, "auth-low")
	fetchQuotaSnapshot(t, "auth-high")
	resp := schedulerPick(pluginapi.SchedulerPickRequest{Model: "gpt-5", Candidates: candidates})
	if !resp.Handled || resp.AuthID != "auth-low" {
		t.Fatalf("first pick after reversing quota weights=%+v, want fresh weighted state to pick auth-low", resp)
	}
}

func TestSchedulerPick_RoundRobinAfterExpiredQuotaSnapshots(t *testing.T) {
	state := testState(42)
	defer restoreState()
	now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	state.now = func() time.Time { return now }
	installQuotaFixture(t, 1, 3)
	fetchQuotaSnapshot(t, "auth-low")
	fetchQuotaSnapshot(t, "auth-high")
	state.now = func() time.Time { return now.Add(31 * time.Minute) }
	candidates := []pluginapi.SchedulerAuthCandidate{
		{ID: "auth-low", Provider: pluginID, Priority: 0},
		{ID: "auth-high", Provider: pluginID, Priority: 0},
	}
	counts := map[string]int{}
	for i := range 42 {
		resp := schedulerPick(pluginapi.SchedulerPickRequest{
			Model: "gpt-5",
			Options: pluginapi.SchedulerOptions{Headers: map[string][]string{
				"X-Conversation-ID": {"expired-session-" + strconv.Itoa(i)},
			}},
			Candidates: candidates,
		})
		if !resp.Handled {
			t.Fatalf("session %d: expected handled, got %+v", i, resp)
		}
		counts[resp.AuthID]++
	}
	if counts["auth-low"] != 21 || counts["auth-high"] != 21 {
		t.Fatalf("42 picks with expired snapshots yielded %v, want equal distribution", counts)
	}
}

func TestSchedulerSnapshotRemainsWeightedBeforeThirtyMinutes(t *testing.T) {
	state := testState(42)
	defer restoreState()
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	state.now = func() time.Time { return now }
	state.setCredits("low", 1)
	state.setCredits("high", 9)
	candidates := []string{"low", "high"}
	now = now.Add(29 * time.Minute)
	if got := state.selectAuth(0, "", candidates, candidates); got != "high" {
		t.Fatalf("29-minute snapshot selected %q, want weighted candidate high", got)
	}
	now = now.Add(time.Minute)
	for range 4 {
		if first, second := state.selectAuth(0, "", candidates, candidates), state.selectAuth(0, "", candidates, candidates); first != "low" || second != "high" {
			t.Fatalf("30-minute snapshot selected %q/%q, want uniform fallback low/high", first, second)
		}
	}
}
