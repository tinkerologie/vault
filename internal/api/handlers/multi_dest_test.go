package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

func TestJobsAndStorageMultiDestREST(t *testing.T) {
	h, d := newJobHandlerDB(t)
	sh := newTestStorageHandler(d, h.runner, nil)

	primDir := filepath.Join(t.TempDir(), "prim")
	secDir := filepath.Join(t.TempDir(), "sec")
	_ = os.MkdirAll(primDir, 0o750)
	_ = os.MkdirAll(secDir, 0o750)

	primID, err := d.CreateStorageDestination(db.StorageDestination{Name: "rest-primary", Type: "local", Config: `{"path":"` + primDir + `"}`})
	if err != nil {
		t.Fatal(err)
	}
	secID, err := d.CreateStorageDestination(db.StorageDestination{Name: "rest-secondary", Type: "local", Config: `{"path":"` + secDir + `"}`})
	if err != nil {
		t.Fatal(err)
	}

	// 1. POST /api/v1/jobs with secondary_destinations (omitting inherit_retention defaults true).
	createBody := map[string]any{
		"name":            "rest-multi-job",
		"enabled":         true,
		"storage_dest_id": primID,
		"secondary_destinations": []map[string]any{
			{"storage_dest_id": secID},
		},
		"items": []map[string]any{},
	}
	raw, _ := json.Marshal(createBody)
	w := httptest.NewRecorder()
	h.Create(w, httptest.NewRequest(http.MethodPost, "/api/v1/jobs", bytes.NewReader(raw)))
	if w.Code != http.StatusCreated {
		t.Fatalf("POST /jobs status = %d, body = %s", w.Code, w.Body.String())
	}
	var created struct {
		ID                    int64               `json:"id"`
		SecondaryDestinations []db.JobDestination `json:"secondary_destinations"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if len(created.SecondaryDestinations) != 1 || !created.SecondaryDestinations[0].InheritRetention {
		t.Fatalf("created secondary_destinations = %+v, want 1 inheriting", created.SecondaryDestinations)
	}

	// 2. Reject invalid secondary_destinations (primary == secondary) with 400.
	badBody, _ := json.Marshal(map[string]any{
		"name":            "rest-bad-job",
		"storage_dest_id": primID,
		"secondary_destinations": []map[string]any{
			{"storage_dest_id": primID},
		},
	})
	wBad := httptest.NewRecorder()
	h.Create(wBad, httptest.NewRequest(http.MethodPost, "/api/v1/jobs", bytes.NewReader(badBody)))
	if wBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for duplicate primary==secondary, got %d (%s)", wBad.Code, wBad.Body.String())
	}

	// 3. GET /api/v1/storage/{secID}/jobs distinguishes primary_jobs vs secondary_jobs.
	wDep := httptest.NewRecorder()
	sh.DependentJobs(wDep, withURLParam(httptest.NewRequest(http.MethodGet, "/api/v1/storage/x/jobs", nil), "id", idStr(secID)))
	if wDep.Code != http.StatusOK {
		t.Fatalf("GET /storage/{sec}/jobs status = %d, body = %s", wDep.Code, wDep.Body.String())
	}
	var depResp struct {
		JobCount          int         `json:"job_count"`
		PrimaryJobCount   int         `json:"primary_job_count"`
		SecondaryJobCount int         `json:"secondary_job_count"`
		SecondaryJobs     []db.JobRef `json:"secondary_jobs"`
	}
	if err := json.Unmarshal(wDep.Body.Bytes(), &depResp); err != nil {
		t.Fatal(err)
	}
	if depResp.JobCount != 0 || depResp.PrimaryJobCount != 0 || depResp.SecondaryJobCount != 1 || depResp.SecondaryJobs[0].ID != created.ID {
		t.Fatalf("unexpected dependent jobs response: %+v", depResp)
	}

	// 4. DELETE /api/v1/storage/{primID} without force still returns 409 Conflict!
	wDelPrim := httptest.NewRecorder()
	sh.Delete(wDelPrim, withURLParam(httptest.NewRequest(http.MethodDelete, "/api/v1/storage/x", nil), "id", idStr(primID)))
	if wDelPrim.Code != http.StatusConflict {
		t.Fatalf("DELETE primary dest without force = %d, want 409", wDelPrim.Code)
	}

	// 5. Seed a Restore Point on Secondary, then DELETE /api/v1/storage/{secID}:
	//    refused while it holds the Restore Point (#857); forced, it detaches
	//    without disabling the Job AND preserves the Restore Point!
	runID, _ := d.CreateJobRun(db.JobRun{JobID: created.ID, Status: "completed", BackupType: "full"})
	secRPID, _ := d.CreateRestorePoint(db.RestorePoint{
		JobRunID: runID, JobID: created.ID, StorageDestID: secID, BackupType: "full", StoragePath: "rest-multi-job/r1",
	})
	wDelSecRefused := httptest.NewRecorder()
	sh.Delete(wDelSecRefused, withURLParam(httptest.NewRequest(http.MethodDelete, "/api/v1/storage/x", nil), "id", idStr(secID)))
	if wDelSecRefused.Code != http.StatusConflict {
		t.Fatalf("DELETE secondary dest holding a Restore Point without force = %d, want 409", wDelSecRefused.Code)
	}
	wDelSec := httptest.NewRecorder()
	sh.Delete(wDelSec, withURLParam(httptest.NewRequest(http.MethodDelete, "/api/v1/storage/x?force=true", nil), "id", idStr(secID)))
	if wDelSec.Code != http.StatusOK {
		t.Fatalf("DELETE secondary-only dest status = %d, body = %s", wDelSec.Code, wDelSec.Body.String())
	}
	var delSecResp map[string]any
	_ = json.Unmarshal(wDelSec.Body.Bytes(), &delSecResp)
	if delSecResp["detached_jobs"] != float64(1) {
		t.Fatalf("expected detached_jobs=1, got %+v", delSecResp)
	}
	afterJob, err := d.GetJob(created.ID)
	if err != nil || !afterJob.Enabled || len(afterJob.SecondaryDestinations) != 0 {
		t.Fatalf("job after secondary deletion: enabled=%v secLen=%d err=%v", afterJob.Enabled, len(afterJob.SecondaryDestinations), err)
	}
	if _, err := d.GetRestorePoint(secRPID); err != nil {
		t.Fatalf("secondary RP should be preserved after secondary destination deletion: %v", err)
	}

	// 6. PUT /api/v1/jobs/{id} omitting secondary_destinations keeps saved list; explicit [] clears it.
	sec2ID, _ := d.CreateStorageDestination(db.StorageDestination{Name: "rest-sec-2", Type: "local", Config: `{"path":"` + t.TempDir() + `"}`})
	updAttach, _ := json.Marshal(map[string]any{
		"name":            "rest-multi-job",
		"enabled":         true,
		"storage_dest_id": primID,
		"secondary_destinations": []map[string]any{
			{"storage_dest_id": sec2ID, "inherit_retention": false, "retention_count": 2},
		},
	})
	wUpd1 := httptest.NewRecorder()
	h.Update(wUpd1, withURLParam(httptest.NewRequest(http.MethodPut, "/api/v1/jobs/x", bytes.NewReader(updAttach)), "id", idStr(created.ID)))
	if wUpd1.Code != http.StatusOK {
		t.Fatalf("PUT attach secondary status = %d, body = %s", wUpd1.Code, wUpd1.Body.String())
	}
	updOmit, _ := json.Marshal(map[string]any{
		"name":            "rest-multi-job",
		"enabled":         true,
		"storage_dest_id": primID,
	})
	wUpd2 := httptest.NewRecorder()
	h.Update(wUpd2, withURLParam(httptest.NewRequest(http.MethodPut, "/api/v1/jobs/x", bytes.NewReader(updOmit)), "id", idStr(created.ID)))
	if wUpd2.Code != http.StatusOK {
		t.Fatalf("PUT omit secondary status = %d", wUpd2.Code)
	}
	if j, _ := d.GetJob(created.ID); len(j.SecondaryDestinations) != 1 {
		t.Fatalf("omitted secondary_destinations should preserve 1, got %d", len(j.SecondaryDestinations))
	}
	updClear, _ := json.Marshal(map[string]any{
		"name":                   "rest-multi-job",
		"enabled":                true,
		"storage_dest_id":        primID,
		"secondary_destinations": []any{},
	})
	wUpd3 := httptest.NewRecorder()
	h.Update(wUpd3, withURLParam(httptest.NewRequest(http.MethodPut, "/api/v1/jobs/x", bytes.NewReader(updClear)), "id", idStr(created.ID)))
	if wUpd3.Code != http.StatusOK {
		t.Fatalf("PUT clear secondary status = %d", wUpd3.Code)
	}
	if j, _ := d.GetJob(created.ID); len(j.SecondaryDestinations) != 0 {
		t.Fatalf("explicit [] should clear secondary_destinations, got %d", len(j.SecondaryDestinations))
	}

	// 7. DELETE /api/v1/restore-points/{id} on a Secondary Restore Point uses its own storage_dest_id!
	sec3Dir := filepath.Join(t.TempDir(), "sec3")
	_ = os.MkdirAll(sec3Dir, 0o750)
	sec3ID, _ := d.CreateStorageDestination(db.StorageDestination{Name: "rest-sec-3", Type: "local", Config: `{"path":"` + sec3Dir + `"}`})
	rpDir := filepath.Join(sec3Dir, "rest-multi-job", "snap-sec3")
	_ = os.MkdirAll(rpDir, 0o750)
	_ = os.WriteFile(filepath.Join(rpDir, "manifest.json"), []byte(`{}`), 0o600)
	sec3RPID, err := d.CreateRestorePoint(db.RestorePoint{
		JobRunID:      runID,
		JobID:         created.ID,
		StorageDestID: sec3ID,
		BackupType:    "full",
		StoragePath:   "rest-multi-job/snap-sec3",
		Metadata:      `{"items":1}`,
		SizeBytes:     12,
	})
	if err != nil {
		t.Fatal(err)
	}
	reqDelRP := httptest.NewRequest(http.MethodDelete, "/api/v1/jobs/x/restore-points/y", nil)
	reqDelRP = withURLParams(reqDelRP, "id", idStr(created.ID), "rpid", idStr(sec3RPID))
	wDelRP := httptest.NewRecorder()
	h.DeleteRestorePoint(wDelRP, reqDelRP)
	if wDelRP.Code != http.StatusAccepted {
		t.Fatalf("DeleteRestorePoint on secondary RP status = %d, want 202, body = %s", wDelRP.Code, wDelRP.Body.String())
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(rpDir); os.IsNotExist(err) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(rpDir); !os.IsNotExist(err) {
		t.Fatalf("expected secondary RP directory to be deleted from sec3 storage, stat err = %v", err)
	}
}

func TestJobAdvisoriesUnencryptedSecondaryFlash(t *testing.T) {
	_, d := newJobHandlerDB(t)
	dedupPrim, _ := d.CreateStorageDestination(db.StorageDestination{Name: "flash-dedup", Type: "local", Config: `{"path":"` + t.TempDir() + `"}`, DedupEnabled: true})
	plainSec, _ := d.CreateStorageDestination(db.StorageDestination{Name: "flash-plain", Type: "local", Config: `{"path":"` + t.TempDir() + `"}`, DedupEnabled: false})

	job := db.Job{
		Name:                  "flash-multi",
		StorageDestID:         dedupPrim,
		Encryption:            "none",
		SecondaryDestinations: []db.JobDestination{{StorageDestID: plainSec, InheritRetention: true}},
	}
	items := []db.JobItem{{ItemType: "folder", ItemName: "Flash Drive", Settings: `{"path":"/boot","preset":"flash"}`}}
	adv := JobAdvisories(d, job, items)
	if len(adv) != 1 || adv[0].Code != AdvisoryFlashUnencrypted {
		t.Fatalf("expected flash_unencrypted_destination advisory for unencrypted secondary, got %+v", adv)
	}

	// A PBS keyfile encrypts what every Job stores (#1126).
	for config, want := range map[string]int{`{}`: 1, `{"encryption_key":"{}"}`: 0} {
		id, err := d.CreateStorageDestination(db.StorageDestination{Name: "pbs" + config, Type: "pbs", Config: config})
		if err != nil {
			t.Fatal(err)
		}
		if adv := JobAdvisories(d, db.Job{StorageDestID: id, Encryption: "none"}, items); len(adv) != want {
			t.Errorf("PBS with %s: %+v", config, adv)
		}
	}
}
