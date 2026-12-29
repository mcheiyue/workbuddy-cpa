package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbauth"
	"github.com/mcheiyue/workbuddy-cpa/internal/wbexecutor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestRefreshExecutorCredentialUsesSharedPhysicalWriteback(t *testing.T) {
	oldCall := hostJSONCall
	oldMutex := authRefreshMutex
	t.Cleanup(func() { hostJSONCall, authRefreshMutex = oldCall, oldMutex })
	authRefreshMutex = wbauth.NewRefreshMutex()
	storedCred := wbauth.Credential{AccessToken: "old-at", RefreshToken: "old-rt", UID: "u401", Realm: wbauth.RealmCN}
	stored := storedCred.AuthData("u401.json").StorageJSON
	stored, err := mergeForeignAuthMetadata([]byte(`{"priority":7}`), stored)
	if err != nil {
		t.Fatal(err)
	}
	var refreshCalls, saveCalls atomic.Int32
	hostJSONCall = func(method string, payload any) (json.RawMessage, error) {
		switch method {
		case pluginabi.MethodHostAuthList:
			return json.Marshal(map[string]any{"files": []pluginapi.HostAuthFileEntry{{ID: "auth-u401", Provider: "workbuddy", AuthIndex: "idx-401", Name: "u401.json"}}})
		case pluginabi.MethodHostAuthGet:
			return json.Marshal(pluginapi.HostAuthGetResponse{Name: "u401.json", JSON: stored})
		case pluginabi.MethodHostHTTPDo:
			refreshCalls.Add(1)
			return json.Marshal(hostHTTPResponse{StatusCode: http.StatusOK, Body: []byte(`{"code":0,"data":{"accessToken":"new-at","refreshToken":"new-rt","expiresIn":3600}}`)})
		case pluginabi.MethodHostAuthSave:
			saveCalls.Add(1)
			write, ok := payload.(pluginapi.HostAuthSaveRequest)
			if !ok || write.Name != "u401.json" {
				return nil, fmt.Errorf("unexpected auth save target")
			}
			stored = append(json.RawMessage(nil), write.JSON...)
			return json.Marshal(struct{}{})
		default:
			t.Fatalf("unexpected host method %s", method)
			return nil, nil
		}
	}

	refresh := refreshExecutorCredential("cb-401")
	requested := wbexecutor.Credential{AccessToken: "old-at", RefreshToken: "old-rt", UID: "u401", Realm: wbauth.RealmCN}
	var wg sync.WaitGroup
	results := make([]wbexecutor.Credential, 2)
	errs := make([]error, 2)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = refresh(context.Background(), "auth-u401", requested)
		}(i)
	}
	wg.Wait()
	for i := range results {
		if errs[i] != nil || results[i].AccessToken != "new-at" || results[i].RefreshToken != "new-rt" {
			t.Fatalf("caller %d did not receive refreshed credentials: %v", i, errs[i])
		}
	}
	late, err := refresh(context.Background(), "auth-u401", requested)
	if err != nil || late.AccessToken != "new-at" || late.RefreshToken != "new-rt" {
		t.Fatalf("late caller did not reuse persisted credentials: %v", err)
	}
	var saved struct {
		Priority int `json:"priority"`
	}
	if err := json.Unmarshal(stored, &saved); err != nil || saved.Priority != 7 {
		t.Fatalf("auth save did not preserve priority: %v", err)
	}
	if refreshCalls.Load() != 1 || saveCalls.Load() != 1 {
		t.Fatalf("HTTP refresh=%d auth saves=%d, want 1/1", refreshCalls.Load(), saveCalls.Load())
	}
}
