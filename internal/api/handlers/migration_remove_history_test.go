package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/tinkerologie/vault/internal/db"
	jobintake "github.com/tinkerologie/vault/internal/jobs"
	"github.com/tinkerologie/vault/internal/migration"
	"github.com/tinkerologie/vault/internal/runner"
)

func newTestRemoveImportedHistoryRouter(t *testing.T, opts ...migration.Option) (*chi.Mux, *db.DB, *int) {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	run := runner.New(database, nil, nil)
	intake := jobintake.New(database, run, nil, nil, nil)
	jobH := NewJobHandler(database, run, nil, intake)
	storageH := newTestStorageHandler(database, run, nil)

	svc := migration.NewService(database, opts...)
	migHandler := NewMigrationHandler(svc)
	hookCalls := 0
	migHandler.SetConfigChangeHook(func() { hookCalls++ })

	r := chi.NewRouter()
	r.Route("/api/v1/migrations/appdata", func(r chi.Router) {
		r.Post("/sessions/discover", migHandler.Discover)
		r.Post("/sessions/{id}/import", migHandler.ImportSets)
		r.Delete("/imported-history/{jobId}", migHandler.RemoveImportedHistory)
	})
	r.Route("/api/v1/jobs", func(r chi.Router) {
		r.Delete("/{id}", jobH.Delete)
	})
	r.Route("/api/v1/storage", func(r chi.Router) {
		r.Delete("/{id}", storageH.Delete)
	})
	return r, database, &hookCalls
}

func snapshotDirFiles(t *testing.T, root string) map[string][]byte {
	t.Helper()
	files := make(map[string][]byte)
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[rel] = data
		return nil
	})
	if err != nil {
		t.Fatalf("snapshotDirFiles(%q): %v", root, err)
	}
	return files
}

func TestMigrationRemoveImportedHistory_AtomicDBOnlyAndPreservesDiskAndStandardJobs(t *testing.T) {
	cfgPath, backupDir := makeHandlerFixture(t)
	r, database, hookCalls := newTestRemoveImportedHistoryRouter(t, migration.WithPluginCandidates([]migration.PluginCandidate{
		{SourceKind: migration.SourceKindAppdataBackup, ConfigPath: cfgPath},
	}))

	// 1. Discover and import legacy history.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/sessions/discover", bytes.NewBufferString(`{"mode":"auto"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("discover: got %d body=%s", w.Code, w.Body.String())
	}
	var sess migration.SessionView
	if err := json.Unmarshal(w.Body.Bytes(), &sess); err != nil {
		t.Fatalf("unmarshal discover: %v", err)
	}
	setID := sess.Sets[0].ID

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost,
		fmt.Sprintf("/api/v1/migrations/appdata/sessions/%d/import", sess.ID),
		bytes.NewBufferString(fmt.Sprintf(`{"set_ids":[%d]}`, setID)),
	))
	if w.Code != http.StatusOK {
		t.Fatalf("import: got %d body=%s", w.Code, w.Body.String())
	}
	var importRes migration.ImportResult
	if err := json.Unmarshal(w.Body.Bytes(), &importRes); err != nil {
		t.Fatalf("unmarshal import: %v", err)
	}
	legacyJobID := importRes.ImportedRestorePoints[0].LegacyJobID
	legacyJob, err := database.GetJob(legacyJobID)
	if err != nil {
		t.Fatalf("GetJob(legacy): %v", err)
	}
	legacyDestID := legacyJob.StorageDestID

	// 2. Create a converted standard Vault Job and writable Destination linked to the same migration schedule.
	writableDir := filepath.Join(t.TempDir(), "vault-writable")
	if err := os.MkdirAll(writableDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writableDestID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "Vault Writable Array",
		Type:   "local",
		Config: fmt.Sprintf(`{"path":%q}`, writableDir),
	})
	if err != nil {
		t.Fatalf("CreateStorageDestination(writable): %v", err)
	}
	standardJobID, err := database.CreateJob(db.Job{
		Name:               "Converted AppData Job",
		Enabled:            true,
		Schedule:           "0 3 * * *",
		BackupTypeChain:    "full",
		StorageDestID:      writableDestID,
		JobKind:            db.JobKindStandard,
		MigrationSessionID: sess.ID,
	})
	if err != nil {
		t.Fatalf("CreateJob(standard): %v", err)
	}
	schedsBefore, err := database.ListMigrationSchedules(context.Background(), sess.ID)
	if err != nil || len(schedsBefore) != 1 {
		t.Fatalf("ListMigrationSchedules(before): len=%d err=%v", len(schedsBefore), err)
	}
	schedUpdate := schedsBefore[0]
	schedUpdate.ProductionJobID = standardJobID
	schedUpdate.ProductionDestID = writableDestID
	if _, err := database.UpsertMigrationSchedule(context.Background(), schedUpdate); err != nil {
		t.Fatalf("UpsertMigrationSchedule: %v", err)
	}

	// 3. Ordinary Job and Storage delete endpoints MUST still reject read-only legacy records.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/v1/jobs/%d", legacyJobID), nil))
	if w.Code != http.StatusConflict {
		t.Fatalf("ordinary DELETE /jobs/{legacy}: got %d, want 409; body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/v1/storage/%d", legacyDestID), nil))
	if w.Code != http.StatusConflict {
		t.Fatalf("ordinary DELETE /storage/{legacyDest}: got %d, want 409; body=%s", w.Code, w.Body.String())
	}

	// 4. Error paths on Remove Imported History endpoint.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/v1/migrations/appdata/imported-history/not-a-number", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid jobId: got %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/v1/migrations/appdata/imported-history/999999", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("missing jobId: got %d, want 404; body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/v1/migrations/appdata/imported-history/%d", standardJobID), nil))
	if w.Code != http.StatusConflict {
		t.Fatalf("standard job via remove imported history: got %d, want 409; body=%s", w.Code, w.Body.String())
	}

	// Snapshot every file on disk before removing imported history.
	beforeFiles := snapshotDirFiles(t, backupDir)
	if len(beforeFiles) < 2 {
		t.Fatalf("expected fixture files in %s, got %d", backupDir, len(beforeFiles))
	}

	// 5. Invoke explicit Remove Imported History.
	hooksBefore := *hookCalls
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/v1/migrations/appdata/imported-history/%d", legacyJobID), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("remove imported history: got %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if *hookCalls != hooksBefore+1 {
		t.Fatalf("expected configChangeHook called once, got %d -> %d", hooksBefore, *hookCalls)
	}

	var res migration.RemoveImportedHistoryResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal remove result: %v", err)
	}
	if res.JobID != legacyJobID || res.RemovedRestorePoints != 1 || res.RemovedDestinationID != legacyDestID || res.ClearedSchedules != 1 || res.ClearedSets != 1 {
		t.Fatalf("unexpected remove result: %+v", res)
	}

	// 6. Verify DB state: legacy job, its RPs, and unreferenced read-only legacy destination are gone.
	if _, err := database.GetJob(legacyJobID); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("expected legacy job %d deleted, got err=%v", legacyJobID, err)
	}
	if _, err := database.GetStorageDestination(legacyDestID); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("expected unreferenced legacy dest %d deleted, got err=%v", legacyDestID, err)
	}
	rps, err := database.ListRestorePoints(legacyJobID)
	if err != nil {
		t.Fatalf("ListRestorePoints(legacy): %v", err)
	}
	if len(rps) != 0 {
		t.Errorf("expected 0 restore points for deleted legacy job, got %d", len(rps))
	}

	// Migration schedule legacy link and set imported_restore_point_id must be cleared,
	// while production_job_id and production_dest_id stay intact.
	scheds, err := database.ListMigrationSchedules(context.Background(), sess.ID)
	if err != nil || len(scheds) != 1 {
		t.Fatalf("ListMigrationSchedules: len=%d err=%v", len(scheds), err)
	}
	if scheds[0].LegacyJobID != 0 {
		t.Errorf("expected schedule LegacyJobID cleared to 0, got %d", scheds[0].LegacyJobID)
	}
	if scheds[0].ProductionJobID != standardJobID || scheds[0].ProductionDestID != writableDestID {
		t.Errorf("expected production links preserved, got job=%d dest=%d", scheds[0].ProductionJobID, scheds[0].ProductionDestID)
	}
	sets, err := database.ListMigrationSets(context.Background(), sess.ID)
	if err != nil || len(sets) != 1 {
		t.Fatalf("ListMigrationSets: len=%d err=%v", len(sets), err)
	}
	if sets[0].ImportedRestorePointID != 0 {
		t.Errorf("expected set ImportedRestorePointID cleared to 0, got %d", sets[0].ImportedRestorePointID)
	}

	// 7. Standard Vault Job and its writable Destination MUST remain untouched.
	gotStd, err := database.GetJob(standardJobID)
	if err != nil {
		t.Fatalf("standard job should remain intact: %v", err)
	}
	if gotStd.StorageDestID != writableDestID || !gotStd.Enabled {
		t.Errorf("standard job was altered: %+v", gotStd)
	}
	if _, err := database.GetStorageDestination(writableDestID); err != nil {
		t.Errorf("writable destination should remain intact: %v", err)
	}

	// 8. Every file on disk in the old AppData Backup directory MUST be untouched.
	afterFiles := snapshotDirFiles(t, backupDir)
	if len(afterFiles) != len(beforeFiles) {
		t.Fatalf("disk file count changed: before=%d after=%d", len(beforeFiles), len(afterFiles))
	}
	for rel, wantBytes := range beforeFiles {
		gotBytes, ok := afterFiles[rel]
		if !ok {
			t.Errorf("file %q was deleted from disk", rel)
			continue
		}
		if !bytes.Equal(gotBytes, wantBytes) {
			t.Errorf("file %q was modified on disk", rel)
		}
	}
}

func TestMigrationRemoveImportedHistory_KeepsSharedLegacyDestinationUntilUnreferenced(t *testing.T) {
	r, database, _ := newTestRemoveImportedHistoryRouter(t)

	legacyDir := t.TempDir()
	sharedDestID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:            "Shared Legacy Dest",
		Type:            "local",
		Config:          fmt.Sprintf(`{"path":%q}`, legacyDir),
		ReadOnly:        true,
		MigrationSource: migration.SourceKindAppdataBackup,
	})
	if err != nil {
		t.Fatal(err)
	}

	job1ID, err := database.CreateJob(db.Job{
		Name:            "Legacy History A",
		BackupTypeChain: "full",
		StorageDestID:   sharedDestID,
		JobKind:         db.JobKindLegacyHistory,
		ScheduleLocked:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	job2ID, err := database.CreateJob(db.Job{
		Name:            "Legacy History B",
		BackupTypeChain: "full",
		StorageDestID:   sharedDestID,
		JobKind:         db.JobKindLegacyHistory,
		ScheduleLocked:  true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Removing job1 must keep sharedDestID because job2 still references it.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/v1/migrations/appdata/imported-history/%d", job1ID), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("remove job1: got %d body=%s", w.Code, w.Body.String())
	}
	var res1 migration.RemoveImportedHistoryResult
	if err := json.Unmarshal(w.Body.Bytes(), &res1); err != nil {
		t.Fatal(err)
	}
	if res1.RemovedDestinationID != 0 {
		t.Fatalf("expected shared dest kept while referenced by job2, got RemovedDestinationID=%d", res1.RemovedDestinationID)
	}
	if _, err := database.GetStorageDestination(sharedDestID); err != nil {
		t.Fatalf("expected shared dest %d still in DB: %v", sharedDestID, err)
	}

	// Removing job2 now leaves sharedDestID unreferenced and deletes it.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/v1/migrations/appdata/imported-history/%d", job2ID), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("remove job2: got %d body=%s", w.Code, w.Body.String())
	}
	var res2 migration.RemoveImportedHistoryResult
	if err := json.Unmarshal(w.Body.Bytes(), &res2); err != nil {
		t.Fatal(err)
	}
	if res2.RemovedDestinationID != sharedDestID {
		t.Fatalf("expected shared dest %d deleted when unreferenced, got %+v", sharedDestID, res2)
	}
	if _, err := database.GetStorageDestination(sharedDestID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("expected shared dest %d deleted from DB, got err=%v", sharedDestID, err)
	}
}
