package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
)

// TestPBSKeyfileThroughTheAPI imports a keyfile, and tries to get rid of it and
// to see it again (#1126).
func TestPBSKeyfileThroughTheAPI(t *testing.T) {
	d := testDB(t)
	d.SetCredentialKey(bytes.Repeat([]byte{7}, 32))
	pbs := pbstest.New(t)
	srv := NewServer(d, ServerConfig{Addr: ":0", ServerKey: bytes.Repeat([]byte{7}, 32)})
	const passphrase = "never-show-this"
	file, fingerprint := pbstest.Keyfile(t, "scrypt", passphrase)
	var key struct{ Data string }
	if err := json.Unmarshal([]byte(file), &key); err != nil {
		t.Fatal(err)
	}
	call := func(method, path string, body any, status int) string {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := asLocal(httptest.NewRequest(method, "/api/v1"+path, bytes.NewReader(raw)))
		req.Header.Set("Content-Type", "application/json")
		w := serve(srv, req)
		out := w.Body.String()
		if w.Code != status {
			t.Fatalf("%s %s = %d %s, want %d", method, path, w.Code, out, status)
		}
		if strings.Contains(out, passphrase) || strings.Contains(out, key.Data) {
			t.Fatalf("%s %s shows the keyfile or its passphrase", method, path)
		}
		return out
	}
	id := func(out string) int64 {
		t.Helper()
		var saved struct{ ID int64 }
		if err := json.Unmarshal([]byte(out), &saved); err != nil || saved.ID == 0 {
			t.Fatalf("%s: %v", out, err)
		}
		return saved.ID
	}
	destination := func(changes map[string]any) map[string]any {
		cfg := map[string]any{
			"host": pbs.Host, "port": pbs.Port, "datastore": pbs.Datastore,
			"token_id": pbs.TokenID, "token_secret": pbs.TokenSecret, "fingerprint": pbs.Fingerprint,
		}
		for k, v := range changes {
			cfg[k] = v
		}
		raw, _ := json.Marshal(cfg)
		return map[string]any{"name": "Backup Server", "type": "pbs", "config": string(raw)}
	}

	if out := call("POST", "/storage", destination(map[string]any{"encryption_key": file, "encryption_key_passphrase": "wrong"}), 400); !strings.Contains(out, "passphrase") {
		t.Errorf("a wrong passphrase: %s", out)
	}
	out := call("POST", "/storage", destination(map[string]any{"encryption_key": file, "encryption_key_passphrase": passphrase}), 201)
	dest := id(out)
	storageURL := fmt.Sprintf("/storage/%d", dest)
	if !strings.Contains(out, fingerprint) || !strings.Contains(call("GET", "/storage", nil, 200), fingerprint) {
		t.Errorf("no fingerprint in %s", out)
	}
	call("POST", storageURL+"/test", nil, 200)
	var stored string
	if err := d.QueryRow("SELECT config FROM storage_destinations WHERE id = ?", dest).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, passphrase) || strings.Contains(stored, key.Data) || !strings.Contains(stored, fingerprint) {
		t.Errorf("the database has %s", stored)
	}

	job := map[string]any{"name": "Documents", "storage_dest_id": dest, "encryption": "age", "items": []any{
		map[string]any{"item_type": "folder", "item_name": "docs", "settings": `{"path":"/mnt/user/docs"}`},
	}}
	jobID := id(call("POST", "/jobs", job, 201))
	jobURL := fmt.Sprintf("/jobs/%d", jobID)
	refusal := call("PUT", storageURL, destination(nil), 409)
	if !strings.Contains(refusal, "Documents") || !strings.Contains(refusal, "second Proxmox Backup Server Destination") {
		t.Errorf("refusal = %s", refusal)
	}

	kit := unpack(t, serve(srv, asLocal(httptest.NewRequest("POST", "/api/v1/recovery/kit", strings.NewReader("{}")))))
	if strings.Contains(kit, passphrase) || strings.Contains(kit, key.Data) || !strings.Contains(kit, fingerprint) {
		t.Error("the Disaster Recovery Kit has the keyfile, or does not name it")
	}

	// Without encryption the keyfile can go, and then encryption cannot come back.
	job["encryption"] = "none"
	call("PUT", jobURL, job, 200)
	call("PUT", storageURL, destination(nil), 200)
	job["encryption"] = "age"
	if out := call("PUT", jobURL, job, 400); !strings.Contains(out, "has no PBS keyfile") {
		t.Errorf("refusal = %s", out)
	}
	saved, err := d.GetJob(jobID)
	if err != nil || saved.Encryption == "age" {
		t.Errorf("the Job is encrypted: %v", err)
	}
	var left db.StorageDestination
	if left, err = d.GetStorageDestination(dest); err != nil || strings.Contains(left.Config, "encryption_key") {
		t.Errorf("config = %s, %v", left.Config, err)
	}
}
