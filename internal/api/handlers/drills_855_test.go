package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/drill"
)

// With Restore Drills turned off (#855) a manual start is refused with a
// clear error, nothing is recorded, and the card says drills are off.
func TestDrillHandlerDisabled(t *testing.T) {
	e := newDrillEnv(t)
	job := strconv.FormatInt(e.jobID, 10)
	e.restorePoint(t, e.jobID, map[string]string{"plex": "sqlite"})
	if err := e.db.SetSetting(drill.SettingEnabled, "false"); err != nil {
		t.Fatal(err)
	}
	w := e.call(e.h.StartJobDrill, "POST", "/", "id", job)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "turned off") || !strings.Contains(w.Body.String(), `"code":"restore_drills_disabled"`) {
		t.Fatalf("start = %d %s", w.Code, w.Body)
	}
	var card struct {
		Enabled *bool `json:"enabled"`
	}
	if w := e.call(e.h.RecoveryDrills, "GET", "/"); json.Unmarshal(w.Body.Bytes(), &card) != nil || card.Enabled == nil || *card.Enabled {
		t.Fatalf("card = %s", w.Body)
	}
}

// The card lists the Jobs that own drillable items with their drill
// schedules, so the page can edit them in place (#855).
func TestRecoveryDrillsListsJobSchedules(t *testing.T) {
	e := newDrillEnv(t)
	if err := e.db.RecordDBDumpSample(db.DBDumpSample{JobID: e.jobID, RunID: 1, ItemName: "plex", Kind: "sqlite", UncompressedBytes: 10}); err != nil {
		t.Fatal(err)
	}
	if err := e.db.UpdateJobDrillSchedule(t.Context(), e.jobID, "0 5 * * 0"); err != nil {
		t.Fatal(err)
	}
	other, _ := e.db.CreateJob(db.Job{Name: "no dumps", BackupTypeChain: "full"})
	w := e.call(e.h.RecoveryDrills, "GET", "/")
	var card struct {
		Enabled bool               `json:"enabled"`
		Jobs    []RecoveryDrillJob `json:"jobs"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &card); err != nil || !card.Enabled {
		t.Fatalf("card = %s", w.Body)
	}
	if len(card.Jobs) != 1 || card.Jobs[0].JobID != e.jobID || card.Jobs[0].DrillSchedule != "0 5 * * 0" || card.Jobs[0].JobName != "apps" || card.Jobs[0].JobID == other {
		t.Fatalf("jobs = %+v", card.Jobs)
	}
}

// PUT /jobs/{id}/drill-schedule changes only the drill schedule, validates
// it and reloads the scheduler.
func TestUpdateJobDrillSchedule(t *testing.T) {
	e := newDrillEnv(t)
	job := strconv.FormatInt(e.jobID, 10)
	reloads, changes := 0, 0
	e.h.SetScheduleReload(func() error { reloads++; return nil })
	e.h.SetConfigChangeHook(func() { changes++ })
	put := func(body string, params ...string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		e.h.UpdateJobDrillSchedule(w, withURLParams(newReq("PUT", "/", []byte(body)), params...))
		return w
	}
	if w := put(`{"drill_schedule":" 0 5 * * 0 "}`, "id", job); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"drill_schedule":"0 5 * * 0"`) {
		t.Fatalf("set = %d %s", w.Code, w.Body)
	}
	if j, _ := e.db.GetJob(e.jobID); j.DrillSchedule != "0 5 * * 0" || reloads != 1 || changes != 1 {
		t.Fatalf("job = %q reloads=%d changes=%d", j.DrillSchedule, reloads, changes)
	}
	if w := put(`{"drill_schedule":""}`, "id", job); w.Code != http.StatusOK {
		t.Fatalf("clear = %d %s", w.Code, w.Body)
	}
	for body, code := range map[string]int{
		`{"drill_schedule":"every tuesday"}`: http.StatusBadRequest,
		`{"drill_schedule":5}`:               http.StatusBadRequest,
		`{}`:                                 http.StatusBadRequest,
		`not json`:                           http.StatusBadRequest,
	} {
		if w := put(body, "id", job); w.Code != code {
			t.Errorf("%s = %d %s", body, w.Code, w.Body)
		}
	}
	if w := put(`{"drill_schedule":""}`, "id", "999"); w.Code != http.StatusNotFound {
		t.Errorf("missing job = %d", w.Code)
	}
	if w := put(`{"drill_schedule":""}`, "id", "x"); w.Code != http.StatusBadRequest {
		t.Errorf("bad id = %d", w.Code)
	}
	// A failed reload is logged; the schedule is saved.
	e.h.SetScheduleReload(func() error { return errors.New("boom") })
	if w := put(`{"drill_schedule":"0 4 * * *"}`, "id", job); w.Code != http.StatusOK {
		t.Errorf("reload failure = %d", w.Code)
	}
	legacy, _ := e.db.CreateJob(db.Job{Name: "old", BackupTypeChain: "full", JobKind: db.JobKindLegacyHistory})
	if w := put(`{"drill_schedule":"0 4 * * *"}`, "id", strconv.FormatInt(legacy, 10)); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("imported history = %d %s", w.Code, w.Body)
	}
}
