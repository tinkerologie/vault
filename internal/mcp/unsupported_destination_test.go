package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/destsupport"
)

// TestToolsRefuseAnUnsupportedDestination covers the tools that would reach a
// Destination type that supports nothing (#1123).
func TestToolsRefuseAnUnsupportedDestination(t *testing.T) {
	session, d := setupTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	local, err := d.CreateStorageDestination(db.StorageDestination{Name: "local", Type: "local", Config: `{"path":"` + t.TempDir() + `"}`})
	if err != nil {
		t.Fatal(err)
	}
	bare, err := d.CreateStorageDestination(db.StorageDestination{Name: "bare", Type: "nothing", Config: `{}`})
	if err != nil {
		t.Fatal(err)
	}
	job, err := d.CreateJob(db.Job{Name: "stored", StorageDestID: bare})
	if err != nil {
		t.Fatal(err)
	}
	items := []map[string]any{{"item_type": "folder", "item_id": "", "item_name": "docs", "settings": `{"path":"/mnt/user/docs"}`}}
	for _, tc := range []struct {
		tool   string
		args   map[string]any
		action destsupport.Action
	}{
		{"test_storage", map[string]any{"id": bare}, destsupport.FileStorage},
		{"list_storage_files", map[string]any{"id": bare}, destsupport.FileStorage},
		{"create_storage", map[string]any{"name": "n", "type": "nothing", "config": "{}"}, destsupport.FileStorage},
		{"create_job", map[string]any{"name": "p", "schedule": "", "storage_dest_id": bare, "items": items}, destsupport.Primary},
		{"create_job", map[string]any{"name": "s", "schedule": "", "storage_dest_id": local, "items": items,
			"secondary_destinations": []map[string]any{{"storage_dest_id": bare}}}, destsupport.Secondary},
		{"update_job", map[string]any{"id": job, "description": "x"}, destsupport.Primary},
		{"delete_job", map[string]any{"id": job, "delete_files": true}, destsupport.DeleteBackups},
	} {
		want := (&destsupport.UnsupportedError{Type: "nothing", Action: tc.action}).Error()
		// test_storage reports a failed test in a normal result.
		raw, err := json.Marshal(callToolRaw(t, session, ctx, tc.tool, tc.args).Content)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.ReplaceAll(string(raw), `\\\"`, `"`); !strings.Contains(strings.ReplaceAll(got, `\"`, `"`), want) {
			t.Errorf("%s: %q does not say %q", tc.tool, got, want)
		}
	}
	if _, err := d.GetJob(job); err != nil {
		t.Errorf("Job is gone: %v", err)
	}
	if got := callTool(t, session, ctx, "get_storage", map[string]any{"id": local}); !strings.Contains(got, `"orphan_cleanup": true`) && !strings.Contains(got, `"orphan_cleanup":true`) {
		t.Errorf("get_storage does not report what the Destination supports: %s", got)
	}
}
