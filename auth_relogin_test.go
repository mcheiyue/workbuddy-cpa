package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbauth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestReloginConfirmationRequiresSavedCredentials(t *testing.T) {
	for _, mode := range []string{"saved", "old-file", "read-failed", "manual-disabled", "restricted", "expired", "unknown-state"} {
		t.Run(mode, func(t *testing.T) {
			d := swapDeadCounter(t)
			for range 3 {
				d.note("stable-index")
			}
			oldOps, oldPending := ops, pendingLogins
			ops = &opsTicker{started: true, rescan: make(chan struct{}, 1)}
			pendingLogins = newPendingLogins()
			t.Cleanup(func() { ops, pendingLogins = oldOps, oldPending })
			cred := wbauth.Credential{AccessToken: "new-access", RefreshToken: "new-refresh", UID: "same-uid", Realm: wbauth.RealmCN}
			pendingLogins.remember("login-state", cred, time.Now())
			if !d.isDisabled("stable-index") {
				t.Fatal("poll success must not revive before the host saves")
			}
			if mode == "expired" {
				pendingLogins.remember("login-state", cred, time.Now().Add(-6*time.Minute))
			}
			if mode == "old-file" {
				cred.AccessToken, cred.RefreshToken = "old-access", "old-refresh"
			}
			var fields map[string]any
			if err := json.Unmarshal(cred.AuthData("").StorageJSON, &fields); err != nil {
				t.Fatal(err)
			}
			fields["disabled"] = mode == "manual-disabled" || mode == "restricted"
			fields["priority"], fields["note"], fields["proxy_url"] = 7, "operator-note", "http://proxy.invalid"
			if mode == "restricted" {
				fields["note"] = restrictedAccountReason
			}
			stored, err := json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			var saves int
			svc := &managementService{hostCall: func(method string, _ any) (json.RawMessage, error) {
				switch method {
				case pluginabi.MethodHostAuthList:
					return json.Marshal(map[string]any{"files": []pluginapi.HostAuthFileEntry{{Provider: "workbuddy", ID: "workbuddy-same-uid", Name: "workbuddy-same-uid.json", AuthIndex: "stable-index"}}})
				case pluginabi.MethodHostAuthGet:
					if mode == "read-failed" {
						return nil, fmt.Errorf("read failed")
					}
					return json.Marshal(pluginapi.HostAuthGetResponse{JSON: stored})
				case pluginabi.MethodHostAuthSave:
					saves++
				}
				return nil, errUnexpectedMethod
			}}
			state := "login-state"
			if mode == "unknown-state" {
				state = "other-state"
			}
			body, _ := json.Marshal(map[string]string{"state": state})
			resp, err := svc.loginCompleteHandler(body)
			if err != nil {
				t.Fatal(err)
			}
			wantRecovered := mode == "saved"
			if !d.isDisabled("stable-index") != wantRecovered {
				t.Fatalf("disabled=%t want recovered=%t", d.isDisabled("stable-index"), wantRecovered)
			}
			if wantRecovered && (resp.StatusCode != http.StatusOK || len(ops.rescan) != 1) {
				t.Fatalf("status=%d scans=%d", resp.StatusCode, len(ops.rescan))
			}
			if (mode == "expired" || mode == "unknown-state") && resp.StatusCode != http.StatusConflict {
				t.Fatal("unconfirmed login must report a failed confirmation")
			}
			if saves != 0 {
				t.Fatal("confirmation must not rewrite operator policy or credentials")
			}
			if wantRecovered {
				for range 3 {
					d.note("stable-index")
				}
				if _, err := svc.loginCompleteHandler(body); err != nil || !d.isDisabled("stable-index") {
					t.Fatal("replaying a consumed confirmation must not clear a later failure")
				}
			}
		})
	}
}

func TestAccountLoopReleasesSpawnedMarker(t *testing.T) {
	d := swapDeadCounter(t)
	for range 3 {
		d.note("stable-index")
	}
	ticker := &opsTicker{started: true, now: time.Now, spawned: map[string]bool{"stable-index": true}, stopCh: make(chan struct{}), rescan: make(chan struct{}, 1)}
	close(ticker.stopCh)
	ticker.wg.Add(1)
	ticker.accountLoop(accountInfo{authIndex: "stable-index"})
	ticker.wg.Wait()
	if ticker.spawned["stable-index"] {
		t.Fatal("exited account loop prevents same-index relogin from restarting its tasks")
	}
}

func TestReloginConfirmationRejectsConcurrentOrReplacedState(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("replace=%t", replace), func(t *testing.T) {
			d := swapDeadCounter(t)
			for range 3 {
				d.note("stable-index")
			}
			oldOps, oldPending := ops, pendingLogins
			ops = &opsTicker{started: true, rescan: make(chan struct{}, 2)}
			pendingLogins = newPendingLogins()
			t.Cleanup(func() { ops, pendingLogins = oldOps, oldPending })
			cred := wbauth.Credential{AccessToken: "new-access", UID: "same-uid", Realm: wbauth.RealmCN}
			pendingLogins.remember("login-state", cred, time.Now())
			readStarted, release := make(chan struct{}, 2), make(chan struct{})
			svc := &managementService{hostCall: func(method string, _ any) (json.RawMessage, error) {
				switch method {
				case pluginabi.MethodHostAuthList:
					return json.Marshal(map[string]any{"files": []pluginapi.HostAuthFileEntry{{Provider: "workbuddy", Name: "workbuddy-same-uid.json", AuthIndex: "stable-index"}}})
				case pluginabi.MethodHostAuthGet:
					readStarted <- struct{}{}
					<-release
					return json.Marshal(pluginapi.HostAuthGetResponse{JSON: cred.AuthData("").StorageJSON})
				}
				return nil, errUnexpectedMethod
			}}
			results := make(chan pluginapi.ManagementResponse, 2)
			var workers sync.WaitGroup
			for range 2 {
				workers.Add(1)
				go func() {
					defer workers.Done()
					response, err := svc.loginCompleteHandler([]byte(`{"state":"login-state"}`))
					if err != nil {
						t.Error(err)
					}
					results <- response
				}()
			}
			for range 2 {
				select {
				case <-readStarted:
				case <-time.After(time.Second):
					close(release)
					workers.Wait()
					t.Fatal("confirmation did not reach saved credential read")
				}
			}
			if replace {
				fresh := cred
				fresh.AccessToken = "newer-login-access"
				pendingLogins.remember("newer-state", fresh, time.Now())
			}
			close(release)
			workers.Wait()
			close(results)
			accepted := 0
			for result := range results {
				if result.StatusCode == http.StatusOK {
					accepted++
				} else if result.StatusCode != http.StatusConflict {
					t.Fatalf("unexpected confirmation status %d", result.StatusCode)
				}
			}
			want := 1
			if replace {
				want = 0
			}
			if accepted != want || len(ops.rescan) != want || d.isDisabled("stable-index") != replace {
				t.Fatalf("accepted=%d scans=%d disabled=%t", accepted, len(ops.rescan), d.isDisabled("stable-index"))
			}
		})
	}
}

func TestAccountLoopCanRestartAndReleaseSameIndex(t *testing.T) {
	d := swapDeadCounter(t)
	for range 3 {
		d.note("stable-index")
	}
	ticker := &opsTicker{started: true, now: time.Now, spawned: map[string]bool{"stable-index": true}, stopCh: make(chan struct{}), rescan: make(chan struct{}, 2)}
	close(ticker.stopCh)
	ticker.wg.Add(1)
	ticker.accountLoop(accountInfo{authIndex: "stable-index"})
	ticker.wg.Wait()
	d.recoverLogin("stable-index")
	ticker.stopCh = make(chan struct{})
	ticker.now = time.Now
	ticker.listAccountsFn = func() []accountInfo { return []accountInfo{{authIndex: "stable-index", realm: wbauth.RealmGlobal}} }
	defer ticker.stop()
	for range 3 {
		ticker.spawnTickers()
	}
	ticker.mu.Lock()
	spawned := ticker.spawned["stable-index"]
	ticker.mu.Unlock()
	if !spawned {
		t.Fatal("same index did not restart after confirmation")
	}
	ticker.stop()
	if len(ticker.spawned) != 0 {
		t.Fatal("stopped loop left a spawned marker")
	}
}
