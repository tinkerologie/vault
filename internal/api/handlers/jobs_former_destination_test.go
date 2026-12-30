package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	jobintake "github.com/tinkerologie/vault/internal/jobs"
)

// Moving a Job's Primary leaves its Restore Points on the old Destination
// (#857). The Job API says where they are and advises about the Destinations
// the Job no longer backs up to.
func TestJobRestorePointsOnFormerDestination(t *testing.T) {
	d := newTestDB(t)
	h := NewJobHandler(d, nil, nil, jobintake.New(d, nil, nil, nil, nil))
	oldID, err := d.CreateStorageDestination(db.StorageDestination{Name: "old-nas", Type: "local", Config: `{"path":"/mnt/user/old"}`})
	if err != nil {
		t.Fatal(err)
	}
	newID, err := d.CreateStorageDestination(db.StorageDestination{Name: "new-nas", Type: "local", Config: `{"path":"/mnt/user/new"}`})
	if err != nil {
		t.Fatal(err)
	}
	body := func(dest int64) []byte {
		return []byte(`{"name":"moved","storage_dest_id":` + strconv.FormatInt(dest, 10) +
			`,"encryption":"none","compression":"none","backup_type_chain":"full","items":[{"item_type":"folder","item_name":"docs","item_id":"/mnt/user/docs"}]}`)
	}
	w := httptest.NewRecorder()
	h.Create(w, newReq(http.MethodPost, "/api/v1/jobs", body(oldID)))
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var created advisoryResp
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if hasAdvisory(created, advisoryRestorePointsOnFormerDestination) {
		t.Fatalf("a new Job has no Restore Points to strand: %s", w.Body.String())
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: created.ID, Status: "success", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: created.ID, BackupType: "full", StoragePath: "/x"}); err != nil {
			t.Fatal(err)
		}
	}
	id := strconv.FormatInt(created.ID, 10)

	// Before the move: the points sit on the current Primary, so no advisory.
	w = httptest.NewRecorder()
	h.Get(w, withURLParam(newReq(http.MethodGet, "/api/v1/jobs/"+id, nil), "id", id))
	var before struct {
		advisoryResp
		RestorePointDestinations []struct {
			StorageDestID     int64  `json:"storage_dest_id"`
			StorageDestName   string `json:"storage_dest_name"`
			RestorePointCount int    `json:"restore_point_count"`
		} `json:"restore_point_destinations"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &before); err != nil {
		t.Fatal(err)
	}
	if hasAdvisory(before.advisoryResp, advisoryRestorePointsOnFormerDestination) {
		t.Fatalf("advisory before the move: %s", w.Body.String())
	}
	if len(before.RestorePointDestinations) != 1 || before.RestorePointDestinations[0].StorageDestID != oldID ||
		before.RestorePointDestinations[0].StorageDestName != "old-nas" || before.RestorePointDestinations[0].RestorePointCount != 2 {
		t.Fatalf("restore_point_destinations = %+v", before.RestorePointDestinations)
	}

	// Move the Primary: the save response warns, and so does a later read.
	w = httptest.NewRecorder()
	h.Update(w, withURLParam(newReq(http.MethodPut, "/api/v1/jobs/"+id, body(newID)), "id", id))
	if w.Code != http.StatusOK {
		t.Fatalf("update: %d %s", w.Code, w.Body.String())
	}
	var updated advisoryResp
	if err := json.Unmarshal(w.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range updated.Advisories {
		if a.Code == advisoryRestorePointsOnFormerDestination {
			found = true
			if a.Severity != "warning" || !strings.Contains(a.Message, "2 Restore Points") || !strings.Contains(a.Message, "old-nas") {
				t.Fatalf("advisory = %+v", a)
			}
		}
	}
	if !found {
		t.Fatalf("no advisory after moving the Primary: %s", w.Body.String())
	}
	w = httptest.NewRecorder()
	h.Get(w, withURLParam(newReq(http.MethodGet, "/api/v1/jobs/"+id, nil), "id", id))
	var got advisoryResp
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !hasAdvisory(got, advisoryRestorePointsOnFormerDestination) {
		t.Fatalf("Get after the move has no advisory: %s", w.Body.String())
	}
}

// A former Destination that was deleted is still named by its id, and a
// count that cannot be read yields no advisory: it is a hint, not a check.
func TestJobAdvisoriesFormerDestinationFallbacks(t *testing.T) {
	d := newTestDB(t)
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "current", Type: "local", Config: `{"path":"/tmp"}`})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{Name: "j", StorageDestID: destID})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "success", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: jobID, StorageDestID: 9999, BackupType: "full", StoragePath: "/x"}); err != nil {
		t.Fatal(err)
	}
	job, err := d.GetJob(jobID)
	if err != nil {
		t.Fatal(err)
	}
	// A Job without a retention policy keeps the points for good.
	adv := JobAdvisories(d, job, nil)
	if len(adv) != 1 || strings.Contains(adv[0].Message, "deletes") || !strings.Contains(adv[0].Message, "no retention policy") || !strings.Contains(adv[0].Message, "1 Restore Point is") || !strings.Contains(adv[0].Message, "Destination 9999") {
		t.Fatalf("advisories = %+v", adv)
	}
	// Any retention setting is applied there too, so points can go.
	for name, set := range map[string]func(*db.Job){
		"count": func(j *db.Job) { j.RetentionCount = 1 },
		"days":  func(j *db.Job) { j.RetentionDays = 1 },
		"ltr":   func(j *db.Job) { j.KeepYearly = 1 },
	} {
		withPolicy := job
		set(&withPolicy)
		adv := JobAdvisories(d, withPolicy, nil)
		if len(adv) != 1 || !strings.Contains(adv[0].Message, "Vault can still restore from them, and this Job's retention policy still applies there.") ||
			!strings.Contains(adv[0].Message, "After each completed run, Vault deletes") {
			t.Errorf("%s: advisories = %+v", name, adv)
		}
	}
	// Where Proxmox Backup Server manages the retention, Vault deletes nothing.
	pbsID, err := d.CreateStorageDestination(db.StorageDestination{Name: "pbs", Type: "pbs", Config: `{}`})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE restore_points SET storage_dest_id = ?`, pbsID); err != nil {
		t.Fatal(err)
	}
	onPBS := job
	onPBS.RetentionCount = 1
	if adv := JobAdvisories(d, onPBS, nil); len(adv) != 1 || !strings.HasSuffix(adv[0].Message, "manages the retention there, so Vault deletes none of them.") {
		t.Errorf("on PBS: advisories = %+v", adv)
	}
	if _, err := d.Exec(`UPDATE restore_points SET storage_dest_id = 9999`); err != nil {
		t.Fatal(err)
	}
	if got := restorePointDestinations(d, job); len(got) != 1 || got[0].StorageDestName != "" {
		t.Fatalf("restorePointDestinations = %+v", got)
	}

	if _, err := d.Exec(`DROP TABLE restore_points`); err != nil {
		t.Fatal(err)
	}
	if adv := JobAdvisories(d, job, nil); len(adv) != 0 {
		t.Fatalf("advisories on a read error = %+v", adv)
	}
	if got := restorePointDestinations(d, job); len(got) != 0 {
		t.Fatalf("restorePointDestinations on a read error = %+v", got)
	}
}

// Restore Points on an attached Secondary raise nothing; detaching that
// Secondary does (#857).
func TestJobRestorePointsOnDetachedSecondary(t *testing.T) {
	d := newTestDB(t)
	h := NewJobHandler(d, nil, nil, jobintake.New(d, nil, nil, nil, nil))
	primID, _ := d.CreateStorageDestination(db.StorageDestination{Name: "prim", Type: "local", Config: `{"path":"/mnt/user/p"}`})
	secID, _ := d.CreateStorageDestination(db.StorageDestination{Name: "offsite", Type: "s3", Config: `{}`})
	body := func(secondaries string) []byte {
		return []byte(`{"name":"fan","storage_dest_id":` + strconv.FormatInt(primID, 10) +
			`,"secondary_destinations":` + secondaries +
			`,"encryption":"none","compression":"none","backup_type_chain":"full","items":[{"item_type":"folder","item_name":"docs","item_id":"/mnt/user/docs"}]}`)
	}
	withSecondary := `[{"storage_dest_id":` + strconv.FormatInt(secID, 10) + `,"inherit_retention":true}]`
	w := httptest.NewRecorder()
	h.Create(w, newReq(http.MethodPost, "/api/v1/jobs", body(withSecondary)))
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var created advisoryResp
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	runID, _ := d.CreateJobRun(db.JobRun{JobID: created.ID, Status: "success", BackupType: "full"})
	if _, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: created.ID, StorageDestID: secID, BackupType: "full", StoragePath: "/x"}); err != nil {
		t.Fatal(err)
	}
	id := strconv.FormatInt(created.ID, 10)

	w = httptest.NewRecorder()
	h.Update(w, withURLParam(newReq(http.MethodPut, "/api/v1/jobs/"+id, body(withSecondary)), "id", id))
	var kept advisoryResp
	if err := json.Unmarshal(w.Body.Bytes(), &kept); err != nil {
		t.Fatal(err)
	}
	if hasAdvisory(kept, advisoryRestorePointsOnFormerDestination) {
		t.Fatalf("advisory while the Secondary is attached: %s", w.Body.String())
	}

	w = httptest.NewRecorder()
	h.Update(w, withURLParam(newReq(http.MethodPut, "/api/v1/jobs/"+id, body(`[]`)), "id", id))
	var detached advisoryResp
	if err := json.Unmarshal(w.Body.Bytes(), &detached); err != nil {
		t.Fatal(err)
	}
	if !hasAdvisory(detached, advisoryRestorePointsOnFormerDestination) {
		t.Fatalf("no advisory after detaching the Secondary: %s", w.Body.String())
	}
}
