package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
	"github.com/tinkerologie/vault/internal/pbsdest"
)

// TestPBSImportThroughTheAPI scans and imports what another server stored (#1129).
func TestPBSImportThroughTheAPI(t *testing.T) {
	remote := pbstest.New(t)
	d := testDB(t)
	srv := NewServer(d, ServerConfig{Addr: ":0"})
	config, _ := json.Marshal(pbsdest.PBSConfig{
		Host: remote.Host, Port: remote.Port, Datastore: remote.Datastore,
		TokenID: remote.TokenID, TokenSecret: remote.TokenSecret, Fingerprint: remote.Fingerprint,
	})
	if _, err := d.CreateStorageDestination(db.StorageDestination{Name: "Backup Server", Type: "pbs", Config: string(config)}); err != nil {
		t.Fatal(err)
	}
	call := func(path, body string, status int) map[string]any {
		t.Helper()
		req := asLocal(httptest.NewRequest("POST", "/api/v1/storage/1/"+path, strings.NewReader(body)))
		req.Header.Set("Content-Type", "application/json")
		w := serve(srv, req)
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != status {
			t.Fatalf("%s = %d %s, want %d", path, w.Code, w.Body, status)
		}
		return out
	}

	empty := call("scan", "{}", 200)
	if notice, _ := empty["notice"].(string); !strings.Contains(notice, "DatastoreReader") || empty["already_imported"] != 0.0 || len(empty["backups"].([]any)) != 0 {
		t.Errorf("empty scan = %v", empty)
	}
	manifest := func(version string) []byte {
		return []byte(`{"version":2,"job_name":"Documents","job_id":7,"items":[{"name":"docs","type":"folder"}],"pbs":{"version":` + version +
			`,"server_id":"srv","server_name":"Tower","backup_type":"host","backup_id":"srv-job-7","backup_time":1000,"items":[{"name":"docs","type":"folder","archive":"folder-docs","size":5}]}}`)
	}
	put := func(version string) {
		remote.Put(remote.TokenID, "", "srv-job-7", 1000, []string{"folder-docs"}, map[string][]byte{"vault-manifest.json": manifest(version)})
	}
	put("2")
	skipped := call("scan", "{}", 200)["skipped"].([]any)
	if len(skipped) != 1 || !strings.Contains(skipped[0].(map[string]any)["message"].(string), "Upgrade Vault") {
		t.Errorf("a newer manifest: %v", skipped)
	}
	put("1")
	found := call("scan", "", 200)["backups"].([]any)
	if len(found) != 1 || found[0].(map[string]any)["server_name"] != "Tower" {
		t.Fatalf("scan = %v", found)
	}
	body, _ := json.Marshal(map[string]any{"backups": found})
	for _, want := range [][2]float64{{1, 0}, {0, 1}} {
		got := call("import", string(body), 200)
		if got["imported"] != want[0] || got["already_imported"] != want[1] || got["total"] != 1.0 {
			t.Errorf("import = %v, want %v", got, want)
		}
	}

	remote.SetHook(func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusUnauthorized)
		return true
	})
	for _, path := range []string{"scan", "import"} {
		if got := call(path, string(body), 503); !strings.Contains(got["error"].(string), "refused the login") {
			t.Errorf("%s with a refused login = %v", path, got)
		}
	}
}
