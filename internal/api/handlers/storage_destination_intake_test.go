package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/maintlock"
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

// The delete statuses and bodies clients rely on (#1073).
func TestStorageDeleteStatusesAndBodies(t *testing.T) {
	t.Parallel()
	const (
		busy      = `{"error":"storage destination is in use by a backup, import or maintenance task; try again when it finishes"}`
		inUse     = `{"error":"storage destination has dependent jobs","job_count":1,"primary_job_count":1,"restore_point_count":1,"secondary_job_count":1}`
		holds     = `{"error":"storage destination holds restore points","job_count":0,"primary_job_count":0,"restore_point_count":1,"secondary_job_count":0}`
		removed   = `"deleted":true,"detached_jobs":1,"detached_notice":"secondary destination was detached from affected jobs without disabling them","disabled_jobs":1,"disabled_notice":"dependent jobs were disabled and must be re-pointed at a storage destination","orphaned_restore_points":1}`
		noCleanup = `{"error":"cannot delete backup files: destination cleanup could not run: destination \"twin\" stores its backups in the same place. Nothing was deleted; delete the destination with \"Keep backup files\" instead"}`
	)
	for _, tt := range []struct {
		name, state, query string
		status             int
		body               string
	}{
		{"unused", "", "", 204, ""},
		{"unused, with files", "", "?deleteFiles=true", 204, ""},
		{"missing", "missing", "", 204, ""},
		{"missing, with files", "missing", "?deleteFiles=true", 404, `{"error":"not found"}`},
		{"legacy", "legacy", "?force=true", 409, `{"error":"read-only legacy storage destinations cannot be deleted"}`},
		{"in use", "used", "", 409, inUse},
		{"in use, with files", "used", "?deleteFiles=true", 409, inUse},
		{"holds restore points", "points", "", 409, holds},
		{"busy", "used busy", "", 409, busy},
		{"busy, forced with files", "used busy", "?force=true&deleteFiles=true", 409, busy},
		{"busy and in use, with files", "used busy", "?deleteFiles=true", 409, inUse},
		{"location shared, with files", "twin", "?deleteFiles=true", 400, noCleanup},
		{"forced", "used", "?force=true", 200, "{" + removed},
		{"forced, partial cleanup", "used", "?force=true&deleteFiles=true", 200, `{"cleanup_error":"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newStorageHandlerForTest(t)
			cfg := localCfg458(t.TempDir())
			dest := db.StorageDestination{Name: "going", Type: "local", Config: cfg}
			if tt.state == "legacy" {
				dest.ReadOnly, dest.MigrationSource = true, "appdata.backup"
			}
			must := func(id int64, err error) int64 {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			id := must(h.db.CreateStorageDestination(dest))
			switch {
			case tt.state == "missing":
				id = 999
			case tt.state == "twin":
				must(h.db.CreateStorageDestination(db.StorageDestination{Name: "twin", Type: "local", Config: cfg}))
			case tt.state == "points":
				seedPointOn(t, h.db, id)
			case strings.HasPrefix(tt.state, "used"):
				other := must(h.db.CreateStorageDestination(db.StorageDestination{Name: "other", Type: "local", Config: localCfg458(t.TempDir())}))
				primary := must(h.db.CreateJob(db.Job{Name: "primary", StorageDestID: id, Enabled: true}))
				secondary := must(h.db.CreateJob(db.Job{Name: "secondary", StorageDestID: other}))
				if err := h.db.SetJobDestinations(t.Context(), secondary, []db.JobDestination{{StorageDestID: id}}); err != nil {
					t.Fatal(err)
				}
				run := must(h.db.CreateJobRun(db.JobRun{JobID: primary, Status: "success", BackupType: "full"}))
				// A top-level folder is a path the cleanup refuses to delete.
				must(h.db.CreateRestorePoint(db.RestorePoint{JobRunID: run, JobID: primary, StorageDestID: id, BackupType: "full", StoragePath: "top", Metadata: "{}"}))
			}
			if strings.HasSuffix(tt.state, "busy") {
				t.Cleanup(maintlock.HoldDestination(h.db, id))
			}
			w := httptest.NewRecorder()
			h.Delete(w, reqWithID(http.MethodDelete, "/x"+tt.query, idStr(id), nil))
			got := strings.TrimSpace(w.Body.String())
			if strings.HasSuffix(tt.name, "partial cleanup") {
				if !strings.HasSuffix(got, removed) {
					t.Errorf("body = %s, want it to end %s", got, removed)
				}
				got = got[:min(len(got), len(tt.body))]
			}
			if w.Code != tt.status || got != tt.body {
				t.Errorf("got %d %s\nwant %d %s", w.Code, w.Body.String(), tt.status, tt.body)
			}
		})
	}
}
