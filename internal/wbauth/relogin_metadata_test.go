package wbauth

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestAuthDataOwnsReloginCredentialFields(t *testing.T) {
	for _, optional := range []bool{false, true} {
		cred := Credential{AccessToken: "new-access", UID: "same-uid", Realm: RealmGlobal, Domain: "www.workbuddy.ai"}
		if optional {
			cred.RefreshToken, cred.DeviceToken = "new-refresh", "new-device"
			cred.ExpiresAt, cred.EnterpriseID, cred.Nickname = 2200000000, "new-enterprise", "new-name"
		}
		data := cred.AuthData("")
		var storage, metadata map[string]json.RawMessage
		if err := json.Unmarshal(data.StorageJSON, &storage); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(data.Metadata)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &metadata); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"auth", "account"} {
			var got, want any
			if err := json.Unmarshal(metadata[key], &got); err != nil {
				t.Errorf("optional=%t: fresh metadata must own %s: %v", optional, key, err)
				continue
			}
			if err := json.Unmarshal(storage[key], &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("optional=%t: %s differs between metadata and storage", optional, key)
			}
		}
		if got, present := data.Metadata["device_token"]; !present || got != cred.DeviceToken {
			t.Errorf("optional=%t: device_token must explicitly replace the previous login value", optional)
		}
	}
}
