package main

import (
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestSchedulerPick_StickyRemainsWhenHigherPriorityAccountAppears(t *testing.T) {
	state := testState(42)
	defer restoreState()
	now := time.Now()
	state.now = func() time.Time { return now }
	request := pluginapi.SchedulerPickRequest{
		Model:   "gpt-5",
		Options: pluginapi.SchedulerOptions{Headers: map[string][]string{"X-Conversation-ID": {"existing-session"}}},
		Candidates: []pluginapi.SchedulerAuthCandidate{
			{ID: "auth-low", Provider: pluginID, Priority: 0},
		},
	}
	first := schedulerPick(request)
	if !first.Handled || first.AuthID != "auth-low" {
		t.Fatalf("first pick=%+v, want auth-low", first)
	}
	request.Candidates = append(request.Candidates, pluginapi.SchedulerAuthCandidate{
		ID: "auth-high", Provider: pluginID, Priority: 10,
	})
	now = now.Add(20 * time.Minute)
	second := schedulerPick(request)
	if !second.Handled || second.AuthID != "auth-low" {
		t.Fatalf("existing session moved when higher-priority account appeared: got %+v, want auth-low", second)
	}
	now = now.Add(11 * time.Minute)
	if due, _ := state.dueActiveCreditsRefresh(); len(due) != 2 || !due["auth-high"] || !due["auth-low"] {
		t.Fatalf("active quota group=%v, want top tier plus the active sticky account", due)
	}
}

func TestSchedulerPick_StickySurvivesCanonicalHeaderCasing(t *testing.T) {
	cases := []struct {
		name         string
		initialKey   string
		canonicalKey string
	}{
		{"conversation id", "X-Conversation-ID", "X-Conversation-Id"},
		{"session id", "x-session-id", "X-Session-Id"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testState(42)
			defer restoreState()

			first := schedulerPick(pluginapi.SchedulerPickRequest{
				Model: "gpt-5",
				Options: pluginapi.SchedulerOptions{Headers: map[string][]string{
					tc.initialKey: {"same-session"},
				}},
				Candidates: []pluginapi.SchedulerAuthCandidate{
					{ID: "auth-2", Provider: pluginID, Priority: 10},
				},
			})
			if !first.Handled || first.AuthID != "auth-2" {
				t.Fatalf("first pick=%+v, want auth-2", first)
			}

			second := schedulerPick(pluginapi.SchedulerPickRequest{
				Model: "gpt-5",
				Options: pluginapi.SchedulerOptions{Headers: map[string][]string{
					tc.canonicalKey: {"same-session"},
				}},
				Candidates: []pluginapi.SchedulerAuthCandidate{
					{ID: "auth-1", Provider: pluginID, Priority: 10},
					{ID: "auth-2", Provider: pluginID, Priority: 10},
				},
			})
			if !second.Handled || second.AuthID != "auth-2" {
				t.Fatalf("same session moved accounts after header casing changed: got %+v, want auth-2", second)
			}
		})
	}
}
