package migration

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

func TestVerifyHelpersEdgeCases(t *testing.T) {
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	tmp := t.TempDir()

	// verifyTarArchive edge cases
	if err := verifyTarArchive(ctx, filepath.Join(tmp, "missing.tar"), "none"); err == nil {
		t.Error("expected error for missing tar")
	}
	garbage := filepath.Join(tmp, "garbage.bin")
	if err := os.WriteFile(garbage, []byte("not a valid archive"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyTarArchive(ctx, garbage, "gzip"); err == nil || !strings.Contains(err.Error(), "open gzip archive") {
		t.Errorf("expected open gzip archive error, got %v", err)
	}
	if err := verifyTarArchive(ctx, garbage, "zstd"); err == nil {
		t.Errorf("expected corrupt zstd error, got nil")
	}
	if err := verifyTarArchive(ctx, garbage, "lz4"); !errors.Is(err, ErrUnsupportedArtifact) {
		t.Errorf("expected ErrUnsupportedArtifact error, got %v", err)
	}
	// Truncated plain tar (<1024 bytes of zeros hits EOF with 0 entries)
	zeroTar := filepath.Join(tmp, "trunc.tar")
	if err := os.WriteFile(zeroTar, make([]byte, 512), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyTarArchive(ctx, zeroTar, "none"); err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Errorf("expected truncated tar error, got %v", err)
	}
	validTar := filepath.Join(tmp, "ok.tar.gz")
	writeTarFixture(t, validTar, "gzip", map[string]string{"a.txt": "hello"})
	if err := verifyTarArchive(canceledCtx, validTar, "gzip"); !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled for tar, got %v", err)
	}

	// verifyZipArchive edge cases
	if err := verifyZipArchive(ctx, garbage); err == nil || !strings.Contains(err.Error(), "corrupt zip") {
		t.Errorf("expected corrupt zip error, got %v", err)
	}
	validZip := filepath.Join(tmp, "ok.zip")
	var zbuf bytes.Buffer
	zw := zip.NewWriter(&zbuf)
	w, err := zw.Create("config/network.cfg")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("USE_DHCP=yes\n"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(validZip, zbuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyZipArchive(ctx, validZip); err != nil {
		t.Errorf("expected valid zip to pass, got %v", err)
	}
	if err := verifyZipArchive(canceledCtx, validZip); !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled for zip, got %v", err)
	}

	// verifyXMLFile edge cases
	if err := verifyXMLFile(ctx, filepath.Join(tmp, "missing.xml")); err == nil {
		t.Error("expected error for missing xml")
	}
	badXML := filepath.Join(tmp, "bad.xml")
	if err := os.WriteFile(badXML, []byte("<Container><unclosed>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyXMLFile(ctx, badXML); err == nil || !strings.Contains(err.Error(), "malformed XML") {
		t.Errorf("expected malformed XML error, got %v", err)
	}
	goodXML := filepath.Join(tmp, "good.xml")
	if err := os.WriteFile(goodXML, []byte("<Container><Name>app</Name></Container>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyXMLFile(ctx, goodXML); err != nil {
		t.Errorf("expected valid XML to pass, got %v", err)
	}
	if err := verifyXMLFile(canceledCtx, goodXML); !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled for xml, got %v", err)
	}

	// verifyJSONFile edge cases
	if err := verifyJSONFile(canceledCtx, goodXML); !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled for json, got %v", err)
	}
	if err := verifyJSONFile(ctx, filepath.Join(tmp, "missing.json")); err == nil {
		t.Error("expected error for missing json")
	}
	badJSON := filepath.Join(tmp, "bad.json")
	if err := os.WriteFile(badJSON, []byte("{bad json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyJSONFile(ctx, badJSON); err == nil || !strings.Contains(err.Error(), "malformed JSON") {
		t.Errorf("expected malformed JSON error, got %v", err)
	}
	bigJSON := filepath.Join(tmp, "big.json")
	if err := os.WriteFile(bigJSON, bytes.Repeat([]byte(" "), int(maxConfigFileBytes)+2), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyJSONFile(ctx, bigJSON); err == nil || !strings.Contains(err.Error(), "safety size limit") {
		t.Errorf("expected oversized JSON error, got %v", err)
	}

	// verifyArtifactFile edge cases
	if _, _, _, _, err := verifyArtifactFile(canceledCtx, validTar, db.MigrationArtifact{}, "", nil); !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled on verifyArtifactFile, got %v", err)
	}
	st, _, avail, _, err := verifyArtifactFile(ctx, filepath.Join(tmp, "nope.tar.gz"), db.MigrationArtifact{}, "", nil)
	if err != nil || st != IntegrityStatusUnavailable || avail {
		t.Errorf("missing file = (%s, %v, %v), want unavailable", st, avail, err)
	}
	symPath := filepath.Join(tmp, "sym.tar.gz")
	if err := os.Symlink(validTar, symPath); err != nil {
		t.Fatal(err)
	}
	st, _, _, _, err = verifyArtifactFile(ctx, symPath, db.MigrationArtifact{}, "", nil)
	if err != nil || st != IntegrityStatusFailed {
		t.Errorf("symlink file = (%s, %v), want failed", st, err)
	}
	subDir := filepath.Join(tmp, "adir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	st, _, _, _, err = verifyArtifactFile(ctx, subDir, db.MigrationArtifact{}, "", nil)
	if err != nil || st != IntegrityStatusFailed {
		t.Errorf("dir artifact = (%s, %v), want failed", st, err)
	}
	st, _, _, _, err = verifyArtifactFile(ctx, validTar, db.MigrationArtifact{ArtifactType: ArtifactTypeContainerArchive, Compression: "gzip"}, strings.Repeat("0", 64), nil)
	if err != nil || st != IntegrityStatusFailed {
		t.Errorf("checksum mismatch = (%s, %v), want failed", st, err)
	}
	// ArtifactTypeChecksums valid & oversized
	csumPath := filepath.Join(tmp, "checksums.sha256")
	if err := os.WriteFile(csumPath, []byte(strings.Repeat("a", 64)+"  app.tar.gz\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, _, _, _, err = verifyArtifactFile(ctx, csumPath, db.MigrationArtifact{ArtifactType: ArtifactTypeChecksums}, "", nil)
	if err != nil || st != IntegrityStatusUnverified {
		t.Errorf("checksums artifact = (%s, %v), want unverified", st, err)
	}
	// Default log artifact
	logPath := filepath.Join(tmp, "backup.log")
	if err := os.WriteFile(logPath, []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, _, _, _, err = verifyArtifactFile(ctx, logPath, db.MigrationArtifact{ArtifactType: ArtifactTypeLog}, "", nil)
	if err != nil || st != IntegrityStatusUnverified {
		t.Errorf("log artifact = (%s, %v), want unverified", st, err)
	}
}

func TestMappingHelperEdgeCases(t *testing.T) {
	if got := defaultProductionJobName("main"); got != "AppData Backup" {
		t.Errorf("defaultProductionJobName(main) = %q", got)
	}
	if got := defaultProductionJobName(""); got != "AppData Backup" {
		t.Errorf("defaultProductionJobName('') = %q", got)
	}
	if got := defaultProductionJobName("extra"); got != "AppData Backup Extra" {
		t.Errorf("defaultProductionJobName(extra) = %q", got)
	}
	if got := defaultProductionDestName("main"); got != "Vault AppData Backups" {
		t.Errorf("defaultProductionDestName(main) = %q", got)
	}
	if got := defaultProductionDestName("extra"); got != "Vault AppData Backups Extra" {
		t.Errorf("defaultProductionDestName(extra) = %q", got)
	}
	if got := deriveDefaultProductionPath("", "main"); got != "/mnt/user/vault-appdata-backups" {
		t.Errorf("deriveDefaultProductionPath empty main = %q", got)
	}
	if got := deriveDefaultProductionPath("", "extra"); got != "/mnt/user/vault-appdata-backups-extra" {
		t.Errorf("deriveDefaultProductionPath empty extra = %q", got)
	}
	if got := deriveDefaultProductionPath("/mnt/user/backups/appdata", "main"); got != "/mnt/user/backups/vault-appdata" {
		t.Errorf("deriveDefaultProductionPath main = %q", got)
	}
	if got := deriveDefaultProductionPath("/mnt/user/backups/appdata", "extra"); got != "/mnt/user/backups/vault-appdata-extra" {
		t.Errorf("deriveDefaultProductionPath extra = %q", got)
	}
	if got := deriveDefaultProductionPath("/", "main"); !strings.Contains(got, "vault-appdata-backups") {
		t.Errorf("deriveDefaultProductionPath root = %q", got)
	}
	merged := mergeUniqueStrings([]string{"a", "", "b", "a"}, []string{"b", "c", " "})
	if len(merged) != 3 {
		t.Errorf("mergeUniqueStrings = %v, want 3 unique items", merged)
	}
}

func TestRepairHelperEdgeCases(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	tmp := t.TempDir()

	// parseOldAppdataStoragePath edge cases
	for _, bad := range []string{"", "   ", "../ab_20260304_040001/a.tar.gz", "singlefile.tar.gz", "notab/a.tar.gz", "ab_20260304_040001/notes.txt"} {
		if _, _, _, ok := parseOldAppdataStoragePath(bad); ok {
			t.Errorf("parseOldAppdataStoragePath(%q) = ok, want false", bad)
		}
	}
	sub, setName, fileName, ok := parseOldAppdataStoragePath(`sub\dir\ab_20260304_040001-failed\tower-flash.zip`)
	if !ok || sub != "sub/dir" || setName != "ab_20260304_040001-failed" || fileName != "tower-flash.zip" {
		t.Errorf("parseOldAppdataStoragePath nested = (%q, %q, %q, %v)", sub, setName, fileName, ok)
	}

	// isAlreadyRepairedAppdataRP branches
	if !isAlreadyRepairedAppdataRP(db.RestorePoint{LegacySource: SourceKindAppdataBackup}, db.Job{}) {
		t.Error("expected LegacySource=appdata.backup to be already repaired")
	}
	if !isAlreadyRepairedAppdataRP(db.RestorePoint{LegacySetID: 5}, db.Job{JobKind: db.JobKindLegacyHistory}) {
		t.Error("expected LegacySetID>0 on legacy history job to be already repaired")
	}
	if isAlreadyRepairedAppdataRP(db.RestorePoint{}, db.Job{}) {
		t.Error("expected plain RP to not be already repaired")
	}

	// indexExistingSessionsByRoot: cancelled session is skipped, active session with empty root is skipped
	cancelledSess, err := database.UpsertMigrationSession(ctx, db.MigrationSession{
		SourceIdentity: "manual:/cancelled",
		SourceKind:     SourceKindManual,
		Status:         SessionStatusCancelled,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.UpsertMigrationSchedule(ctx, db.MigrationSchedule{
		SessionID:   cancelledSess.ID,
		ScheduleKey: "main",
		SourceRoot:  "/mnt/user/cancelled-root",
	}); err != nil {
		t.Fatal(err)
	}
	activeSess, err := database.UpsertMigrationSession(ctx, db.MigrationSession{
		SourceIdentity: "manual:/active",
		SourceKind:     SourceKindManual,
		Status:         SessionStatusDiscovered,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.UpsertMigrationSchedule(ctx, db.MigrationSchedule{
		SessionID:   activeSess.ID,
		ScheduleKey: "main",
		SourceRoot:  "",
	}); err != nil {
		t.Fatal(err)
	}
	svc := NewService(database, WithPluginCandidates(nil))
	idx, err := svc.indexExistingSessionsByRoot(ctx)
	if err != nil || len(idx) != 0 {
		t.Errorf("indexExistingSessionsByRoot = (%v, %v), want empty", idx, err)
	}

	// indexDetectedConfigsByRoot: handles missing, corrupt, valid, and cancelled ctx
	backupRoot := filepath.Join(tmp, "ab-backups")
	if err := os.MkdirAll(filepath.Join(backupRoot, "ab_20260401_030000"), 0o755); err != nil {
		t.Fatal(err)
	}
	goodCfg := filepath.Join(tmp, "good.json")
	cfgBytes, _ := json.Marshal(map[string]any{"destination": backupRoot})
	if err := os.WriteFile(goodCfg, cfgBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	badCfg := filepath.Join(tmp, "bad.json")
	if err := os.WriteFile(badCfg, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	svcCfg := NewService(database, WithPluginCandidates([]PluginCandidate{
		{SourceKind: SourceKindAppdataBackup, ConfigPath: filepath.Join(tmp, "missing.json")},
		{SourceKind: SourceKindAppdataBackup, ConfigPath: badCfg},
		{SourceKind: SourceKindAppdataBackup, ConfigPath: goodCfg},
	}))
	detected := svcCfg.indexDetectedConfigsByRoot(ctx)
	if len(detected) != 1 {
		t.Fatalf("expected 1 detected config root, got %d", len(detected))
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if got := svcCfg.indexDetectedConfigsByRoot(canceledCtx); len(got) != 0 {
		t.Errorf("expected 0 detected configs on cancelled ctx, got %d", len(got))
	}

	// ensureRepairSession via detected config match, then reuse existing session match
	match := detected[cleanOptionalPath(backupRoot)]
	view, schedKey, err := svcCfg.ensureRepairSession(ctx, backupRoot, nil, &match)
	if err != nil || schedKey != "main" {
		t.Fatalf("ensureRepairSession detected = (%v, %q, %v)", view.ID, schedKey, err)
	}
	// ensureRepairLegacyJob creates new legacy job with default names, then reuses it
	schedDB, err := database.GetMigrationSchedule(ctx, view.ID, schedKey)
	if err != nil {
		t.Fatal(err)
	}
	schedDB.Label = ""
	schedDB.ProposedLegacyJobName = ""
	jobID1, jobName1, err := svcCfg.ensureRepairLegacyJob(ctx, view.ID, schedDB, "", "")
	if err != nil || jobID1 <= 0 || jobName1 != "AppData Backup (Legacy)" {
		t.Fatalf("ensureRepairLegacyJob create = (%d, %q, %v)", jobID1, jobName1, err)
	}
	schedDB.LegacyJobID = jobID1
	jobID2, jobName2, err := svcCfg.ensureRepairLegacyJob(ctx, view.ID, schedDB, "", "")
	if err != nil || jobID2 != jobID1 || jobName2 != jobName1 {
		t.Fatalf("ensureRepairLegacyJob reuse = (%d, %q, %v)", jobID2, jobName2, err)
	}
}

func TestImportNameResolutionFallbackBranches(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	svc := NewService(database, WithPluginCandidates(nil))

	// Fill all 50 numbered candidates in planned so timestamp fallback triggers.
	planned := map[string]struct{}{
		"Legacy Job":                 {},
		"Legacy Job (Migration #7)":  {},
		"Legacy Dest":                {},
		"Legacy Dest (Migration #7)": {},
	}
	for i := 2; i <= 50; i++ {
		planned[fmt.Sprintf("Legacy Job (Migration #7 - %d)", i)] = struct{}{}
		planned[fmt.Sprintf("Legacy Dest (Migration #7 - %d)", i)] = struct{}{}
	}

	// Unconfirmed conflict returns ImportConflict; confirmed returns unique timestamp name.
	_, conflict, err := svc.resolveJobName(ctx, 7, "main", "Legacy Job", planned, false)
	if err != nil || conflict == nil {
		t.Fatalf("expected job conflict, got conflict=%+v err=%v", conflict, err)
	}
	resolvedJob, conflict, err := svc.resolveJobName(ctx, 7, "main", "Legacy Job", planned, true)
	if err != nil || conflict != nil || !strings.HasPrefix(resolvedJob, "Legacy Job (Migration #7 - ") {
		t.Fatalf("resolvedJob = (%q, %+v, %v)", resolvedJob, conflict, err)
	}

	_, dConflict, err := svc.resolveStorageName(ctx, 7, "main", "Legacy Dest", planned, false)
	if err != nil || dConflict == nil {
		t.Fatalf("expected dest conflict, got conflict=%+v err=%v", dConflict, err)
	}
	resolvedDest, dConflict, err := svc.resolveStorageName(ctx, 7, "main", "Legacy Dest", planned, true)
	if err != nil || dConflict != nil || !strings.HasPrefix(resolvedDest, "Legacy Dest (Migration #7 - ") {
		t.Fatalf("resolvedDest = (%q, %+v, %v)", resolvedDest, dConflict, err)
	}

	// isArtifactValidForImport branches
	if isArtifactValidForImport(db.MigrationArtifact{Available: false, Supported: true}) {
		t.Error("unavailable artifact should not be valid for import")
	}
	if isArtifactValidForImport(db.MigrationArtifact{Available: true, Supported: false}) {
		t.Error("unsupported artifact should not be valid for import")
	}
	if isArtifactValidForImport(db.MigrationArtifact{Available: true, Supported: true, IntegrityStatus: IntegrityStatusFailed}) {
		t.Error("failed artifact should not be valid for import")
	}
	if !isArtifactValidForImport(db.MigrationArtifact{Available: true, Supported: true, IntegrityStatus: IntegrityStatusVerified}) {
		t.Error("verified artifact should be valid for import")
	}

	// ImportSets validation edge cases: unknown schedule and empty source root.
	sess, err := database.UpsertMigrationSession(ctx, db.MigrationSession{
		SourceIdentity: "manual:/import-edge",
		SourceKind:     SourceKindManual,
		Status:         SessionStatusDiscovered,
	})
	if err != nil {
		t.Fatal(err)
	}
	schedEmpty, err := database.UpsertMigrationSchedule(ctx, db.MigrationSchedule{
		SessionID:   sess.ID,
		ScheduleKey: "main",
		SourceRoot:  "",
		Label:       "",
	})
	if err != nil {
		t.Fatal(err)
	}
	setRec, err := database.UpsertMigrationSet(ctx, db.MigrationSet{
		SessionID:   sess.ID,
		ScheduleKey: "main",
		SetName:     "ab_20260401_030000",
		SetPath:     filepath.Join(t.TempDir(), "ab_20260401_030000"),
		SetState:    SetStateOK,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ImportSets(ctx, sess.ID, ImportRequest{SetIDs: []int64{setRec.ID}}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("expected ErrInvalidInput for empty source root, got %v", err)
	}
	// Unknown schedule on set.
	orphanSet, err := database.UpsertMigrationSet(ctx, db.MigrationSet{
		SessionID:   sess.ID,
		ScheduleKey: "nonexistent",
		SetName:     "ab_20260402_030000",
		SetPath:     filepath.Join(t.TempDir(), "ab_20260402_030000"),
		SetState:    SetStateOK,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ImportSets(ctx, sess.ID, ImportRequest{SetIDs: []int64{orphanSet.ID}}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("expected ErrInvalidInput for unknown schedule, got %v", err)
	}
	// Cancelled context on ImportSets.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := svc.ImportSets(canceledCtx, sess.ID, ImportRequest{SetIDs: []int64{setRec.ID}}); !errors.Is(err, ErrOperationCancelled) {
		t.Errorf("expected ErrOperationCancelled on ImportSets, got %v", err)
	}
	_ = schedEmpty
}

func TestBrowseAndVerifyAdditionalBranches(t *testing.T) {
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	database := openTestDB(t)
	tmp := t.TempDir()
	setDir := filepath.Join(tmp, "ab_20260401_030000")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tarPath := filepath.Join(setDir, "app.tar.gz")
	writeTarFixture(t, tarPath, "gzip", map[string]string{"mnt/user/appdata/app/a.txt": "hello"})

	svc := NewService(database, WithPluginCandidates(nil))
	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "manual", SourcePath: tmp})
	if err != nil {
		t.Fatal(err)
	}
	var artID int64
	for _, st := range sess.Sets {
		for _, a := range st.Artifacts {
			if a.ArtifactName == "app.tar.gz" {
				artID = a.ID
			}
		}
	}

	// Offset beyond entry count returns empty slice.
	res, err := svc.BrowseArtifactContents(ctx, sess.ID, artID, BrowseOptions{Offset: 100, Limit: 10})
	if err != nil || len(res.Entries) != 0 {
		t.Errorf("BrowseArtifactContents offset>len = (%+v, %v)", res, err)
	}
	// Invalid prefix with traversal.
	if _, err := svc.BrowseArtifactContents(ctx, sess.ID, artID, BrowseOptions{Prefix: "../escape"}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("expected ErrInvalidInput for traversal prefix, got %v", err)
	}
	// Artifact belonging to another session -> ErrNotFound.
	otherSess, err := database.UpsertMigrationSession(ctx, db.MigrationSession{
		SourceIdentity: "manual:/other-browse",
		SourceKind:     SourceKindManual,
		Status:         SessionStatusDiscovered,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.BrowseArtifactContents(ctx, otherSess.ID, artID, BrowseOptions{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("expected ErrNotFound for wrong session, got %v", err)
	}
	// Non-regular artifact (directory) -> ErrHostileArchive.
	if err := os.Remove(tarPath); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(tarPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.BrowseArtifactContents(ctx, sess.ID, artID, BrowseOptions{}); !errors.Is(err, ErrHostileArchive) {
		t.Errorf("expected ErrHostileArchive for dir artifact, got %v", err)
	}

	// browseTarArchive defensive error branches.
	if _, err := browseTarArchive(ctx, filepath.Join(tmp, "missing.tar"), "none", false); err == nil {
		t.Error("expected error for missing tar")
	}
	if _, err := browseTarArchive(ctx, setDir, "lz4", false); !errors.Is(err, ErrUnsupportedArtifact) {
		t.Errorf("expected ErrUnsupportedArtifact for lz4, got %v", err)
	}
	validTar := filepath.Join(tmp, "valid.tar.gz")
	writeTarFixture(t, validTar, "gzip", map[string]string{"x.txt": "1"})
	if _, err := browseTarArchive(canceledCtx, validTar, "gzip", false); !errors.Is(err, ErrOperationCancelled) {
		t.Errorf("expected ErrOperationCancelled for cancelled gzip browseTarArchive, got %v", err)
	}
	plainTar := filepath.Join(tmp, "valid.tar")
	writeTarFixture(t, plainTar, "none", map[string]string{"x.txt": "1"})
	if _, err := browseTarArchive(canceledCtx, plainTar, "none", false); !errors.Is(err, ErrOperationCancelled) {
		t.Errorf("expected ErrOperationCancelled for cancelled plain browseTarArchive, got %v", err)
	}

	// verifySingleArtifact with empty prior status and cancelled context.
	svc.verifyConcurrency = 0
	if _, err := svc.verifySingleArtifact(canceledCtx, verifyTarget{
		artifact: db.MigrationArtifact{ID: artID, ArtifactName: "app.tar.gz", IntegrityStatus: ""},
		set:      db.MigrationSet{SetPath: setDir},
	}); !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled on verifySingleArtifact, got %v", err)
	}

	// Closed DB error branches for Cutover, Repair, and GetSession.
	closedDB := openTestDB(t)
	_ = closedDB.Close()
	closedSvc := NewService(closedDB, WithPluginCandidates(nil))
	if _, err := closedSvc.GetCutoverSummary(ctx, 1); err == nil {
		t.Error("expected error from GetCutoverSummary on closed DB")
	}
	if _, err := closedSvc.CompleteSession(ctx, 1, CompleteSessionRequest{Confirmed: true}); err == nil {
		t.Error("expected error from CompleteSession on closed DB")
	}
	if _, err := closedSvc.ScanPreviousImports(ctx); err == nil {
		t.Error("expected error from ScanPreviousImports on closed DB")
	}
	if _, err := closedSvc.GetSession(ctx, 1); err == nil {
		t.Error("expected error from GetSession on closed DB")
	}
	if _, err := closedSvc.ScanPreviousImports(canceledCtx); !errors.Is(err, ErrOperationCancelled) {
		t.Errorf("expected ErrOperationCancelled from ScanPreviousImports, got %v", err)
	}
	if _, err := closedSvc.ApplyPreviousImportRepair(canceledCtx, RepairApplyRequest{}); !errors.Is(err, ErrOperationCancelled) {
		t.Errorf("expected ErrOperationCancelled from ApplyPreviousImportRepair, got %v", err)
	}
}

func TestCutoverPendingReviewGate(t *testing.T) {
	f := setupCutoverFixture(t, false)
	ctx := context.Background()
	// Insert a pending settings review so the settings_reviews gate fails.
	if _, err := f.database.UpsertMigrationReview(ctx, db.MigrationReview{
		SessionID:   f.session.ID,
		ScheduleKey: "main",
		Category:    "hook_script",
		Title:       "Custom hook script requires manual review",
		Resolution:  ReviewResolutionPending,
	}); err != nil {
		t.Fatalf("UpsertMigrationReview: %v", err)
	}
	summary, err := f.svc.GetCutoverSummary(ctx, f.session.ID)
	if err != nil {
		t.Fatalf("GetCutoverSummary: %v", err)
	}
	if summary.ReadyForCutover {
		t.Fatal("expected ReadyForCutover=false with pending reviews")
	}
	revGate := gateByKey(t, summary.Gates, "settings_reviews")
	if revGate.Passed {
		t.Fatalf("expected settings_reviews gate to fail with pending reviews")
	}
}

func TestDiscoveryServiceMappingAdditionalCoverage(t *testing.T) {
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	tmp := t.TempDir()

	// parseChecksumsFile: blank lines, comments, valid entry, and malformed lines.
	csumFile := filepath.Join(tmp, "checksums.sha256")
	csumBody := "\n# comment line\n" + strings.Repeat("a", 64) + "  plex.tar.gz\nnot-a-valid-line\nalso-bad\n"
	if err := os.WriteFile(csumFile, []byte(csumBody), 0o644); err != nil {
		t.Fatal(err)
	}
	sums, warns := parseChecksumsFile(csumFile)
	if len(sums) != 1 || len(warns) == 0 {
		t.Errorf("parseChecksumsFile = (%v, %v), want 1 sum and malformed warning", sums, warns)
	}

	// scanScheduleSource: cancelled ctx, non-ab dir, ab_ regular file, and incomplete set with nested dir.
	if _, _, _, err := scanScheduleSource(canceledCtx, "main", tmp); !errors.Is(err, ErrOperationCancelled) {
		t.Errorf("scanScheduleSource cancelled = %v, want ErrOperationCancelled", err)
	}
	scanRoot := filepath.Join(tmp, "scan-root")
	if err := os.MkdirAll(filepath.Join(scanRoot, "ignored_dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scanRoot, "ab_20260401_030000"), []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	setDir := filepath.Join(scanRoot, "ab_20260402_030000")
	if err := os.MkdirAll(filepath.Join(setDir, "nested-sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	sets, scanWarns, accessible, err := scanScheduleSource(ctx, "main", scanRoot)
	if err != nil || !accessible || len(sets) != 1 || len(scanWarns) == 0 {
		t.Errorf("scanScheduleSource = (sets=%d, warns=%d, accessible=%v, err=%v)", len(sets), len(scanWarns), accessible, err)
	}

	// Service.Discover mode inference (empty Mode with SourcePath -> manual; empty Mode without paths -> auto).
	database := openTestDB(t)
	svc := NewService(database, WithPluginCandidates(nil))
	if _, err := svc.Discover(ctx, DiscoverRequest{SourcePath: scanRoot}); err != nil {
		t.Errorf("Discover inferred manual mode failed: %v", err)
	}
	if _, err := svc.Discover(ctx, DiscoverRequest{}); !errors.Is(err, ErrSourceNotFound) {
		t.Errorf("Discover inferred auto mode with no candidates = %v, want ErrSourceNotFound", err)
	}
	// Auto mode with unreadable/corrupt JSON config.
	badCfg := filepath.Join(tmp, "corrupt.json")
	if err := os.WriteFile(badCfg, []byte("{bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	svcBad := NewService(database, WithPluginCandidates([]PluginCandidate{
		{SourceKind: SourceKindAppdataBackup, ConfigPath: badCfg},
	}))
	if _, err := svcBad.Discover(ctx, DiscoverRequest{Mode: "auto"}); err == nil {
		t.Error("expected error when auto-detected config is corrupt JSON")
	}

	// ReconstructProductionJobs edge cases: 0 schedules, fallback job name & invalid settings summary JSON.
	emptySess, err := database.UpsertMigrationSession(ctx, db.MigrationSession{
		SourceIdentity: "manual:/empty-recon",
		SourceKind:     SourceKindManual,
		Status:         SessionStatusDiscovered,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ReconstructProductionJobs(ctx, emptySess.ID, ReconstructRequest{}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("ReconstructProductionJobs 0 schedules = %v, want ErrInvalidInput", err)
	}
	if _, err := database.UpsertMigrationSchedule(ctx, db.MigrationSchedule{
		SessionID:           emptySess.ID,
		ScheduleKey:         "main",
		SourceRoot:          filepath.Join(tmp, "legacy-src"),
		Label:               "Main",
		SettingsSummaryJSON: "{invalid-json",
		ReviewStatus:        ReviewStatusPending,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ReconstructProductionJobs(canceledCtx, emptySess.ID, ReconstructRequest{}); !errors.Is(err, ErrOperationCancelled) {
		t.Errorf("ReconstructProductionJobs cancelled = %v, want ErrOperationCancelled", err)
	}
	reconRes, err := svc.ReconstructProductionJobs(ctx, emptySess.ID, ReconstructRequest{
		Schedules: []ReconstructScheduleInput{
			{
				ScheduleKey:     "main",
				DestinationPath: filepath.Join(tmp, "prod-dest"),
			},
		},
	})
	if err != nil || len(reconRes.Schedules) != 1 || reconRes.Schedules[0].ProductionJobName != "AppData Backup" {
		t.Errorf("ReconstructProductionJobs fallback = (%+v, %v)", reconRes, err)
	}

	// evaluateScheduleValidation when ReviewStatus != completed with 0 pending reviews.
	schedAfter, err := database.GetMigrationSchedule(ctx, emptySess.ID, "main")
	if err != nil {
		t.Fatal(err)
	}
	schedAfter.ReviewStatus = ReviewStatusPending
	valView, err := svc.evaluateScheduleValidation(ctx, schedAfter, nil, nil)
	if err != nil || valView.Gates[0].Passed || !strings.Contains(valView.Gates[0].Reason, "expected") {
		t.Errorf("evaluateScheduleValidation review status mismatch = (%+v, %v)", valView.Gates, err)
	}

	// openPinnedAlternateDestination error branches.
	if _, _, err := openPinnedAlternateDestination("", "", ""); err == nil {
		t.Errorf("openPinnedAlternateDestination empty = nil, want error")
	}
	if _, _, err := openPinnedAlternateDestination("/etc/passwd", "", ""); err == nil {
		t.Errorf("openPinnedAlternateDestination /etc/passwd = nil, want error")
	}
	if _, _, err := openPinnedAlternateDestination(scanRoot, scanRoot, ""); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("openPinnedAlternateDestination overlap = %v, want ErrInvalidInput", err)
	}

	// isDeniedPluginOrConfigPath with appdata.backup config parent.
	if !isDeniedPluginOrConfigPath("/boot/config/plugins/appdata.backup/sibling.txt", "/boot/config/plugins/appdata.backup/config.json") {
		t.Error("expected sibling under appdata.backup config dir to be denied")
	}

	// In-place & restore cancelled context and closed DB branches.
	if _, err := svc.BuildInPlacePlan(canceledCtx, 1, 1); !errors.Is(err, ErrOperationCancelled) {
		t.Errorf("BuildInPlacePlan cancelled = %v", err)
	}
	if _, err := svc.ApproveInPlacePlan(canceledCtx, 1, 1, ApproveInPlaceRequest{}); !errors.Is(err, ErrOperationCancelled) {
		t.Errorf("ApproveInPlacePlan cancelled = %v", err)
	}
	if _, err := svc.ExecuteInPlaceRestore(canceledCtx, 1, 1, ExecuteInPlaceRequest{}); !errors.Is(err, ErrOperationCancelled) {
		t.Errorf("ExecuteInPlaceRestore cancelled = %v", err)
	}
	if _, err := svc.RestoreArtifact(canceledCtx, 1, 1, RestoreArtifactRequest{}); !errors.Is(err, ErrOperationCancelled) {
		t.Errorf("RestoreArtifact cancelled = %v", err)
	}
	if _, _, err := extractTarToPinnedTargetRoots(canceledCtx, bytes.NewReader(nil), "none", ArtifactTypeContainerArchive, newPinnedTargetRootSet(tmp, inPlacePolicy{})); !errors.Is(err, ErrOperationCancelled) {
		t.Errorf("extractTarToPinnedTargetRoots cancelled = %v", err)
	}
	var zbuf bytes.Buffer
	zw := zip.NewWriter(&zbuf)
	if w, err := zw.Create("a.txt"); err == nil {
		_, _ = w.Write([]byte("hi"))
	}
	_ = zw.Close()
	zPath := filepath.Join(tmp, "x.zip")
	if err := os.WriteFile(zPath, zbuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := extractZipToRoot(canceledCtx, zPath, nil, false); !errors.Is(err, ErrOperationCancelled) {
		t.Errorf("extractZipToRoot cancelled = %v", err)
	}
	if _, _, err := extractTarToRoot(canceledCtx, filepath.Join(tmp, "x.tar"), "none", false, nil, false); err == nil {
		t.Error("extractTarToRoot missing = nil, want error")
	}
	if _, _, err := copyTemplateToRoot(ctx, filepath.Join(tmp, "missing.xml"), "../bad.xml", nil, false); !errors.Is(err, ErrHostileArchive) {
		t.Errorf("copyTemplateToRoot unsafe = %v, want ErrHostileArchive", err)
	}
	if _, _, err := copyTemplateToRoot(ctx, filepath.Join(tmp, "missing.xml"), "my-app.xml", nil, false); err == nil {
		t.Error("copyTemplateToRoot missing = nil, want error")
	}
	if _, err := ValidateLocalPath("relative/path"); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("ValidateLocalPath relative = %v", err)
	}
	if _, err := ValidateLocalPath("/mnt/user/\x00bad"); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("ValidateLocalPath control char = %v", err)
	}
	if isOldAppdataRestorePoint(db.RestorePoint{LegacySource: SourceKindAppdataBackup}) {
		t.Error("already-legacy RP should not be classified as old appdata RP")
	}
	if !isOldAppdataRestorePoint(db.RestorePoint{Metadata: `{"source":"appdata.backup"}`}) {
		t.Error("RP with metadata source=appdata.backup should be classified as old appdata RP")
	}
	if _, err := hashFileWithContext(ctx, filepath.Join(tmp, "does-not-exist")); err == nil {
		t.Error("hashFileWithContext missing = nil, want error")
	}
	if _, err := svc.Detect(canceledCtx); !errors.Is(err, ErrOperationCancelled) {
		t.Errorf("Detect cancelled = %v", err)
	}

	// Closed DB branches on ListSessions, CancelOperation, RefreshSession, ResolveReview, UnlockSchedule, ValidateSchedule.
	closedDB := openTestDB(t)
	_ = closedDB.Close()
	closedSvc := NewService(closedDB, WithPluginCandidates(nil))
	if _, err := closedSvc.ListSessions(ctx); err == nil {
		t.Error("expected error from ListSessions on closed DB")
	}
	if _, err := closedSvc.CancelOperation(ctx, 1); err == nil {
		t.Error("expected error from CancelOperation on closed DB")
	}
	if _, err := closedSvc.RefreshSession(ctx, 1); err == nil {
		t.Error("expected error from RefreshSession on closed DB")
	}
	if _, err := closedSvc.ResolveReview(ctx, 1, 1, ResolveReviewRequest{Resolution: ReviewResolutionAccepted}); err == nil {
		t.Error("expected error from ResolveReview on closed DB")
	}
	if _, err := closedSvc.UnlockSchedule(ctx, 1, "main", UnlockScheduleRequest{}); err == nil {
		t.Error("expected error from UnlockSchedule on closed DB")
	}
	if _, err := closedSvc.ValidateSchedule(ctx, 1, "main", ValidateScheduleRequest{}); err == nil {
		t.Error("expected error from ValidateSchedule on closed DB")
	}
	if _, err := closedSvc.ImportSets(ctx, 1, ImportRequest{}); err == nil {
		t.Error("expected error from ImportSets on closed DB")
	}
	if _, err := closedSvc.ReconstructProductionJobs(ctx, 1, ReconstructRequest{}); err == nil {
		t.Error("expected error from ReconstructProductionJobs on closed DB")
	}
	if _, err := closedSvc.BuildInPlacePlan(ctx, 1, 1); err == nil {
		t.Error("expected error from BuildInPlacePlan on closed DB")
	}
	if _, err := closedSvc.ExecuteInPlaceRestore(ctx, 1, 1, ExecuteInPlaceRequest{ApprovalID: 1}); err == nil {
		t.Error("expected error from ExecuteInPlaceRestore on closed DB")
	}
	if _, err := closedSvc.RestoreArtifact(ctx, 1, 1, RestoreArtifactRequest{DestinationPath: filepath.Join(tmp, "out")}); err == nil {
		t.Error("expected error from RestoreArtifact on closed DB")
	}
	if _, err := closedSvc.BrowseArtifactContents(ctx, 1, 1, BrowseOptions{}); err == nil {
		t.Error("expected error from BrowseArtifactContents on closed DB")
	}
	if _, err := closedSvc.VerifySession(ctx, 1, VerifyRequest{}); err == nil {
		t.Error("expected error from VerifySession on closed DB")
	}
}

func TestMigrationCoverageTopUp(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	// 1. scanScheduleSource edge cases: empty root, missing root, regular file root, multiple sets + symlink.
	if _, warns, ok, err := scanScheduleSource(ctx, "main", ""); err != nil || ok || len(warns) == 0 {
		t.Errorf("scanScheduleSource empty = (%v, %v, %v)", warns, ok, err)
	}
	if _, warns, ok, err := scanScheduleSource(ctx, "main", filepath.Join(tmp, "no-such-dir")); err != nil || ok || len(warns) == 0 {
		t.Errorf("scanScheduleSource missing = (%v, %v, %v)", warns, ok, err)
	}
	regFile := filepath.Join(tmp, "not-a-dir.txt")
	if err := os.WriteFile(regFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, warns, ok, err := scanScheduleSource(ctx, "main", regFile); err != nil || ok || len(warns) == 0 {
		t.Errorf("scanScheduleSource file = (%v, %v, %v)", warns, ok, err)
	}
	multiRoot := filepath.Join(tmp, "multi")
	for _, name := range []string{"ab_20260401_010000", "ab_20260402_020000"} {
		d := filepath.Join(multiRoot, name)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		writeTarFixture(t, filepath.Join(d, "app.tar.gz"), "gzip", map[string]string{"a.txt": "1"})
	}
	if err := os.Symlink(filepath.Join(multiRoot, "ab_20260401_010000"), filepath.Join(multiRoot, "ab_20260403_030000")); err != nil {
		t.Fatal(err)
	}
	sets, warns, ok, err := scanScheduleSource(ctx, "main", multiRoot)
	if err != nil || !ok || len(sets) != 2 || len(warns) == 0 {
		t.Errorf("scanScheduleSource multi = (sets=%d, warns=%d, ok=%v, err=%v)", len(sets), len(warns), ok, err)
	}

	// 2. VerifySession with verifyConcurrency = 0 defaults to defaultVerifyConcurrency.
	database := openTestDB(t)
	svc := NewService(database, WithPluginCandidates(nil))
	svc.verifyConcurrency = 0
	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "manual", SourcePath: multiRoot})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.VerifySession(ctx, sess.ID, VerifyRequest{}); err != nil {
		t.Fatalf("VerifySession default concurrency: %v", err)
	}

	// 3. RestoreArtifact with IntegrityStatusFailed and empty IntegrityError.
	artID := sess.Sets[0].Artifacts[0].ID
	if err := database.UpdateMigrationArtifactIntegrity(ctx, artID, IntegrityStatusFailed, "", true, nil, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RestoreArtifact(ctx, sess.ID, artID, RestoreArtifactRequest{
		DestinationPath: filepath.Join(tmp, "restore-out"),
	}); !errors.Is(err, ErrIntegrityFailed) {
		t.Errorf("RestoreArtifact failed integrity = %v, want ErrIntegrityFailed", err)
	}

	// 4. ScanPreviousImports counts already-repaired legacy RPs.
	importRes, err := svc.ImportSets(ctx, sess.ID, ImportRequest{SetIDs: []int64{sess.Sets[0].ID}})
	if err != nil || len(importRes.ImportedRestorePoints) == 0 {
		t.Fatalf("ImportSets: res=%+v err=%v", importRes, err)
	}
	scanRes, err := svc.ScanPreviousImports(ctx)
	if err != nil || scanRes.AlreadyRepairedCount < 1 {
		t.Errorf("ScanPreviousImports already repaired = (%+v, %v)", scanRes, err)
	}

	// 5. ReconstructProductionJobs with two schedules sharing a newly planned destination name.
	twoCfgPath := filepath.Join(tmp, "two-sched.json")
	extraRoot := filepath.Join(tmp, "extra-root")
	if err := os.MkdirAll(extraRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	twoCfg, _ := json.Marshal(map[string]any{
		"destination":          multiRoot,
		"extraScheduleEnabled": "yes",
		"extraDestination":     extraRoot,
	})
	if err := os.WriteFile(twoCfgPath, twoCfg, 0o644); err != nil {
		t.Fatal(err)
	}
	sessTwo, err := svc.Discover(ctx, DiscoverRequest{Mode: "manual", ConfigPath: twoCfgPath})
	if err != nil {
		t.Fatal(err)
	}
	sharedDestPath := filepath.Join(tmp, "shared-prod-dest")
	if _, err := svc.ReconstructProductionJobs(ctx, sessTwo.ID, ReconstructRequest{
		Schedules: []ReconstructScheduleInput{
			{ScheduleKey: "main", ProductionJobName: "Prod Main", DestinationName: "Shared Prod Dest", DestinationPath: sharedDestPath},
			{ScheduleKey: "extra", ProductionJobName: "Prod Extra", DestinationName: "Shared Prod Dest", DestinationPath: sharedDestPath},
		},
	}); err != nil {
		t.Errorf("ReconstructProductionJobs shared new dest: %v", err)
	}

	// 6. planNewDestination conflict and config-parsing branches.
	claimed := map[string]string{}
	existingDests := map[string]db.StorageDestination{
		"taken dest": {ID: 99, Name: "Taken Dest"},
	}
	_, pConflicts := planNewDestination(
		plannedSchedule{},
		db.MigrationSchedule{ScheduleKey: "main", SourceRoot: multiRoot},
		ReconstructScheduleInput{DestinationName: "S3 Dest", DestinationType: "s3", DestinationConfig: ""},
		existingDests, nil, claimed, []string{multiRoot}, nil,
	)
	if len(pConflicts) == 0 {
		t.Error("expected conflict for s3 destination with empty config")
	}
	_, pConflicts2 := planNewDestination(
		plannedSchedule{},
		db.MigrationSchedule{ScheduleKey: "extra", SourceRoot: extraRoot},
		ReconstructScheduleInput{DestinationName: "Taken Dest", DestinationType: "local", DestinationConfig: fmt.Sprintf(`{"path":%q}`, filepath.Join(tmp, "json-dest"))},
		existingDests, nil, claimed, []string{multiRoot}, nil,
	)
	if len(pConflicts2) == 0 {
		t.Error("expected conflict for existing destination name")
	}
	claimed["dup name"] = filepath.Join(tmp, "path-a")
	_, pConflicts3 := planNewDestination(
		plannedSchedule{},
		db.MigrationSchedule{ScheduleKey: "extra", SourceRoot: extraRoot},
		ReconstructScheduleInput{DestinationName: "Dup Name", DestinationPath: filepath.Join(tmp, "path-b")},
		existingDests, nil, claimed, []string{multiRoot}, nil,
	)
	if len(pConflicts3) == 0 {
		t.Error("expected conflict for duplicate destination name pointing to different paths")
	}
	_, pConflicts4 := planNewDestination(
		plannedSchedule{},
		db.MigrationSchedule{ScheduleKey: "extra", SourceRoot: extraRoot},
		ReconstructScheduleInput{},
		existingDests, nil, map[string]string{}, []string{multiRoot}, nil,
	)
	if len(pConflicts4) != 0 {
		t.Errorf("expected default extra destination to plan cleanly, got %+v", pConflicts4)
	}
	_, pConflicts5 := planNewDestination(
		plannedSchedule{},
		db.MigrationSchedule{ScheduleKey: "main", SourceRoot: multiRoot},
		ReconstructScheduleInput{DestinationName: "Overlap", DestinationPath: multiRoot},
		existingDests, nil, map[string]string{}, []string{multiRoot}, nil,
	)
	if len(pConflicts5) == 0 {
		t.Error("expected conflict for destination overlapping legacy root")
	}
	if !isDeniedPluginOrConfigPath("/mnt/user/custom/cfg.json", "/mnt/user/custom/cfg.json") {
		t.Error("expected exact configPath denied")
	}

	// 8. Additional coverage: syncSessionInventory cancelled, ensureRepairSession existing match, corrupt tar stream.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := svc.syncSessionInventory(canceledCtx, db.MigrationSession{ID: sess.ID}, []ScheduleSettingsSummary{{ScheduleKey: "main"}}, nil); !errors.Is(err, ErrOperationCancelled) {
		t.Errorf("syncSessionInventory cancelled = %v", err)
	}
	sessDB, err := database.GetMigrationSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	schedDB, err := database.GetMigrationSchedule(ctx, sess.ID, "main")
	if err != nil {
		t.Fatal(err)
	}
	if _, key, err := svc.ensureRepairSession(ctx, multiRoot, &existingSessionMatch{session: sessDB, schedule: schedDB}, nil); err != nil || key != "main" {
		t.Errorf("ensureRepairSession existing = (%q, %v)", key, err)
	}
	corruptTar := filepath.Join(tmp, "corrupt.tar")
	if err := os.WriteFile(corruptTar, bytes.Repeat([]byte("X"), 2048), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyTarArchive(ctx, corruptTar, "none"); err == nil {
		t.Error("expected corrupt tar error")
	}
	if _, err := browseTarArchive(ctx, corruptTar, "none", false); err == nil {
		t.Error("expected browseTarArchive error on corrupt tar")
	}
	if _, _, err := extractTarToRoot(ctx, corruptTar, "none", false, nil, false); err == nil {
		t.Error("expected extractTarToRoot error on corrupt tar")
	}

	// 7. ValidateSchedule & UnlockSchedule defensive input checks.
	zeroID := int64(0)
	if _, err := svc.ValidateSchedule(ctx, sessTwo.ID, "main", ValidateScheduleRequest{RestoreRunID: &zeroID}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("ValidateSchedule RestoreRunID=0 = %v, want ErrInvalidInput", err)
	}
	confirmTrue := true
	if _, err := svc.ValidateSchedule(ctx, sessTwo.ID, "main", ValidateScheduleRequest{ConfirmAppHealth: &confirmTrue}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("ValidateSchedule ConfirmAppHealth with unchecked items = %v, want ErrInvalidInput", err)
	}
	if _, err := svc.UnlockSchedule(ctx, sess.ID, "main", UnlockScheduleRequest{}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("UnlockSchedule without production job = %v, want ErrInvalidInput", err)
	}
}
