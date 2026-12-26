package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
)

const (
	current1068 = "hunter-orchid-42"
	next1068    = "walnut-harbour-77"
)

type encryptionFixture1068 struct {
	database *db.DB
	srv      *Server
	key      string
}

func newEncryptionFixture1068(t *testing.T) encryptionFixture1068 {
	t.Helper()
	database := testDB(t)
	key := setTestAPIKey(t, database)
	return encryptionFixture1068{database, NewServer(database, ServerConfig{Addr: ":0", ServerKey: make([]byte, crypto.ServerKeySize)}), key}
}

// set posts a passphrase change from a remote API client, or from the Vault host.
func (f encryptionFixture1068) set(t *testing.T, remote bool, body map[string]string) (int, string) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/settings/encryption", strings.NewReader(string(raw)))
	if remote {
		req.RemoteAddr, req.Host = remotePeer, lanHost
		req.Header.Set("X-API-Key", f.key)
	} else {
		asLocal(req)
	}
	w := serve(f.srv, req)
	for _, secret := range body {
		if secret != "" && strings.Contains(w.Body.String(), secret) {
			t.Errorf("the response repeats a passphrase: %s", w.Body)
		}
	}
	var resp struct{ Code string }
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return w.Code, resp.Code
}

func (f encryptionFixture1068) stored(t *testing.T) [3]string {
	t.Helper()
	var out [3]string
	for i, k := range []string{"encryption_passphrase_hash", "encryption_passphrase_sealed", "encryption_passphrase"} {
		v, err := f.database.GetSetting(k, "")
		if err != nil {
			t.Fatal(err)
		}
		out[i] = v
	}
	return out
}

// Issue #1068: an API key can't read the Backup Passphrase, so it isn't enough
// to remove or replace it either.
func TestRemoteClientNeedsCurrentPassphrase(t *testing.T) {
	for name, passphrase := range map[string]string{"remove": "", "replace": next1068} {
		t.Run(name, func(t *testing.T) {
			f := newEncryptionFixture1068(t)
			if code, _ := f.set(t, true, map[string]string{"passphrase": current1068}); code != http.StatusOK {
				t.Fatalf("a remote client setting the first passphrase = %d, want 200", code)
			}
			before := f.stored(t)
			if before[0] == "" || before[1] == "" {
				t.Fatal("the first passphrase was not stored")
			}

			for _, tc := range []struct{ current, code string }{
				{"", "current_passphrase_required"},
				{"not-the-current-one", "current_passphrase_wrong"},
			} {
				status, code := f.set(t, true, map[string]string{"passphrase": passphrase, "current_passphrase": tc.current})
				if status != http.StatusForbidden || code != tc.code {
					t.Errorf("current %q = %d %q, want 403 %q", tc.current, status, code, tc.code)
				}
				if f.stored(t) != before {
					t.Fatalf("current %q: a refused change altered the stored passphrase", tc.current)
				}
			}

			if status, _ := f.set(t, true, map[string]string{"passphrase": passphrase, "current_passphrase": current1068}); status != http.StatusOK {
				t.Errorf("with the current passphrase = %d, want 200", status)
			}
			if f.stored(t) == before {
				t.Error("the accepted change was not stored")
			}
		})
	}
}

// Overlapping requests that each try to set the first passphrase: one wins, and
// the others can't replace it. Hashing takes long enough that without the lock
// they would all pass the check before the first one is stored.
func TestOverlappingFirstPassphrases(t *testing.T) {
	f := newEncryptionFixture1068(t)
	passphrases := []string{current1068, next1068, "copper-lantern-18", "velvet-quarry-63"}
	status, code := make([]int, len(passphrases)), make([]string, len(passphrases))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, p := range passphrases {
		wg.Go(func() {
			<-start
			status[i], code[i] = f.set(t, true, map[string]string{"passphrase": p})
		})
	}
	close(start)
	wg.Wait()

	accepted := 0
	for i, p := range passphrases {
		if status[i] == http.StatusOK {
			accepted++
			if err := crypto.VerifyPassphrase(p, f.stored(t)[0]); err != nil {
				t.Errorf("the accepted passphrase %d is not the stored one", i)
			}
		} else if status[i] != http.StatusForbidden || code[i] != "current_passphrase_required" {
			t.Errorf("request %d = %d %q, want 200 or 403 current_passphrase_required", i, status[i], code[i])
		}
	}
	if accepted != 1 {
		t.Errorf("%d first passphrases were accepted, want 1", accepted)
	}
}

func TestVaultHostNeedsNoCurrentPassphrase(t *testing.T) {
	f := newEncryptionFixture1068(t)
	for _, passphrase := range []string{current1068, next1068, ""} {
		if status, _ := f.set(t, false, map[string]string{"passphrase": passphrase}); status != http.StatusOK {
			t.Errorf("from the Vault host = %d, want 200", status)
		}
	}
	if got := f.stored(t); got != [3]string{} {
		t.Error("removing the passphrase left part of it stored")
	}
}

// A request that a proxy on the host passed on is its sender's, not the host's.
func TestRelayedClientNeedsCurrentPassphrase(t *testing.T) {
	f := newEncryptionFixture1068(t)
	f.set(t, false, map[string]string{"passphrase": current1068})
	req := asLocal(httptest.NewRequest(http.MethodPost, "/api/v1/settings/encryption", strings.NewReader(`{"passphrase":""}`)))
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	req.Header.Set("X-API-Key", f.key)
	if w := serve(f.srv, req); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "current_passphrase_required") {
		t.Errorf("a relayed request = %d %s, want 403", w.Code, w.Body)
	}
}

// Databases from before the hash existed hold only a sealed or plaintext
// passphrase. Those are protected too.
func TestRemoteClientNeedsCurrentPassphrase_OlderDatabases(t *testing.T) {
	sealed, err := crypto.Seal(make([]byte, crypto.ServerKeySize), current1068)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		key, value string
		opens      bool
	}{
		"sealed only":           {"encryption_passphrase_sealed", sealed, true},
		"sealed by another key": {"encryption_passphrase_sealed", "garbage", false},
		"plaintext only":        {"encryption_passphrase", current1068, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newEncryptionFixture1068(t)
			if err := f.database.SetSetting(tc.key, tc.value); err != nil {
				t.Fatal(err)
			}
			if status, code := f.set(t, true, map[string]string{"passphrase": ""}); status != http.StatusForbidden || code != "current_passphrase_required" {
				t.Errorf("without it = %d %q", status, code)
			}
			if status, _ := f.set(t, true, map[string]string{"passphrase": "", "current_passphrase": next1068}); status != http.StatusForbidden {
				t.Errorf("with a wrong one = %d", status)
			}
			want := http.StatusForbidden
			if tc.opens {
				want = http.StatusOK
			}
			if status, _ := f.set(t, true, map[string]string{"passphrase": "", "current_passphrase": current1068}); status != want {
				t.Errorf("with the right one = %d, want %d", status, want)
			}
		})
	}
}
