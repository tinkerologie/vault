package crypto

import "testing"

// Keys of both kinds are found wherever they stand; ordinary names are not (#1065).
func TestContainsKey(t *testing.T) {
	for range 20 {
		api, err := GenerateAPIKey()
		if err != nil {
			t.Fatal(err)
		}
		assistant, err := GenerateAssistantKey()
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{api, assistant} {
			if !ContainsKey(key) || !ContainsKey("/api/v1/jobs/"+key+"/history") {
				t.Errorf("a key of %d characters was not found", len(key))
			}
		}
	}
	for _, s := range []string{"", "/api/v1/jobs/7", "/mnt/user/vault_backups/2026", "vault_short"} {
		if ContainsKey(s) {
			t.Errorf("%q is not a key", s)
		}
	}
}
