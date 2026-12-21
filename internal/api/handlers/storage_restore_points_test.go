package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

// seedPointOn records one Restore Point stored on destID for a Job that has
// since moved its Primary to another Destination, so no Job targets destID.
func seedPointOn(t *testing.T, d *db.DB, destID int64) {
	t.Helper()
	other, err := d.CreateStorageDestination(db.StorageDestination{Name: "elsewhere", Type: "local", Config: `{"path":"/tmp"}`})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{Name: "moved", StorageDestID: other})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "success", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: jobID, StorageDestID: destID, BackupType: "full", StoragePath: "/x"}); err != nil {
		t.Fatal(err)
	}
}

// Deleting a Destination that still holds Restore Points is refused unless
// forced (#857), even when no Job targets it any more.
func TestStorageDelete_RetainedRestorePointsNeedForce(t *testing.T) {
	t.Parallel()
	h, destID := newDedupStorageHandler(t, false)
	idStr := strconv.FormatInt(destID, 10)
	seedPointOn(t, h.db, destID)

	w := httptest.NewRecorder()
	h.Delete(w, reqWithID(http.MethodDelete, "/api/v1/storage/"+idStr, idStr, nil))
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if resp["restore_point_count"] != float64(1) || resp["job_count"] != float64(0) || resp["error"] != "storage destination holds restore points" {
		t.Fatalf("conflict body = %v", resp)
	}
	if _, err := h.db.GetStorageDestination(destID); err != nil {
		t.Fatalf("refused delete removed the destination: %v", err)
	}

	w = httptest.NewRecorder()
	h.Delete(w, reqWithID(http.MethodDelete, "/api/v1/storage/"+idStr+"?force=true", idStr, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("forced status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	resp = map[string]any{}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if resp["orphaned_restore_points"] != float64(1) {
		t.Fatalf("forced body = %v", resp)
	}
}

func TestStorageDependentJobs_ReportsRestorePointCount(t *testing.T) {
	t.Parallel()
	h, destID := newDedupStorageHandler(t, false)
	idStr := strconv.FormatInt(destID, 10)
	seedPointOn(t, h.db, destID)

	w := httptest.NewRecorder()
	h.DependentJobs(w, reqWithID(http.MethodGet, "/api/v1/storage/"+idStr+"/jobs", idStr, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if resp["restore_point_count"] != float64(1) || resp["job_count"] != float64(0) {
		t.Fatalf("dependents = %v", resp)
	}
}

func TestStorageDelete_RestorePointCountError(t *testing.T) {
	t.Parallel()
	h, destID := newDedupStorageHandler(t, false)
	idStr := strconv.FormatInt(destID, 10)
	if _, err := h.db.Exec(`DROP TABLE restore_points`); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.Delete(w, reqWithID(http.MethodDelete, "/api/v1/storage/"+idStr, idStr, nil))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("delete status = %d, want 500", w.Code)
	}
	w = httptest.NewRecorder()
	h.DependentJobs(w, reqWithID(http.MethodGet, "/api/v1/storage/"+idStr+"/jobs", idStr, nil))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("dependents status = %d, want 500", w.Code)
	}
}
