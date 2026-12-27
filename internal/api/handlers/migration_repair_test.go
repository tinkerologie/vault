package handlers

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/migration"
	"github.com/tinkerologie/vault/internal/runner"
)

func writeRepairTestTarGz(t *testing.T, archivePath string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(archivePath), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	f, err := os.Create(archivePath)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer f.Close()
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	content := []byte("hello")
	_ = tw.WriteHeader(&tar.Header{Name: "config.xml", Mode: 0o644, Size: int64(len(content))})
	_, _ = tw.Write(content)
	_ = tw.Close()
	_ = gw.Close()
}

func setupRepairHandlerTest(t *testing.T) (*MigrationHandler, *StorageHandler, *db.DB, string, int64) {
	t.Helper()
	tmp := t.TempDir()
	database, err := db.Open(filepath.Join(tmp, "vault.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	backupRoot := filepath.Join(tmp, "backups")
	if err := os.MkdirAll(backupRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	destCfg, _ := json.Marshal(map[string]string{"path": backupRoot})
	destID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "Local Backups",
		Type:   "local",
		Config: string(destCfg),
	})
	if err != nil {
		t.Fatalf("CreateStorageDestination: %v", err)
	}

	svc := migration.NewService(database, migration.WithPluginCandidates(nil))
	migHandler := NewMigrationHandler(svc)
	r := runner.New(database, nil, nil)
	storH := newTestStorageHandler(database, r, nil)
	return migHandler, storH, database, backupRoot, destID
}

func TestMigrationHandler_RepairScanAndApply(t *testing.T) {
	migHandler, _, database, backupRoot, destID := setupRepairHandlerTest(t)
	setName := "ab_20260304_040001"
	writeRepairTestTarGz(t, filepath.Join(backupRoot, setName, "plex.tar.gz"))

	jobID, err := database.CreateJob(db.Job{
		Name:            "plex",
		Enabled:         false,
		BackupTypeChain: "full",
		StorageDestID:   destID,
	})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := database.CreateImportedJobRun(db.JobRun{
		JobID:      jobID,
		Status:     db.JobRunStatusImported,
		BackupType: "full",
	}, time.Date(2026, 3, 4, 4, 0, 1, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	_, err = database.CreateRestorePoint(db.RestorePoint{
		JobRunID:    runID,
		JobID:       jobID,
		BackupType:  "full",
		StoragePath: setName + "/plex.tar.gz",
		Metadata:    `{"imported":true,"source":"appdata.backup"}`,
		SizeBytes:   512,
	})
	if err != nil {
		t.Fatal(err)
	}

	configHookCalls := 0
	migHandler.SetConfigChangeHook(func() { configHookCalls++ })

	// 1. POST /repair/scan returns 1 eligible record.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/repair/scan", nil)
	rec := httptest.NewRecorder()
	migHandler.ScanPreviousImports(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("ScanPreviousImports status = %d, want 200: %s", rec.Code, rec.Body.String())
	}

	// 1b. Cancelled context on POST /repair/scan returns 409 Conflict.
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	cReq := httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/repair/scan", nil).WithContext(cancelledCtx)
	cRec := httptest.NewRecorder()
	migHandler.ScanPreviousImports(cRec, cReq)
	if cRec.Code != http.StatusConflict {
		t.Fatalf("ScanPreviousImports(cancelled) status = %d, want 409", cRec.Code)
	}
	var scanRes migration.RepairScanResult
	if err := json.Unmarshal(rec.Body.Bytes(), &scanRes); err != nil {
		t.Fatalf("unmarshal scan result: %v", err)
	}
	if scanRes.EligibleCount != 1 {
		t.Fatalf("EligibleCount = %d, want 1", scanRes.EligibleCount)
	}

	// 2. Invalid JSON body on apply returns 400.
	badReq := httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/repair/apply", bytes.NewBufferString("{bad"))
	badRec := httptest.NewRecorder()
	migHandler.ApplyPreviousImportRepair(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid JSON status = %d, want 400", badRec.Code)
	}

	// 3. Unknown record_id returns 400.
	unknownReq := httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/repair/apply", bytes.NewBufferString(`{"record_ids":[99999]}`))
	unknownRec := httptest.NewRecorder()
	migHandler.ApplyPreviousImportRepair(unknownRec, unknownReq)
	if unknownRec.Code != http.StatusBadRequest {
		t.Fatalf("unknown record_id status = %d, want 400", unknownRec.Code)
	}

	// 4. Apply repair succeeds with 200 and fires configChangeHook.
	applyReq := httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/repair/apply", bytes.NewBufferString(`{}`))
	applyRec := httptest.NewRecorder()
	migHandler.ApplyPreviousImportRepair(applyRec, applyReq)
	if applyRec.Code != http.StatusOK {
		t.Fatalf("ApplyPreviousImportRepair status = %d, want 200: %s", applyRec.Code, applyRec.Body.String())
	}
	var applyRes migration.RepairApplyResult
	if err := json.Unmarshal(applyRec.Body.Bytes(), &applyRes); err != nil {
		t.Fatalf("unmarshal apply result: %v", err)
	}
	if applyRes.RepairedSets != 1 || applyRes.RepairedRecords != 1 {
		t.Fatalf("unexpected applyRes: %+v", applyRes)
	}
	if configHookCalls != 1 {
		t.Errorf("configHookCalls = %d, want 1", configHookCalls)
	}

	// 5. Repeat apply is idempotent (0 repaired, 1 already_repaired, hook not fired again).
	repeatReq := httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/repair/apply", bytes.NewBufferString(`{}`))
	repeatRec := httptest.NewRecorder()
	migHandler.ApplyPreviousImportRepair(repeatRec, repeatReq)
	if repeatRec.Code != http.StatusOK {
		t.Fatalf("repeat apply status = %d, want 200", repeatRec.Code)
	}
	var repeatRes migration.RepairApplyResult
	_ = json.Unmarshal(repeatRec.Body.Bytes(), &repeatRes)
	if repeatRes.RepairedSets != 0 || repeatRes.AlreadyRepaired != 1 {
		t.Fatalf("unexpected repeatRes: %+v", repeatRes)
	}
	if configHookCalls != 1 {
		t.Errorf("configHookCalls after no-op repeat = %d, want 1", configHookCalls)
	}
}

func TestMigrationHandler_RepairApplyConflict409(t *testing.T) {
	migHandler, _, database, backupRoot, destID := setupRepairHandlerTest(t)
	setName := "ab_20260305_040001"
	writeRepairTestTarGz(t, filepath.Join(backupRoot, setName, "sonarr.tar.gz"))

	// Create colliding unrelated job with default legacy name.
	_, err := database.CreateJob(db.Job{
		Name:            "AppData Backup (Imported)",
		Enabled:         true,
		BackupTypeChain: "full",
		StorageDestID:   destID,
	})
	if err != nil {
		t.Fatal(err)
	}
	jobID, _ := database.CreateJob(db.Job{Name: "sonarr", Enabled: false, BackupTypeChain: "full", StorageDestID: destID})
	runID, _ := database.CreateImportedJobRun(db.JobRun{JobID: jobID, Status: db.JobRunStatusImported, BackupType: "full"}, time.Now().UTC())
	_, _ = database.CreateRestorePoint(db.RestorePoint{
		JobRunID: runID, JobID: jobID, BackupType: "full",
		StoragePath: setName + "/sonarr.tar.gz", Metadata: `{"imported":true}`,
	})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/repair/apply", bytes.NewBufferString(`{"confirm_conflicts":false}`))
	rec := httptest.NewRecorder()
	migHandler.ApplyPreviousImportRepair(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict, got %d: %s", rec.Code, rec.Body.String())
	}

	// Confirming conflicts resolves cleanly with 200.
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/migrations/appdata/repair/apply", bytes.NewBufferString(`{"confirm_conflicts":true}`))
	rec2 := httptest.NewRecorder()
	migHandler.ApplyPreviousImportRepair(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 with confirm_conflicts=true, got %d: %s", rec2.Code, rec2.Body.String())
	}
}

func TestStorageHandler_ScanNoticeAndImportRefusesAppdata(t *testing.T) {
	_, storH, _, backupRoot, destID := setupRepairHandlerTest(t)

	// Seed one ab_* set AND one native Vault backup manifest.
	writeRepairTestTarGz(t, filepath.Join(backupRoot, "ab_20260304_040001", "plex.tar.gz"))
	nativeDir := filepath.Join(backupRoot, "native-job", "1_2026-03-04_040001")
	if err := os.MkdirAll(nativeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nativeDir, "manifest.json"), []byte(`{"version":2,"job_name":"native-job","backup_type":"full","items_done":1}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// POST /api/v1/storage/{id}/scan should return ONLY native-job in backups, plus appdata_migration_required notice.
	scanReq := httptest.NewRequest(http.MethodPost, "/api/v1/storage/1/scan", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "1")
	scanReq = scanReq.WithContext(context.WithValue(scanReq.Context(), chi.RouteCtxKey, rctx))
	scanRec := httptest.NewRecorder()
	storH.Scan(scanRec, scanReq)
	if scanRec.Code != http.StatusOK {
		t.Fatalf("StorageHandler.Scan status = %d, want 200: %s", scanRec.Code, scanRec.Body.String())
	}

	var scanBody struct {
		Backups                  []map[string]any `json:"backups"`
		AppdataMigrationRequired bool             `json:"appdata_migration_required"`
		AppdataSetsFound         int              `json:"appdata_sets_found"`
		MigrationURL             string           `json:"migration_url"`
	}
	if err := json.Unmarshal(scanRec.Body.Bytes(), &scanBody); err != nil {
		t.Fatalf("unmarshal scan body: %v", err)
	}
	if !scanBody.AppdataMigrationRequired || scanBody.AppdataSetsFound != 1 || scanBody.MigrationURL != "/migration" {
		t.Fatalf("expected appdata migration notice, got %+v", scanBody)
	}
	if len(scanBody.Backups) != 1 || scanBody.Backups[0]["job_name"] != "native-job" {
		t.Fatalf("expected only native-job in backups, got %+v", scanBody.Backups)
	}

	// POST /api/v1/storage/{id}/import with an AppData Backup item must return 400 Bad Request.
	impBody := `{"backups":[{"source":"appdata.backup","job_name":"plex","storage_path":"ab_20260304_040001/plex.tar.gz"}]}`
	impReq := httptest.NewRequest(http.MethodPost, "/api/v1/storage/1/import", bytes.NewBufferString(impBody))
	rctx2 := chi.NewRouteContext()
	rctx2.URLParams.Add("id", "1")
	impReq = impReq.WithContext(context.WithValue(impReq.Context(), chi.RouteCtxKey, rctx2))
	impRec := httptest.NewRecorder()
	storH.Import(impRec, impReq)
	if impRec.Code != http.StatusBadRequest {
		t.Fatalf("StorageHandler.Import(appdata) status = %d, want 400: %s", impRec.Code, impRec.Body.String())
	}
	_ = destID
}
