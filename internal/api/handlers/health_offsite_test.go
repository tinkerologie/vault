package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

// localOnlyBackup records one Restore Point on a local Destination.
func localOnlyBackup(t *testing.T, d *db.DB) {
	t.Helper()
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "local", Type: "local", Config: `{"path":"/tmp"}`})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{Name: "job", Enabled: true, StorageDestID: destID, Schedule: "@daily"})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "success", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: jobID, BackupType: "full", StoragePath: "/x"}); err != nil {
		t.Fatal(err)
	}
}

// fanOutBackup records one Restore Point for a Job that fans out from a local
// Primary to an s3 Secondary (ADR 0014). onOffsite puts the copy on the
// Secondary; otherwise it sits on the Primary only.
func fanOutBackup(t *testing.T, d *db.DB, onOffsite bool) {
	t.Helper()
	local, err := d.CreateStorageDestination(db.StorageDestination{Name: "local", Type: "local", Config: `{"path":"/tmp"}`})
	if err != nil {
		t.Fatal(err)
	}
	remote, err := d.CreateStorageDestination(db.StorageDestination{Name: "s3", Type: "s3", Config: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{Name: "job", Enabled: true, StorageDestID: local, Schedule: "@daily"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetJobDestinations(context.Background(), jobID, []db.JobDestination{{StorageDestID: remote, InheritRetention: true}}); err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "success", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	dest := local
	if onOffsite {
		dest = remote
	}
	if _, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: jobID, StorageDestID: dest, BackupType: "full", StoragePath: "/x"}); err != nil {
		t.Fatal(err)
	}
}

func healthSummary(t *testing.T, h *HealthHandler) map[string]any {
	t.Helper()
	w := httptest.NewRecorder()
	h.Summary(w, newReq(http.MethodGet, "/api/v1/health/summary", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestHealthSummary_NoOffsiteCopy(t *testing.T) {
	d := newTestDB(t)
	h := NewHealthHandler(d)

	if got := healthSummary(t, h)["no_offsite_copy"]; got != false {
		t.Fatalf("fresh install no_offsite_copy = %v, want false", got)
	}

	localOnlyBackup(t, d)
	resp := healthSummary(t, h)
	if resp["no_offsite_copy"] != true {
		t.Fatalf("local-only no_offsite_copy = %v, want true", resp["no_offsite_copy"])
	}
	offsite, _ := resp["offsite_copy"].(map[string]any)
	if offsite["retained_restore_points"] != float64(1) || offsite["offsite_restore_points"] != float64(0) ||
		offsite["acknowledged"] != false || offsite["read_only"] != false {
		t.Fatalf("offsite_copy = %v", offsite)
	}

	if err := d.SetSetting("offsite_copy_acknowledged", "true"); err != nil {
		t.Fatal(err)
	}
	if got := healthSummary(t, h)["no_offsite_copy"]; got != false {
		t.Fatalf("acknowledged no_offsite_copy = %v, want false", got)
	}
}

func TestHealthSummary_ReadOnlyReplicaNeverWarnsOffsite(t *testing.T) {
	d := newTestDB(t)
	localOnlyBackup(t, d)
	h := NewHealthHandler(d)
	h.SetReadOnly(true)
	resp := healthSummary(t, h)
	if resp["no_offsite_copy"] != false {
		t.Fatalf("replica no_offsite_copy = %v, want false", resp["no_offsite_copy"])
	}
	if offsite, _ := resp["offsite_copy"].(map[string]any); offsite["read_only"] != true {
		t.Fatalf("offsite_copy.read_only = %v, want true", offsite["read_only"])
	}
}

func TestHealthSummary_NoOffsiteCopyFanOut(t *testing.T) {
	for _, tc := range []struct {
		name      string
		onOffsite bool
		want      bool
	}{
		{"a copy on the offsite Secondary satisfies the check", true, false},
		{"only a local copy retained warns", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestDB(t)
			fanOutBackup(t, d, tc.onOffsite)
			resp := healthSummary(t, NewHealthHandler(d))
			if resp["no_offsite_copy"] != tc.want {
				t.Fatalf("no_offsite_copy = %v, want %v", resp["no_offsite_copy"], tc.want)
			}
			offsite, _ := resp["offsite_copy"].(map[string]any)
			wantOff := float64(0)
			if tc.onOffsite {
				wantOff = 1
			}
			if offsite["retained_restore_points"] != float64(1) || offsite["offsite_restore_points"] != wantOff {
				t.Fatalf("offsite_copy = %v", offsite)
			}
		})
	}
}
