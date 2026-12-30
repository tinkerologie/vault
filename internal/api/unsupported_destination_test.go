package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/destsupport"
)

// TestUnsupportedDestinationIsRefusedByEveryEndpoint sends each action to a
// Destination type that supports nothing (#1123). The answer names what the
// type does not support, and the Restore Point, Job and Destination are kept.
func TestUnsupportedDestinationIsRefusedByEveryEndpoint(t *testing.T) {
	// A PBS Destination is refused the same (#1118). The tickets of #1093 that
	// switch an action on take its row out for pbs.
	for _, typ := range []string{"nothing", "pbs"} {
		t.Run(typ, func(t *testing.T) { refusedByEveryEndpoint(t, typ) })
	}
}

func refusedByEveryEndpoint(t *testing.T, typ string) {
	d := testDB(t)
	srv := NewServer(d, ServerConfig{Addr: ":0"})
	must := func(id int64, err error) int64 {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	local := must(d.CreateStorageDestination(db.StorageDestination{Name: "local", Type: "local", Config: `{"path":"` + t.TempDir() + `"}`}))
	bare := must(d.CreateStorageDestination(db.StorageDestination{Name: "bare", Type: typ, Config: `{}`}))
	job := must(d.CreateJob(db.Job{Name: "stored", StorageDestID: bare}))
	must(d.AddJobItem(db.JobItem{JobID: job, ItemType: "folder", ItemName: "docs", Settings: `{"path":"/mnt/user/docs"}`}))
	run := must(d.CreateJobRun(db.JobRun{JobID: job, Status: "completed", BackupType: "full"}))
	point := must(d.CreateRestorePoint(db.RestorePoint{
		JobRunID: run, JobID: job, StorageDestID: bare, BackupType: "full", StoragePath: "stored/1", Metadata: `{"items":["docs"]}`,
	}))

	storage := fmt.Sprintf("/api/v1/storage/%d", bare)
	jobURL := fmt.Sprintf("/api/v1/jobs/%d", job)
	pointURL := fmt.Sprintf("%s/restore-points/%d", jobURL, point)
	jobBody := func(primary int64, extra string) string {
		return fmt.Sprintf(`{"name":"new","storage_dest_id":%d%s}`, primary, extra)
	}
	for _, tc := range []struct {
		name, method, url, body string
		status                  int
		action                  destsupport.Action
	}{
		{"connection test", "POST", storage + "/test", "", 422, destsupport.FileStorage},
		{"unsaved connection test", "POST", "/api/v1/storage/test", `{"type":"nothing","config":"{}"}`, 200, destsupport.FileStorage},
		{"dedup detection", "POST", "/api/v1/storage/detect-dedup", `{"type":"` + typ + `","config":"{}"}`, 400, destsupport.FileStorage},
		{"new Destination", "POST", "/api/v1/storage", `{"name":"n","type":"nothing","config":"{}"}`, 0, destsupport.FileStorage},
		{"file list", "GET", storage + "/list", "", 422, destsupport.FileStorage},
		{"file download", "GET", storage + "/files?path=a.txt", "", 422, destsupport.FileStorage},
		{"capacity", "POST", storage + "/capacity-check", "", 422, destsupport.FileStorage},
		{"scan", "POST", storage + "/scan", `{}`, 422, destsupport.Import},
		{"import", "POST", storage + "/import", `{"backups":[{"storage_path":"a/b"}]}`, 422, destsupport.Import},
		{"orphan scan", "POST", storage + "/scan-orphans", "", 422, destsupport.OrphanCleanup},
		{"orphan deletion", "POST", storage + "/delete-orphans", `{"paths":["a/b"]}`, 0, destsupport.OrphanCleanup},
		{"dedup statistics", "GET", storage + "/dedup-stats", "", 404, destsupport.Deduplication},
		{"dedup cleanup", "POST", storage + "/gc", "", 400, destsupport.Deduplication},
		{"Database Backup list", "GET", storage + "/db-backups", "", 422, destsupport.DatabaseBackup},
		{"Database Backup restore", "POST", storage + "/restore-db", `{"storage_path":"_vault/vault.db.latest.db"}`, 422, destsupport.DatabaseBackup},
		{"Destination with files", "DELETE", storage + "?deleteFiles=true&force=true", "", 400, destsupport.DeleteAllFiles},
		{"Job with files", "DELETE", jobURL + "?deleteFiles=true", "", 0, destsupport.DeleteBackups},
		{"Restore Point", "DELETE", pointURL, "", 422, destsupport.DeleteBackups},
		{"Verification", "POST", pointURL + "/verify", `{"mode":"quick"}`, 422, destsupport.Verification},
		{"Restore Drill", "POST", pointURL + "/drills", `{}`, 0, destsupport.RestoreDrills},
		{"drill schedule", "PUT", jobURL + "/drill-schedule", `{"drill_schedule":"0 5 * * 0"}`, 422, destsupport.RestoreDrills},
		{"mount", "POST", pointURL + "/mount", `{}`, 0, destsupport.Mount},
		{"contents", "GET", pointURL + "/contents?item=docs", "", 0, destsupport.Browse},
		{"Primary", "POST", "/api/v1/jobs", jobBody(bare, ""), 0, destsupport.Primary},
		{"Secondary", "POST", "/api/v1/jobs", jobBody(local, fmt.Sprintf(`,"secondary_destinations":[{"storage_dest_id":%d}]`, bare)), 0, destsupport.Secondary},
		{"Replication Source", "POST", "/api/v1/replication", fmt.Sprintf(`{"name":"r","url":"http://192.0.2.1:24085","storage_dest_id":%d}`, bare), 422, destsupport.Replication},
	} {
		if typ == "pbs" && slices.Contains([]string{"connection test", "unsaved connection test", "new Destination", "capacity", "Primary", "Secondary", "contents", "Job with files", "Restore Point", "scan", "import"}, tc.name) {
			continue // it supports these
		}
		t.Run(tc.name, func(t *testing.T) {
			req := asLocal(httptest.NewRequest(tc.method, tc.url, strings.NewReader(tc.body)))
			req.Header.Set("Content-Type", "application/json")
			w := serve(srv, req)
			want := (&destsupport.UnsupportedError{Type: typ, Action: tc.action}).Error()
			body := strings.ReplaceAll(w.Body.String(), `\"`, `"`)
			if !strings.Contains(body, want) {
				t.Errorf("answer %d %s does not say %q", w.Code, body, want)
			}
			if tc.status != 0 && w.Code != tc.status {
				t.Errorf("status = %d, want %d", w.Code, tc.status)
			}
			if w.Code >= http.StatusInternalServerError {
				t.Errorf("status = %d, want a refusal", w.Code)
			}
		})
	}
	if _, err := d.GetRestorePoint(point); err != nil {
		t.Errorf("Restore Point is gone: %v", err)
	}
	if _, err := d.GetJob(job); err != nil {
		t.Errorf("Job is gone: %v", err)
	}
	if _, err := d.GetStorageDestination(bare); err != nil {
		t.Errorf("Destination is gone: %v", err)
	}
}
