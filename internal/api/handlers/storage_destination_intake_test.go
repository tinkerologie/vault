package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

// The Destination policy is tested through internal/destinations. This pins the
// status and body REST gives for each kind of refusal (#1072).
func TestStorageRefusalStatusesAndBodies(t *testing.T) {
	t.Parallel()
	h := newStorageHandlerForTest(t)
	shared := localCfg458(t.TempDir())
	seed := func(dest db.StorageDestination) string {
		t.Helper()
		id, err := h.db.CreateStorageDestination(dest)
		if err != nil {
			t.Fatal(err)
		}
		return idStr(id)
	}
	seed(db.StorageDestination{Name: "first", Type: "local", Config: shared, DedupEnabled: true})
	dedup := seed(db.StorageDestination{Name: "second", Type: "local", Config: localCfg458(t.TempDir()), DedupEnabled: true})
	legacy := seed(db.StorageDestination{Name: "legacy", Type: "local", Config: localCfg458(t.TempDir()), ReadOnly: true, MigrationSource: "appdata.backup"})

	body := func(fields map[string]any) string {
		raw, _ := json.Marshal(fields)
		return string(raw)
	}
	const (
		inUse    = `another Deduplicated Destination already uses this location; use that one, or choose another folder: "first"`
		readOnly = "read-only legacy storage destinations cannot be modified"
		taken    = "a storage destination with this name already exists"
	)
	for _, tt := range []struct {
		name, id, body string // no id creates
		status         int
		message        string
	}{
		{"create without a name", "", body(map[string]any{"type": "local", "config": shared}), 400, "name is required"},
		{"create without a type", "", body(map[string]any{"name": "n", "config": shared}), 400, "type is required"},
		{"create with a bad body", "", "{", 400, "invalid JSON"},
		{"create on a shared location", "", body(map[string]any{"name": "n", "type": "local", "config": shared, "dedup_enabled": true}), 409, inUse},
		{"create with a taken name", "", body(map[string]any{"name": " first ", "type": "local", "config": shared}), 409, taken},
		{"update without a name", dedup, `{"name":" "}`, 400, "name cannot be empty"},
		{"update the type", dedup, `{"type":"sftp"}`, 400, "type cannot be changed after creation"},
		{"update the dedup setting", dedup, `{"dedup_enabled":false}`, 400, "dedup_enabled cannot be changed after creation"},
		{"update with a bad body", dedup, "{", 400, "invalid JSON"},
		{"update with a bad offsite value", dedup, `{"counts_as_offsite":1}`, 400, "counts_as_offsite must be true, false or null"},
		{"update to a shared location", dedup, body(map[string]any{"config": shared}), 409, inUse},
		{"update to a taken name", dedup, `{"name":"first"}`, 409, taken},
		{"update a legacy destination", legacy, `{"name":"n"}`, 409, readOnly},
		{"update a legacy destination with a bad body", legacy, "{", 409, readOnly},
		{"update a missing destination", "999", `{"name":"n"}`, 404, "not found"},
		{"update a missing destination with a bad body", "999", "{", 404, "not found"},
	} {
		w := httptest.NewRecorder()
		if tt.id == "" {
			h.Create(w, httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(tt.body)))
		} else {
			h.Update(w, reqWithID(http.MethodPut, "/x", tt.id, []byte(tt.body)))
		}
		var got map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("%s: %v (%s)", tt.name, err, w.Body.String())
		}
		if w.Code != tt.status || len(got) != 1 || got["error"] != tt.message {
			t.Errorf("%s: %d %v, want %d %q", tt.name, w.Code, got, tt.status, tt.message)
		}
	}
}
