package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/drill"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/runner"

	_ "modernc.org/sqlite"
)

// drillHost stands in for the Runner: it "restores" an item by writing a
// healthy SQLite database into the drill staging.
type drillHost struct {
	mu       sync.Mutex
	admitErr error
	block    chan struct{}
}

func (h *drillHost) AdmitDrill() (context.Context, func(), error) {
	if h.admitErr != nil {
		return nil, nil, h.admitErr
	}
	return context.Background(), func() {}, nil
}

func (h *drillHost) HoldDestinationForDrill(ctx context.Context, _ db.RestorePoint) (context.Context, func(), error) {
	return ctx, func() {}, nil
}

func (h *drillHost) ListForDrill(context.Context, db.RestorePoint, string, string) (drill.Listing, error) {
	return drill.Listing{Files: []engine.TarIndexEntry{{Path: "/config/app.db", Size: 8192}}}, nil
}

func (h *drillHost) ExtractDumpForDrill(context.Context, db.RestorePoint, string, string) (string, error) {
	return "", errors.New("no Database Dump in this test")
}

func (h *drillHost) ExtractForDrill(ctx context.Context, _ db.RestorePoint, _, _ string, _ []string, dir, _ string) error {
	h.mu.Lock()
	block := h.block
	h.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	d, err := sql.Open("sqlite", filepath.Join(dir, "app.db"))
	if err != nil {
		return err
	}
	defer d.Close()
	_, err = d.Exec(`CREATE TABLE t(v TEXT); INSERT INTO t VALUES ('a')`)
	return err
}

func (h *drillHost) Broadcast(map[string]any)                           {}
func (h *drillHost) LogActivity(string, string, string, map[string]any) {}

type drillEnv struct {
	db    *db.DB
	host  *drillHost
	svc   *drill.Service
	h     *DrillHandler
	jobID int64
}

func newDrillEnv(t *testing.T) *drillEnv {
	t.Helper()
	d := newTestDB(t)
	if err := d.SetSetting("staging_dir_override", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{Name: "apps", BackupTypeChain: "full"})
	if err != nil {
		t.Fatal(err)
	}
	host := &drillHost{}
	svc := drill.NewService(d, host, drill.Limits{}, drill.DefaultKinds()...)
	// The staging is in the test's temp directory, which is RAM on Unraid.
	svc.SetRAMCheck(func(string) bool { return false })
	return &drillEnv{db: d, host: host, svc: svc, h: NewDrillHandler(d, svc), jobID: jobID}
}

// restorePoint records a Backup Run whose item results name kinds, keyed by
// item name, and its Restore Point.
func (e *drillEnv) restorePoint(t *testing.T, jobID int64, kinds map[string]string) db.RestorePoint {
	t.Helper()
	var results []map[string]any
	for name, kind := range kinds {
		r := map[string]any{"name": name, "type": "container", "status": "ok"}
		if kind != "" {
			r["database_dump"] = map[string]any{"captured": true, "kind": kind}
		}
		results = append(results, r)
	}
	logJSON, _ := json.Marshal(results)
	runID, err := e.db.CreateJobRun(db.JobRun{JobID: jobID, Status: "completed", RunType: "backup"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`UPDATE job_runs SET log = ? WHERE id = ?`, string(logJSON), runID); err != nil {
		t.Fatal(err)
	}
	id, err := e.db.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: jobID, BackupType: "full", StoragePath: "x"})
	if err != nil {
		t.Fatal(err)
	}
	rp, err := e.db.GetRestorePoint(id)
	if err != nil {
		t.Fatal(err)
	}
	return rp
}

func (e *drillEnv) call(fn http.HandlerFunc, method, path string, params ...string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	fn(w, withURLParams(newReq(method, path, nil), params...))
	return w
}

func decodeRun(t *testing.T, w *httptest.ResponseRecorder) db.RestoreDrillRun {
	t.Helper()
	var run db.RestoreDrillRun
	if err := json.Unmarshal(w.Body.Bytes(), &run); err != nil {
		t.Fatalf("decode %s: %v", w.Body.String(), err)
	}
	return run
}

func TestDrillHandlerJobDrillLifecycle(t *testing.T) {
	e := newDrillEnv(t)
	job := strconv.FormatInt(e.jobID, 10)
	if err := e.db.RecordDBDumpSample(db.DBDumpSample{JobID: e.jobID, RunID: 1, ItemName: "plex", Kind: "sqlite", UncompressedBytes: 10}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.AddJobItem(db.JobItem{JobID: e.jobID, ItemType: "container", ItemName: "plex"}); err != nil {
		t.Fatal(err)
	}

	// Before any backup, a Job drill has nothing to drill.
	if w := e.call(e.h.StartJobDrill, "POST", "/", "id", job); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "no Restore Points") {
		t.Fatalf("no restore point = %d %s", w.Code, w.Body)
	}
	rp := e.restorePoint(t, e.jobID, map[string]string{"plex": "sqlite"})

	w := e.call(e.h.StartJobDrill, "POST", "/", "id", job)
	if w.Code != http.StatusAccepted {
		t.Fatalf("start = %d %s", w.Code, w.Body)
	}
	started := decodeRun(t, w)
	if started.Status != db.DrillStatusRunning || started.RestorePointID == nil || *started.RestorePointID != rp.ID {
		t.Fatalf("started = %+v", started)
	}
	e.svc.Wait()

	drillID := strconv.FormatInt(started.ID, 10)
	w = e.call(e.h.GetJobDrill, "GET", "/", "id", job, "drid", drillID)
	got := decodeRun(t, w)
	if w.Code != http.StatusOK || got.Status != db.DrillStatusPassed || len(got.Items) != 1 || got.Items[0].DBEngine != "sqlite" {
		t.Fatalf("detail = %d %+v", w.Code, got)
	}

	w = e.call(e.h.ListJobDrills, "GET", "/?limit=5", "id", job)
	var list struct {
		Drills []db.RestoreDrillRun `json:"drills"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || w.Code != http.StatusOK || len(list.Drills) != 1 {
		t.Fatalf("list = %d %s", w.Code, w.Body)
	}

	w = e.call(e.h.RecoveryDrills, "GET", "/")
	var card struct {
		Active *db.RestoreDrillRun  `json:"active"`
		Items  []db.DrillItemStatus `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &card); err != nil || w.Code != http.StatusOK {
		t.Fatalf("card = %d %s", w.Code, w.Body)
	}
	if card.Active != nil || len(card.Items) != 1 || card.Items[0].LastPassed == nil || card.Items[0].LastPassed.RestorePointCreatedAt == nil {
		t.Fatalf("card = %+v", card)
	}
	// A Database Dump kind with no drill kind is not listed: no drill
	// could ever prove it.
	if err := e.db.RecordDBDumpSample(db.DBDumpSample{JobID: e.jobID, RunID: rp.JobRunID, ItemName: "influx", Kind: "influxdb", UncompressedBytes: 4096}); err != nil {
		t.Fatal(err)
	}
	card.Items = nil
	if w := e.call(e.h.RecoveryDrills, "GET", "/"); json.Unmarshal(w.Body.Bytes(), &card) != nil || len(card.Items) != 1 || card.Items[0].ItemName != "plex" {
		t.Fatalf("card with an undrillable dump = %s", w.Body)
	}

	// A finished drill cannot be cancelled.
	if w := e.call(e.h.CancelJobDrill, "POST", "/", "id", job, "drid", drillID); w.Code != http.StatusConflict {
		t.Fatalf("cancel finished = %d", w.Code)
	}
}

func TestDrillHandlerRestorePointDrillAndRefusals(t *testing.T) {
	e := newDrillEnv(t)
	job := strconv.FormatInt(e.jobID, 10)
	otherJob, err := e.db.CreateJob(db.Job{Name: "other", BackupTypeChain: "full"})
	if err != nil {
		t.Fatal(err)
	}
	rp := e.restorePoint(t, e.jobID, map[string]string{"plex": "sqlite"})
	plain := e.restorePoint(t, e.jobID, map[string]string{"photos": ""})
	foreign := e.restorePoint(t, otherJob, map[string]string{"x": "sqlite"})
	id := func(v int64) string { return strconv.FormatInt(v, 10) }

	for _, tc := range []struct {
		name   string
		params []string
		want   int
	}{
		{"bad job id", []string{"id", "x", "rpid", id(rp.ID)}, http.StatusBadRequest},
		{"bad point id", []string{"id", job, "rpid", "0"}, http.StatusBadRequest},
		{"missing point", []string{"id", job, "rpid", "999"}, http.StatusNotFound},
		{"another Job's point", []string{"id", job, "rpid", id(foreign.ID)}, http.StatusNotFound},
		{"no Database Dumps", []string{"id", job, "rpid", id(plain.ID)}, http.StatusUnprocessableEntity},
	} {
		if w := e.call(e.h.StartRestorePointDrill, "POST", "/", tc.params...); w.Code != tc.want {
			t.Errorf("%s = %d %s, want %d", tc.name, w.Code, w.Body, tc.want)
		}
	}
	if _, err := e.db.Exec(`UPDATE restore_points SET legacy_source = 'appdata.backup' WHERE id = ?`, plain.ID); err != nil {
		t.Fatal(err)
	}
	if w := e.call(e.h.StartRestorePointDrill, "POST", "/", "id", job, "rpid", id(plain.ID)); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "imported") {
		t.Errorf("legacy point = %d %s", w.Code, w.Body)
	}
	if w := e.call(e.h.StartJobDrill, "POST", "/", "id", "999"); w.Code != http.StatusNotFound {
		t.Errorf("missing job = %d", w.Code)
	}

	// A running drill makes a second one wait its turn: 409, never queued.
	e.host.block = make(chan struct{})
	w := e.call(e.h.StartRestorePointDrill, "POST", "/", "id", job, "rpid", id(rp.ID))
	if w.Code != http.StatusAccepted {
		t.Fatalf("start = %d %s", w.Code, w.Body)
	}
	run := decodeRun(t, w)
	if w := e.call(e.h.StartRestorePointDrill, "POST", "/", "id", job, "rpid", id(rp.ID)); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"restore_drill_running"`) {
		t.Fatalf("second drill = %d %s", w.Code, w.Body)
	}
	cw := e.call(e.h.RecoveryDrills, "GET", "/")
	if !strings.Contains(cw.Body.String(), `"active":{"id":`+id(run.ID)) {
		t.Fatalf("card while running = %s", cw.Body)
	}
	// Cancelling through another Job's path is not found.
	if w := e.call(e.h.CancelJobDrill, "POST", "/", "id", id(otherJob), "drid", id(run.ID)); w.Code != http.StatusNotFound {
		t.Fatalf("cancel via another job = %d", w.Code)
	}
	if w := e.call(e.h.CancelJobDrill, "POST", "/", "id", job, "drid", id(run.ID)); w.Code != http.StatusAccepted {
		t.Fatalf("cancel = %d %s", w.Code, w.Body)
	}
	e.svc.Wait()
	got, _ := e.db.GetRestoreDrillRun(context.Background(), run.ID)
	if got.Status != db.DrillStatusCancelled {
		t.Fatalf("cancelled drill = %+v", got)
	}

	// A draining daemon refuses new drills.
	e.host.block = nil
	e.host.admitErr = runner.ErrRunnerDraining
	if w := e.call(e.h.StartRestorePointDrill, "POST", "/", "id", job, "rpid", id(rp.ID)); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("draining = %d", w.Code)
	}
	e.host.admitErr = errors.New("boom")
	if w := e.call(e.h.StartRestorePointDrill, "POST", "/", "id", job, "rpid", id(rp.ID)); w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "boom") {
		t.Fatalf("internal error = %d %s", w.Code, w.Body)
	}
}

func TestDrillHandlerReadValidation(t *testing.T) {
	e := newDrillEnv(t)
	job := strconv.FormatInt(e.jobID, 10)
	for _, q := range []string{"0", "201", "x"} {
		if w := e.call(e.h.ListJobDrills, "GET", "/?limit="+q, "id", job); w.Code != http.StatusBadRequest {
			t.Errorf("limit=%s = %d", q, w.Code)
		}
	}
	if w := e.call(e.h.ListJobDrills, "GET", "/", "id", "999"); w.Code != http.StatusNotFound {
		t.Errorf("list of a missing job = %d", w.Code)
	}
	if w := e.call(e.h.ListJobDrills, "GET", "/", "id", job); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"drills":[]`) {
		t.Errorf("empty list = %d %s", w.Code, w.Body)
	}
	if w := e.call(e.h.GetJobDrill, "GET", "/", "id", job, "drid", "5"); w.Code != http.StatusNotFound {
		t.Errorf("missing drill = %d", w.Code)
	}
	if w := e.call(e.h.GetJobDrill, "GET", "/", "id", job, "drid", "-1"); w.Code != http.StatusBadRequest {
		t.Errorf("bad drill id = %d", w.Code)
	}
	if w := e.call(e.h.GetJobDrill, "GET", "/", "id", "z"); w.Code != http.StatusBadRequest {
		t.Errorf("bad job id = %d", w.Code)
	}
	// A closed database is an internal error, never leaked.
	_ = e.db.Close()
	for _, fn := range []http.HandlerFunc{e.h.RecoveryDrills} {
		if w := e.call(fn, "GET", "/"); w.Code != http.StatusInternalServerError {
			t.Errorf("closed database = %d", w.Code)
		}
	}
	if w := e.call(e.h.StartJobDrill, "POST", "/", "id", job); w.Code != http.StatusInternalServerError {
		t.Errorf("closed database start = %d", w.Code)
	}
}

// A manual drill of a Job passes over a PBS Destination and says so; with
// nothing else to drill it is refused with the reason (#1127).
func TestStartJobDrillPassesOverPBS(t *testing.T) {
	e := newDrillEnv(t)
	dest := func(name, kind string) int64 {
		id, err := e.db.CreateStorageDestination(db.StorageDestination{Name: name, Type: kind, Config: "{}"})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	on := func(rp db.RestorePoint, destID int64) {
		if _, err := e.db.Exec(`UPDATE restore_points SET storage_dest_id = ? WHERE id = ?`, destID, rp.ID); err != nil {
			t.Fatal(err)
		}
	}
	pbs, local := dest("Backup Server", "pbs"), dest("Local", "local")
	jobPath := "/jobs/" + strconv.FormatInt(e.jobID, 10) + "/drills"
	first := e.restorePoint(t, e.jobID, map[string]string{"app": "sqlite"})
	on(first, pbs)
	if w := e.call(e.h.StartJobDrill, "POST", jobPath, "id", strconv.FormatInt(e.jobID, 10)); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "Restore Drills") {
		t.Fatalf("only PBS: %d %s", w.Code, w.Body)
	}
	on(first, local)
	on(e.restorePoint(t, e.jobID, map[string]string{"app": "sqlite"}), pbs)
	w := e.call(e.h.StartJobDrill, "POST", jobPath, "id", strconv.FormatInt(e.jobID, 10))
	if w.Code != http.StatusAccepted {
		t.Fatalf("start = %d %s", w.Code, w.Body)
	}
	var run db.RestoreDrillRun
	if err := json.Unmarshal(w.Body.Bytes(), &run); err != nil || run.RestorePointID == nil || *run.RestorePointID != first.ID {
		t.Errorf("drill = %+v (%v), want Restore Point %d", run, err, first.ID)
	}
	logs, _ := e.db.ListActivityLogs(10, "restore", 0)
	if len(logs) == 0 || !strings.Contains(logs[0].Message, `"Backup Server" does not support Restore Drills`) {
		t.Errorf("activity = %+v", logs)
	}
	e.svc.Wait()
}
