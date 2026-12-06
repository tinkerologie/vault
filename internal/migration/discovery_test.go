package migration

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestAutoDetectDiscoverInventoryImmutabilityAndRedaction(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	fx := buildUpstreamFixture(t)

	beforeSnapshot := snapshotTree(t, fx.RootDir)

	svc := NewService(database, WithPluginCandidates([]PluginCandidate{
		{SourceKind: SourceKindAppdataBackup, ConfigPath: fx.ConfigPath},
	}))

	// 1. Detect finds the installation without mutating DB or files.
	det, err := svc.Detect(ctx)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if !det.Detected || len(det.Sources) != 1 {
		t.Fatalf("expected 1 detected source, got %+v", det)
	}
	if !det.Sources[0].Readable || len(det.Sources[0].Schedules) != 2 {
		t.Fatalf("expected readable source with 2 schedules, got %+v", det.Sources[0])
	}

	// 2. Discover creates a persistent MigrationSession with full inventory.
	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover auto: %v", err)
	}
	if sess.ID == 0 || sess.SourceKind != SourceKindAppdataBackup {
		t.Fatalf("unexpected session metadata: %+v", sess)
	}
	if len(sess.Schedules) != 2 {
		t.Fatalf("expected 2 schedules (main + extra), got %d", len(sess.Schedules))
	}
	if len(sess.Sets) != 4 {
		t.Fatalf("expected 4 sets (ok, failed, incomplete, flash_only), got %d", len(sess.Sets))
	}
	if sess.Summary.SetsOK != 1 || sess.Summary.SetsFailed != 1 || sess.Summary.SetsIncomplete != 1 || sess.Summary.SetsFlashOnly != 1 {
		t.Fatalf("unexpected set state summary: %+v", sess.Summary)
	}
	if sess.Summary.ContainerArchives != 6 { // 3 in ok + 1 missing in ok + 1 in failed + 1 in incomplete
		t.Fatalf("expected 6 container archive entries (including missing checksum entry), got %d", sess.Summary.ContainerArchives)
	}
	if sess.Summary.Templates != 1 || sess.Summary.ExtraFiles != 1 || sess.Summary.VMMetadata != 1 || sess.Summary.FlashBackups != 2 {
		t.Fatalf("unexpected artifact type summary: %+v", sess.Summary)
	}
	if sess.Summary.UnsupportedCount != 1 {
		t.Fatalf("expected 1 unsupported/unknown artifact, got %d", sess.Summary.UnsupportedCount)
	}

	// Verify OK set artifacts have explicit types, compression, and expected SHA-256.
	var okSet *SetView
	for i := range sess.Sets {
		if sess.Sets[i].SetName == "ab_20261206_153052" {
			okSet = &sess.Sets[i]
			break
		}
	}
	if okSet == nil {
		t.Fatalf("missing ok set ab_20261206_153052")
	}
	if okSet.OriginalTimestamp == nil {
		t.Fatalf("expected OriginalTimestamp to be populated")
	}
	byName := make(map[string]ArtifactView, len(okSet.Artifacts))
	for _, a := range okSet.Artifacts {
		byName[a.ArtifactName] = a
	}
	if a := byName["mosquitto.tar"]; a.ArtifactType != ArtifactTypeContainerArchive || a.Compression != "none" || a.ContainerName != "mosquitto" || a.SHA256Expected == "" {
		t.Fatalf("unexpected mosquitto.tar artifact: %+v", a)
	}
	if a := byName["grafana.tar.gz"]; a.ArtifactType != ArtifactTypeContainerArchive || a.Compression != "gzip" || a.SHA256Expected == "" {
		t.Fatalf("unexpected grafana.tar.gz artifact: %+v", a)
	}
	if a := byName["postgres.tar.zst"]; a.ArtifactType != ArtifactTypeContainerArchive || a.Compression != "zstd" || a.SHA256Expected == "" {
		t.Fatalf("unexpected postgres.tar.zst artifact: %+v", a)
	}
	if a := byName["extra_files.tar.gz"]; a.ArtifactType != ArtifactTypeExtraFiles || a.Compression != "gzip" {
		t.Fatalf("unexpected extra_files.tar.gz artifact: %+v", a)
	}
	if a := byName["vm_meta.tgz"]; a.ArtifactType != ArtifactTypeVMMetadata || a.Compression != "gzip" {
		t.Fatalf("unexpected vm_meta.tgz artifact: %+v", a)
	}
	if a := byName["my-grafana.xml"]; a.ArtifactType != ArtifactTypeTemplate {
		t.Fatalf("unexpected template artifact: %+v", a)
	}
	if a := byName["my-romm.xml.bak-20261121"]; a.ArtifactType != ArtifactTypeUnknown || a.Supported {
		t.Fatalf("expected unknown unsupported artifact, got %+v", a)
	}
	if a := byName["missing_container.tar.gz"]; a.Available || a.IntegrityStatus != IntegrityStatusMissing {
		t.Fatalf("expected missing checksum-listed artifact to be flagged unavailable/missing, got %+v", a)
	}

	// 3. Idempotent resume: discovering again returns the exact same session, set, and artifact IDs.
	sess2, err := svc.Discover(ctx, DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover auto (second call): %v", err)
	}
	if sess2.ID != sess.ID || sess2.SourceIdentity != sess.SourceIdentity {
		t.Fatalf("expected idempotent resume, got ID %d vs %d", sess2.ID, sess.ID)
	}
	if len(sess2.Sets) != len(sess.Sets) || sess2.Sets[0].ID != sess.Sets[0].ID {
		t.Fatalf("expected stable set IDs across resume")
	}

	// 4. Security check: hook script paths and unknown secret config values MUST NEVER appear in serialized session or DB.
	sessJSON, _ := json.Marshal(sess)
	if strings.Contains(string(sessJSON), fx.HookSecret) || strings.Contains(string(sessJSON), "post_secret_hook") || strings.Contains(string(sessJSON), fx.ConfigSecret) {
		t.Fatalf("sensitive hook path or unknown secret leaked into session view!")
	}
	// Verify hook slot names ARE recorded (boolean/redacted presence).
	if len(sess.Schedules[0].SettingsSummary.ConfiguredHookSlots) != 2 {
		t.Fatalf("expected 2 configured hook slots on main schedule, got %+v", sess.Schedules[0].SettingsSummary.ConfiguredHookSlots)
	}

	// 5. Read-only immutability: every single file under fx.RootDir is byte-for-byte identical.
	afterSnapshot := snapshotTree(t, fx.RootDir)
	if !reflect.DeepEqual(beforeSnapshot, afterSnapshot) {
		t.Fatalf("source files changed during discovery!\nbefore=%v\nafter=%v", beforeSnapshot, afterSnapshot)
	}
}

func TestManualDiscoveryValidationAndSourceLossRecovery(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	fx := buildUpstreamFixture(t)
	svc := NewService(database)

	// Invalid manual paths rejected cleanly.
	invalidReqs := []DiscoverRequest{
		{Mode: "manual"},
		{Mode: "manual", SourcePath: "relative/path"},
		{Mode: "manual", SourcePath: "/mnt/user/../etc"},
		{Mode: "manual", SourcePath: "/mnt/user/\x00bad"},
		{Mode: "manual", SourcePath: filepath.Join(fx.RootDir, "does-not-exist")},
		{Mode: "manual", ConfigPath: fx.MainDest}, // directory instead of file
		{Mode: "invalid-mode"},
	}
	for _, req := range invalidReqs {
		if _, err := svc.Discover(ctx, req); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("Discover(%+v): expected ErrInvalidInput, got %v", req, err)
		}
	}

	// Symlink config / source rejected.
	linkPath := filepath.Join(t.TempDir(), "link.json")
	if err := os.Symlink(fx.ConfigPath, linkPath); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Discover(ctx, DiscoverRequest{Mode: "manual", ConfigPath: linkPath}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for symlink config, got %v", err)
	}

	// Manual discovery by source directory only (recovered installation without plugin config).
	sess, err := svc.Discover(ctx, DiscoverRequest{
		Mode:       "manual",
		SourcePath: fx.MainDest,
	})
	if err != nil {
		t.Fatalf("Discover manual source_path: %v", err)
	}
	if sess.SourceKind != SourceKindManual || len(sess.Sets) != 3 {
		t.Fatalf("unexpected manual session: %+v", sess)
	}

	// Simulate source loss (rename directory temporarily), then refresh.
	hiddenDest := fx.MainDest + ".offline"
	if err := os.Rename(fx.MainDest, hiddenDest); err != nil {
		t.Fatal(err)
	}
	lostSess, err := svc.RefreshSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("RefreshSession during source loss: %v", err)
	}
	if lostSess.Status != SessionStatusSourceUnavailable || !lostSess.NeedsAttention {
		t.Fatalf("expected source_unavailable & needs_attention, got %s / %v", lostSess.Status, lostSess.NeedsAttention)
	}
	if len(lostSess.Sets) != 3 || lostSess.Summary.SetsUnavailable != 3 {
		t.Fatalf("expected all 3 sets preserved as unavailable, got len=%d unavailable=%d", len(lostSess.Sets), lostSess.Summary.SetsUnavailable)
	}

	// Restore source and refresh again: sets recover with the same IDs.
	if err := os.Rename(hiddenDest, fx.MainDest); err != nil {
		t.Fatal(err)
	}
	recoveredSess, err := svc.RefreshSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("RefreshSession after reconnect: %v", err)
	}
	if recoveredSess.Summary.SetsUnavailable != 0 || len(recoveredSess.Sets) != 3 {
		t.Fatalf("expected sets recovered, got %+v", recoveredSess.Summary)
	}

	// ListSessions & GetSession & CancelOperation.
	list, err := svc.ListSessions(ctx)
	if err != nil || len(list) != 1 || list[0].ID != sess.ID {
		t.Fatalf("ListSessions: %v %+v", err, list)
	}
	got, err := svc.GetSession(ctx, sess.ID)
	if err != nil || got.ID != sess.ID {
		t.Fatalf("GetSession: %v", err)
	}
	if _, err := svc.GetSession(ctx, 99999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	cancelled, err := svc.CancelOperation(ctx, sess.ID)
	if err != nil || cancelled {
		t.Fatalf("CancelOperation idle: expected false,nil got %v,%v", cancelled, err)
	}
	if _, err := svc.CancelOperation(ctx, 99999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound on cancel unknown session, got %v", err)
	}
}

func TestAutoDiscoverNotFoundAndCancellation(t *testing.T) {
	database := openTestDB(t)
	svc := NewService(database, WithPluginCandidates([]PluginCandidate{
		{SourceKind: SourceKindAppdataBackup, ConfigPath: filepath.Join(t.TempDir(), "missing.json")},
	}))

	det, err := svc.Detect(context.Background())
	if err != nil || det.Detected {
		t.Fatalf("expected undetected, got %+v err=%v", det, err)
	}
	if _, err := svc.Discover(context.Background(), DiscoverRequest{Mode: "auto"}); !errors.Is(err, ErrSourceNotFound) {
		t.Fatalf("expected ErrSourceNotFound, got %v", err)
	}

	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := svc.Detect(cancelCtx); !errors.Is(err, ErrOperationCancelled) {
		t.Fatalf("expected ErrOperationCancelled on Detect, got %v", err)
	}
	if _, err := svc.Discover(cancelCtx, DiscoverRequest{Mode: "auto"}); !errors.Is(err, ErrOperationCancelled) {
		t.Fatalf("expected ErrOperationCancelled on Discover, got %v", err)
	}
}

func TestConfigAndDiscoveryEdgeCases(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)

	// 1. Config parsing edge cases: settingsVersion 2, missing dest, duplicate extra dest,
	// dcron syntax, float/empty flexInt, extraGlobalExclusionsOwn, inherited extra hooks.
	rawCfg := `{
		"settingsVersion": 2,
		"destination": "",
		"backupFrequency": "custom",
		"backupFrequencyCustom": "0 4 * * * FREQ=1d",
		"keepDaily": 5.0,
		"keepWeekly": "",
		"allowedSources": null,
		"preRunScript": "/secret/main.sh",
		"extraSchedule": "yes",
		"extraDestination": "",
		"extraGlobalExclusionsOwn": "yes",
		"extraGlobalExclusions": ["*.bak"],
		"extraScripts": ""
	}`
	parsed, err := ParseConfigBytes([]byte(rawCfg))
	if err != nil {
		t.Fatalf("ParseConfigBytes: %v", err)
	}
	if parsed.SettingsVersion != 2 || len(parsed.Schedules) != 2 {
		t.Fatalf("unexpected parsed config: %+v", parsed)
	}
	if len(parsed.Schedules[1].ConfiguredHookSlots) != 1 || parsed.Schedules[1].ConfiguredHookSlots[0] != "preRunScript" {
		t.Fatalf("expected extra schedule to inherit main hook slot, got %+v", parsed.Schedules[1].ConfiguredHookSlots)
	}

	// Duplicate destination warning.
	dupCfg := `{"settingsVersion":3,"destination":"/mnt/user/ab","extraSchedule":"yes","extraDestination":"/mnt/user/ab"}`
	parsedDup, err := ParseConfigBytes([]byte(dupCfg))
	if err != nil {
		t.Fatalf("ParseConfigBytes dup: %v", err)
	}
	foundDup := false
	for _, w := range parsedDup.Warnings {
		if w.Code == "duplicate_destination" {
			foundDup = true
		}
	}
	if !foundDup {
		t.Fatalf("expected duplicate_destination warning, got %+v", parsedDup.Warnings)
	}

	// Invalid JSON and invalid flexInt.
	if _, err := ParseConfigBytes([]byte("{bad")); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for invalid JSON, got %v", err)
	}
	if _, err := ParseConfigBytes([]byte(`{"keepDaily":"not-a-number"}`)); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for invalid flexInt, got %v", err)
	}

	// 2. Empty source directory (no_sets_found) and special set entries (symlink, subdir,
	// extra_files.tar / .tar.zst, symlink checksums.sha256).
	emptyDir := t.TempDir()
	svc := NewService(database)
	emptySess, err := svc.Discover(ctx, DiscoverRequest{Mode: "manual", SourcePath: emptyDir})
	if err != nil {
		t.Fatalf("Discover empty dir: %v", err)
	}
	if len(emptySess.Sets) != 0 || len(emptySess.Warnings) == 0 {
		t.Fatalf("expected 0 sets with no_sets_found warning, got %+v", emptySess)
	}

	// Set with symlink, subdirectory, extra_files.tar, extra_files.tar.zst, and symlink checksums.sha256.
	edgeRoot := t.TempDir()
	setDir := filepath.Join(edgeRoot, "ab_20261206_120000")
	if err := os.MkdirAll(filepath.Join(setDir, "nested_dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "backup.log"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTarFixture(t, filepath.Join(setDir, "extra_files.tar"), "none", map[string]string{"/a": "1"})
	writeTarFixture(t, filepath.Join(setDir, "extra_files.tar.zst"), "zstd", map[string]string{"/b": "2"})
	if err := os.Symlink("/etc/passwd", filepath.Join(setDir, "evil_link.tar.gz")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(setDir, "checksums.sha256")); err != nil {
		t.Fatal(err)
	}
	edgeSess, err := svc.Discover(ctx, DiscoverRequest{Mode: "manual", SourcePath: edgeRoot})
	if err != nil {
		t.Fatalf("Discover edgeRoot: %v", err)
	}
	if len(edgeSess.Sets) != 1 || edgeSess.Summary.ExtraFiles != 2 || edgeSess.Summary.UnsupportedCount < 2 {
		t.Fatalf("unexpected edge summary: %+v", edgeSess.Summary)
	}

	// 3. Manual discovery with config_path + source_path override, then remove config_path and refresh.
	fx := buildUpstreamFixture(t)
	manualBoth, err := svc.Discover(ctx, DiscoverRequest{
		Mode:       "manual",
		ConfigPath: fx.ConfigPath,
		SourcePath: fx.MainDest,
	})
	if err != nil {
		t.Fatalf("Discover manual both: %v", err)
	}
	if err := os.Remove(fx.ConfigPath); err != nil {
		t.Fatal(err)
	}
	refreshed, err := svc.RefreshSession(ctx, manualBoth.ID)
	if err != nil {
		t.Fatalf("RefreshSession with missing config: %v", err)
	}
	if !refreshed.NeedsAttention || len(refreshed.Sets) == 0 {
		t.Fatalf("expected needs_attention with retained sets when config disappears, got %+v", refreshed)
	}
}

func TestAdditionalEdgeCoverage(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	tmp := t.TempDir()

	// ParseConfigFile error branches: missing, directory, symlink, oversized.
	if _, err := ParseConfigFile(filepath.Join(tmp, "missing.json")); err == nil {
		t.Fatal("expected error for missing config file")
	}
	if _, err := ParseConfigFile(tmp); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for dir config, got %v", err)
	}
	bigCfg := filepath.Join(tmp, "big.json")
	if err := os.WriteFile(bigCfg, make([]byte, maxConfigFileBytes+10), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseConfigFile(bigCfg); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for oversized config, got %v", err)
	}
	linkCfg := filepath.Join(tmp, "link.json")
	if err := os.Symlink(bigCfg, linkCfg); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseConfigFile(linkCfg); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for symlink config, got %v", err)
	}

	// ValidateSourceDir error branches: file instead of dir, symlink.
	plainFile := filepath.Join(tmp, "plain.txt")
	if err := os.WriteFile(plainFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateSourceDir(plainFile); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for file source, got %v", err)
	}
	linkDir := filepath.Join(tmp, "linkdir")
	if err := os.Symlink(tmp, linkDir); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateSourceDir(linkDir); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for symlink source, got %v", err)
	}

	// Oversized checksums.sha256 warning.
	oversizedSet := filepath.Join(tmp, "oversized_root", "ab_20261206_111111")
	if err := os.MkdirAll(oversizedSet, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oversizedSet, "backup.log"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oversizedSet, "checksums.sha256"), make([]byte, maxChecksumsFileBytes+10), 0o644); err != nil {
		t.Fatal(err)
	}
	// Also a file matching set naming that is not a directory.
	if err := os.WriteFile(filepath.Join(tmp, "oversized_root", "ab_20261206_222222"), []byte("not-a-dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc := NewService(database)
	ovSess, err := svc.Discover(ctx, DiscoverRequest{Mode: "manual", SourcePath: filepath.Join(tmp, "oversized_root")})
	if err != nil {
		t.Fatalf("Discover oversized_root: %v", err)
	}
	if len(ovSess.Sets) != 1 || len(ovSess.Sets[0].Warnings) == 0 {
		t.Fatalf("expected checksums_too_large warning, got %+v", ovSess)
	}

	// Detect with unreadable/corrupt config.json.
	badCfg := filepath.Join(tmp, "bad.json")
	if err := os.WriteFile(badCfg, []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	svcBad := NewService(database, WithPluginCandidates([]PluginCandidate{
		{SourceKind: SourceKindAppdataBackup, ConfigPath: badCfg},
	}))
	det, err := svcBad.Detect(ctx)
	if err != nil || !det.Detected || det.Sources[0].Readable {
		t.Fatalf("expected detected but unreadable source, got %+v err=%v", det, err)
	}

	// RefreshSession on valid config file and unknown ID.
	fx := buildUpstreamFixture(t)
	svcAuto := NewService(database, WithPluginCandidates([]PluginCandidate{
		{SourceKind: SourceKindAppdataBackup, ConfigPath: fx.ConfigPath},
	}))
	autoSess, err := svcAuto.Discover(ctx, DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover auto: %v", err)
	}
	if _, err := svcAuto.RefreshSession(ctx, autoSess.ID); err != nil {
		t.Fatalf("RefreshSession valid config: %v", err)
	}
	if _, err := svcAuto.RefreshSession(ctx, 999999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound on unknown refresh, got %v", err)
	}

	// Active cancellation path.
	opCtx, cleanup := svcAuto.registerNamedOperation(ctx, autoSess.ID, "test")
	cancelled, err := svcAuto.CancelOperation(ctx, autoSess.ID)
	if err != nil || !cancelled {
		t.Fatalf("expected active cancellation true, got %v err=%v", cancelled, err)
	}
	if opCtx.Err() == nil {
		t.Fatal("expected opCtx to be cancelled")
	}
	cleanup()

	// DefaultPluginCandidates & flex unmarshal error paths.
	if cands := DefaultPluginCandidates(); len(cands) != 2 {
		t.Fatalf("expected 2 default candidates, got %d", len(cands))
	}
	if _, err := ParseConfigBytes([]byte(`{"allowedSources":[123]}`)); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for invalid flexPathList array, got %v", err)
	}
	if _, err := ParseConfigBytes([]byte(`{"allowedSources":123}`)); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for invalid flexPathList scalar, got %v", err)
	}
	if _, err := ParseConfigBytes([]byte(`{"keepDaily":{}}`)); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for invalid flexInt object, got %v", err)
	}
	if _, err := ValidateLocalPath(""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for empty path, got %v", err)
	}
	if _, err := ValidateConfigPath(filepath.Join(tmp, "nonexistent.json")); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for missing config path, got %v", err)
	}
}

func TestRegisterOperationCancelMapRace(t *testing.T) {
	database := openTestDB(t)
	svc := NewService(database, WithPluginCandidates(nil))
	ctx := context.Background()

	// Op 1 registers on session 42, then Op 2 supersedes Op 1.
	// Calling Op 1's cleanup must NOT remove Op 2 from the cancel map.
	ctx1, cleanup1 := svc.registerNamedOperation(ctx, 42, "test1")
	ctx2, cleanup2 := svc.registerNamedOperation(ctx, 42, "test2")
	if ctx1.Err() == nil {
		t.Fatal("expected op1 context to be cancelled when op2 superseded it")
	}
	if ctx2.Err() != nil {
		t.Fatalf("expected op2 context to remain active, got %v", ctx2.Err())
	}

	cleanup1()

	svc.mu.Lock()
	cur, ok := svc.cancels[42]
	svc.mu.Unlock()
	if !ok || cur.cancel == nil {
		t.Fatal("op1 cleanup erroneously deleted op2's cancel entry")
	}
	cur.cancel()
	if ctx2.Err() == nil {
		t.Fatal("expected op2 context to be cancelled via its retained cancel entry")
	}
	cleanup2()

	svc.mu.Lock()
	_, stillPresent := svc.cancels[42]
	svc.mu.Unlock()
	if stillPresent {
		t.Fatal("expected cancel map entry to be removed after op2 cleanup")
	}
}
