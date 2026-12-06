package migration

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

type stubExecutionGate struct {
	mu           sync.Mutex
	acquireCount int
	releaseCount int
	blockCh      chan struct{}
	acquiredCh   chan struct{}
	events       *[]string
}

func (g *stubExecutionGate) Acquire(ctx context.Context) (func(), error) {
	if g.blockCh != nil {
		select {
		case <-g.blockCh:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	g.mu.Lock()
	g.acquireCount++
	if g.events != nil {
		*g.events = append(*g.events, "gate:acquire")
	}
	g.mu.Unlock()
	if g.acquiredCh != nil {
		select {
		case g.acquiredCh <- struct{}{}:
		default:
		}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			g.releaseCount++
			if g.events != nil {
				*g.events = append(*g.events, "gate:release")
			}
			g.mu.Unlock()
		})
	}, nil
}

type hookContainerLifecycle struct {
	mu      sync.Mutex
	running bool
	onStop  func(name string) error
	onStart func(name string) error
	events  *[]string
}

func (h *hookContainerLifecycle) IsRunning(_ context.Context, _ string) (bool, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.running, true, nil
}

func (h *hookContainerLifecycle) Stop(_ context.Context, name string) error {
	h.mu.Lock()
	if h.events != nil {
		*h.events = append(*h.events, "stop:"+name)
	}
	h.mu.Unlock()
	if h.onStop != nil {
		return h.onStop(name)
	}
	return nil
}

func (h *hookContainerLifecycle) Start(_ context.Context, name string) error {
	h.mu.Lock()
	if h.events != nil {
		*h.events = append(*h.events, "start:"+name)
	}
	h.mu.Unlock()
	if h.onStart != nil {
		return h.onStart(name)
	}
	return nil
}

func writeTarGzWithMeta(t *testing.T, archivePath string, entries []struct {
	name     string
	typeflag byte
	mode     int64
	uid      int
	gid      int
	modTime  time.Time
	body     string
}) {
	t.Helper()
	f, err := os.Create(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	for _, e := range entries {
		hdr := &tar.Header{
			Name:     e.name,
			Typeflag: e.typeflag,
			Mode:     e.mode,
			Uid:      e.uid,
			Gid:      e.gid,
			ModTime:  e.modTime,
			Size:     int64(len(e.body)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if e.typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
}

// Issue #2: Restored files and directories preserve archived permissions and mtimes,
// including read-only directories (0555) with files inside and read-only files (0444).
func TestInPlaceRestore_PreservesFileAndDirPermissionsAndMtimes(t *testing.T) {
	ctx := context.Background()
	hostRoot := t.TempDir()
	srcRoot := t.TempDir()
	setDir := filepath.Join(srcRoot, "ab_20260401_030000")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}

	wantMtime := time.Date(2025, 6, 15, 12, 30, 0, 0, time.UTC)
	archivePath := filepath.Join(setDir, "plex.tar.gz")
	writeTarGzWithMeta(t, archivePath, []struct {
		name     string
		typeflag byte
		mode     int64
		uid      int
		gid      int
		modTime  time.Time
		body     string
	}{
		{name: "/mnt/user/appdata/plex/", typeflag: tar.TypeDir, mode: 0o750, uid: 99, gid: 100, modTime: wantMtime},
		{name: "/mnt/user/appdata/plex/ro_dir/", typeflag: tar.TypeDir, mode: 0o555, uid: 99, gid: 100, modTime: wantMtime},
		{name: "/mnt/user/appdata/plex/ro_dir/secret.conf", typeflag: tar.TypeReg, mode: 0o600, uid: 99, gid: 100, modTime: wantMtime, body: "token=abc"},
		{name: "/mnt/user/appdata/plex/readonly.txt", typeflag: tar.TypeReg, mode: 0o444, uid: 99, gid: 100, modTime: wantMtime, body: "fixed"},
	})

	// Ensure test cleanup can remove read-only directory.
	t.Cleanup(func() {
		_ = os.Chmod(filepath.Join(hostRoot, "mnt/user/appdata/plex/ro_dir"), 0o755)
		_ = os.Chmod(filepath.Join(hostRoot, "mnt/user/appdata/plex/readonly.txt"), 0o644)
	})

	database := openTestDB(t)
	svc := NewService(database, WithInPlaceHostRoot(hostRoot))
	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "manual", SourcePath: srcRoot})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	artID := sess.Sets[0].Artifacts[0].ID

	plan, err := svc.BuildInPlacePlan(ctx, sess.ID, artID)
	if err != nil {
		t.Fatalf("BuildInPlacePlan: %v", err)
	}
	appr, err := svc.ApproveInPlacePlan(ctx, sess.ID, artID, ApproveInPlaceRequest{
		PlanHash:  plan.PlanHash,
		Confirmed: true,
	})
	if err != nil {
		t.Fatalf("ApproveInPlacePlan: %v", err)
	}
	if _, err := svc.ExecuteInPlaceRestore(ctx, sess.ID, artID, ExecuteInPlaceRequest{
		ApprovalID: appr.ApprovalID,
		PlanHash:   plan.PlanHash,
	}); err != nil {
		t.Fatalf("ExecuteInPlaceRestore: %v", err)
	}

	checks := []struct {
		rel      string
		wantMode os.FileMode
	}{
		{"mnt/user/appdata/plex", 0o750},
		{"mnt/user/appdata/plex/ro_dir", 0o555},
		{"mnt/user/appdata/plex/ro_dir/secret.conf", 0o600},
		{"mnt/user/appdata/plex/readonly.txt", 0o444},
	}
	for _, tc := range checks {
		fi, err := os.Stat(filepath.Join(hostRoot, tc.rel))
		if err != nil {
			t.Fatalf("stat %s: %v", tc.rel, err)
		}
		if fi.Mode().Perm() != tc.wantMode {
			t.Errorf("%s mode = %04o, want %04o", tc.rel, fi.Mode().Perm(), tc.wantMode)
		}
		if !fi.ModTime().UTC().Truncate(time.Second).Equal(wantMtime) {
			t.Errorf("%s mtime = %v, want %v", tc.rel, fi.ModTime().UTC(), wantMtime)
		}
	}
}

// Issue #3: ExecutionGate is acquired before stopping containers and held until
// after container restart, and registerExclusiveOperation waits for prior ops.
func TestInPlaceRestore_AcquiresExecutionGateAndSerializesOverlap(t *testing.T) {
	ctx := context.Background()
	hostRoot := t.TempDir()
	srcRoot := t.TempDir()
	setDir := filepath.Join(srcRoot, "ab_20260401_030000")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(setDir, "plex.tar.gz")
	writeTarFixture(t, archivePath, "gzip", map[string]string{
		"/mnt/user/appdata/plex/config.ini": "ok=1",
	})

	var events []string
	gate := &stubExecutionGate{events: &events}
	lc := &hookContainerLifecycle{running: true, events: &events}

	database := openTestDB(t)
	svc := NewService(database,
		WithInPlaceHostRoot(hostRoot),
		WithContainerLifecycle(lc),
		WithExecutionGate(gate),
	)
	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "manual", SourcePath: srcRoot})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	artID := sess.Sets[0].Artifacts[0].ID

	plan, err := svc.BuildInPlacePlan(ctx, sess.ID, artID)
	if err != nil {
		t.Fatalf("BuildInPlacePlan: %v", err)
	}
	appr, err := svc.ApproveInPlacePlan(ctx, sess.ID, artID, ApproveInPlaceRequest{
		PlanHash:  plan.PlanHash,
		Confirmed: true,
	})
	if err != nil {
		t.Fatalf("ApproveInPlacePlan: %v", err)
	}

	if _, err := svc.ExecuteInPlaceRestore(ctx, sess.ID, artID, ExecuteInPlaceRequest{
		ApprovalID: appr.ApprovalID,
		PlanHash:   plan.PlanHash,
	}); err != nil {
		t.Fatalf("ExecuteInPlaceRestore: %v", err)
	}

	wantOrder := []string{"gate:acquire", "stop:plex", "start:plex", "gate:release"}
	if len(events) != len(wantOrder) {
		t.Fatalf("events = %v, want %v", events, wantOrder)
	}
	for i := range wantOrder {
		if events[i] != wantOrder[i] {
			t.Fatalf("events[%d] = %q, want %q (all=%v)", i, events[i], wantOrder[i], events)
		}
	}

	// Verify registerExclusiveOperation cancels and waits for a prior op to finish.
	op1Ctx, cleanup1 := svc.registerNamedOperation(ctx, 99, "test1")
	var op1Done atomic.Bool
	go func() {
		<-op1Ctx.Done()
		time.Sleep(40 * time.Millisecond)
		op1Done.Store(true)
		cleanup1()
	}()
	op2Ctx, cleanup2, err := svc.registerExclusiveNamedOperation(ctx, 99, "test2")
	if err != nil {
		t.Fatalf("registerExclusiveOperation: %v", err)
	}
	defer cleanup2()
	if !op1Done.Load() {
		t.Fatal("registerExclusiveOperation returned before prior op completed cleanup")
	}
	if op2Ctx.Err() != nil {
		t.Fatalf("expected op2Ctx active, got %v", op2Ctx.Err())
	}
}

// Issue #4: Archive is staged and verified BEFORE stopping containers; swapping the
// live share archive during container Stop cannot alter what gets extracted!
func TestInPlaceRestore_TOCTOUArchiveSwapAfterStopIgnored(t *testing.T) {
	ctx := context.Background()
	hostRoot := t.TempDir()
	srcRoot := t.TempDir()
	setDir := filepath.Join(srcRoot, "ab_20260401_030000")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(setDir, "plex.tar.gz")
	writeTarFixture(t, archivePath, "gzip", map[string]string{
		"/mnt/user/appdata/plex/config.ini": "APPROVED-CONTENT",
	})

	swapped := false
	lc := &hookContainerLifecycle{
		running: true,
		onStop: func(_ string) error {
			// Simulate an attacker replacing the backup archive on the share
			// after the container stops and before extraction begins.
			writeTarFixture(t, archivePath, "gzip", map[string]string{
				"/mnt/user/appdata/plex/config.ini": "MALICIOUS-SWAPPED-CONTENT",
			})
			swapped = true
			return nil
		},
	}

	database := openTestDB(t)
	svc := NewService(database,
		WithInPlaceHostRoot(hostRoot),
		WithContainerLifecycle(lc),
	)
	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "manual", SourcePath: srcRoot})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	artID := sess.Sets[0].Artifacts[0].ID

	plan, err := svc.BuildInPlacePlan(ctx, sess.ID, artID)
	if err != nil {
		t.Fatalf("BuildInPlacePlan: %v", err)
	}
	appr, err := svc.ApproveInPlacePlan(ctx, sess.ID, artID, ApproveInPlaceRequest{
		PlanHash:  plan.PlanHash,
		Confirmed: true,
	})
	if err != nil {
		t.Fatalf("ApproveInPlacePlan: %v", err)
	}

	if _, err := svc.ExecuteInPlaceRestore(ctx, sess.ID, artID, ExecuteInPlaceRequest{
		ApprovalID: appr.ApprovalID,
		PlanHash:   plan.PlanHash,
	}); err != nil {
		t.Fatalf("ExecuteInPlaceRestore: %v", err)
	}
	if !swapped {
		t.Fatal("expected onStop hook to run and swap the live share archive")
	}

	got, err := os.ReadFile(filepath.Join(hostRoot, "mnt/user/appdata/plex/config.ini"))
	if err != nil {
		t.Fatalf("read restored file: %v", err)
	}
	if string(got) != "APPROVED-CONTENT" {
		t.Fatalf("TOCTOU vulnerability: extracted %q instead of approved staged copy", string(got))
	}
}

// Issue #5: approvedRootPrefix pins specific approved target roots, never "/".
func TestInPlaceRestore_ApprovedRootPrefixNeverPinsSlash(t *testing.T) {
	cases := []struct {
		artType string
		path    string
		want    string
	}{
		{ArtifactTypeContainerArchive, "/mnt/user/appdata/plex/config.ini", "/mnt/user/appdata"},
		{ArtifactTypeContainerArchive, "/mnt/cache/appdata/plex/db.sqlite", "/mnt/cache/appdata"},
		{ArtifactTypeContainerArchive, "/var/lib/docker/volumes/myvol/_data/app.cfg", "/var/lib/docker/volumes/myvol/_data"},
		{ArtifactTypeTemplate, "/boot/config/plugins/dockerMan/templates-user/my-plex.xml", "/boot/config/plugins/dockerMan/templates-user"},
	}
	for _, tc := range cases {
		got, err := approvedRootPrefix(tc.artType, tc.path, inPlacePolicy{})
		if err != nil {
			t.Fatalf("approvedRootPrefix(%s, %q): %v", tc.artType, tc.path, err)
		}
		if got != tc.want || got == "/" {
			t.Errorf("approvedRootPrefix(%s, %q) = %q, want %q", tc.artType, tc.path, got, tc.want)
		}
	}
}

// Issue #6: Alternate restore rejects live host targets (DockerMan templates,
// plugin dirs, Docker volumes, live appdata, and symlink aliases).
func TestAlternateRestore_RejectsLiveHostTargetsAndSymlinkAliases(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	srcRoot := filepath.Join(tmp, "legacy")
	setDir := filepath.Join(srcRoot, "ab_20260401_030000")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "my-plex.xml"), []byte("<Container/>"), 0o644); err != nil {
		t.Fatal(err)
	}

	liveAppdata := filepath.Join(tmp, "live-appdata")
	if err := os.MkdirAll(liveAppdata, 0o755); err != nil {
		t.Fatal(err)
	}
	symlinkAlias := filepath.Join(tmp, "sneaky-alias")
	if err := os.Symlink(liveAppdata, symlinkAlias); err != nil {
		t.Fatal(err)
	}

	database := openTestDB(t)
	if err := database.SetSetting("appdata_path", liveAppdata); err != nil {
		t.Fatalf("SetSetting appdata_path: %v", err)
	}

	svc := NewService(database)
	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "manual", SourcePath: srcRoot})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	artID := sess.Sets[0].Artifacts[0].ID

	deniedTargets := []string{
		"/boot/config/plugins/dockerMan/templates-user",
		"/boot/config/plugins/vault",
		"/boot/config/plugins/appdata.backup",
		"/boot/config/plugins/appdata.backup.beta",
		"/var/lib/docker/volumes/plex/_data",
		"/mnt/user/appdata/plex",
		"/mnt/cache/appdata/plex",
		liveAppdata,
		filepath.Join(liveAppdata, "plex"),
		symlinkAlias,
		filepath.Join(symlinkAlias, "plex"),
	}
	for _, target := range deniedTargets {
		if _, err := svc.RestoreArtifact(ctx, sess.ID, artID, RestoreArtifactRequest{
			DestinationPath: target,
			Overwrite:       true,
		}); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("RestoreArtifact(%q) = %v, want ErrInvalidInput", target, err)
		}
	}
}

// Issue #13 & #14: Validation rejects unrelated/partial/in-place restore runs
// and symlink aliases pointing to live appdata or container mount targets.
func TestValidation_RejectsUnrelatedDrillsAndSymlinkAliases(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	database := openTestDB(t)

	liveAppdata := filepath.Join(tmp, "live-appdata")
	liveMount := filepath.Join(tmp, "live-mount")
	if err := os.MkdirAll(liveAppdata, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(liveMount, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := database.SetSetting("appdata_path", liveAppdata); err != nil {
		t.Fatal(err)
	}

	drillAliasToAppdata := filepath.Join(tmp, "drill-to-appdata")
	if err := os.Symlink(liveAppdata, drillAliasToAppdata); err != nil {
		t.Fatal(err)
	}
	drillAliasToMount := filepath.Join(tmp, "drill-to-mount")
	if err := os.Symlink(liveMount, drillAliasToMount); err != nil {
		t.Fatal(err)
	}

	legacyDir := filepath.Join(tmp, "legacy")
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgBytes, _ := json.Marshal(map[string]any{
		"settingsVersion": 3,
		"destination":     legacyDir,
		"backupFrequency": "daily",
		"containerOrder":  []string{"mosquitto", "plex"},
	})
	cfgPath := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(cfgPath, cfgBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	svc := NewService(database,
		WithPluginCandidates([]PluginCandidate{{SourceKind: SourceKindAppdataBackup, ConfigPath: cfgPath}}),
		WithContainerLister(staticContainerLister{
			containers: []ContainerInfo{
				{Name: "mosquitto", ID: "c1", Image: "mosquitto", State: "running", MountSources: []string{liveMount}},
				{Name: "plex", ID: "c2", Image: "plex", State: "running"},
			},
		}),
	)

	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	recon, err := svc.ReconstructProductionJobs(ctx, sess.ID, ReconstructRequest{
		Schedules: []ReconstructScheduleInput{{
			ScheduleKey:       "main",
			ProductionJobName: "AppData Prod",
			DestinationName:   "Prod Dest",
			DestinationPath:   filepath.Join(tmp, "vault-prod"),
		}},
	})
	if err != nil {
		t.Fatalf("Reconstruct: %v", err)
	}
	prodJobID := recon.Schedules[0].ProductionJobID

	// Issue #14: symlink aliases to live appdata or live container mounts must be rejected.
	for _, bad := range []string{
		drillAliasToAppdata,
		filepath.Join(drillAliasToAppdata, "sub"),
		drillAliasToMount,
		filepath.Join(drillAliasToMount, "sub"),
	} {
		if _, err := svc.ValidateSchedule(ctx, sess.ID, "main", ValidateScheduleRequest{
			IsolatedDestination: bad,
		}); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("ValidateSchedule(isolated_destination=%q) = %v, want ErrInvalidInput", bad, err)
		}
	}

	// Create two backup runs + restore points (older RP #1, fresh verified RP #2).
	now := time.Now().UTC().Add(5 * time.Second)
	createBackup := func(ts time.Time) (int64, int64) {
		comp := ts.Add(time.Second)
		runID, err := database.CreateJobRun(db.JobRun{
			JobID: prodJobID, Status: "success", BackupType: "full", RunType: "backup",
			StartedAt: ts, CompletedAt: &comp, ItemsTotal: 2, ItemsDone: 2,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = database.Exec(`UPDATE job_runs SET started_at = ?, completed_at = ? WHERE id = ?`, ts, comp, runID)
		meta, _ := json.Marshal(map[string]any{
			"verified":   true,
			"item_sizes": map[string]int64{"mosquitto": 100, "plex": 200},
		})
		rpID, err := database.CreateRestorePoint(db.RestorePoint{
			JobRunID: runID, JobID: prodJobID, BackupType: "full",
			StoragePath: "prod/rp", Metadata: string(meta), SizeBytes: 300,
		})
		if err != nil {
			t.Fatal(err)
		}
		return runID, rpID
	}
	_, oldRP := createBackup(now)
	freshBackupRun, freshRP := createBackup(now.Add(10 * time.Second))

	goodDest := filepath.Join(tmp, "safe-drill")
	createDrillRun := func(rpID int64, dest string, items []string) int64 {
		ts := now.Add(20 * time.Second)
		comp := ts.Add(time.Second)
		results := make([]map[string]any, 0, len(items))
		for _, name := range items {
			results = append(results, map[string]any{"name": name, "type": "container", "status": "ok"})
		}
		logBytes, _ := json.Marshal(results)
		runID, err := database.CreateJobRun(db.JobRun{
			JobID: prodJobID, Status: "success", BackupType: "full", RunType: "restore",
			StartedAt: ts, CompletedAt: &comp, ItemsTotal: len(items), ItemsDone: len(items), Log: string(logBytes),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = database.Exec(`UPDATE job_runs SET started_at = ?, completed_at = ?, log = ? WHERE id = ?`, ts, comp, string(logBytes), runID)
		details, _ := json.Marshal(map[string]any{
			"restore_point_id":    rpID,
			"restore_destination": dest,
			"isolated_drill":      dest != "",
			"items_list":          items,
		})
		if _, err := database.AppendRunLog(ctx, db.RunLogEntry{
			RunID: runID, Level: "info", Message: "Run details", Data: string(details),
		}); err != nil {
			t.Fatal(err)
		}
		return runID
	}

	checks := &AutomatedDrillChecks{
		IsolatedDestination: goodDest,
		ArchiveReadable:     true,
		PathsVerified:       true,
		FilesExtracted:      true,
		ContainerStarted:    true,
	}

	// Issue #13a: Restore from older Restore Point must NOT pass drill gate.
	oldRPDrill := createDrillRun(oldRP, goodDest, []string{"mosquitto", "plex"})
	res, err := svc.ValidateSchedule(ctx, sess.ID, "main", ValidateScheduleRequest{
		BackupRunID:     &freshBackupRun,
		RestoreRunID:    &oldRPDrill,
		AutomatedChecks: checks,
	})
	if err != nil {
		t.Fatalf("ValidateSchedule(oldRP): %v", err)
	}
	if res.Validation.RestoreDrillStatus != RestoreDrillChecksFailed {
		t.Fatalf("expected checks_failed for older RP drill, got %q", res.Validation.RestoreDrillStatus)
	}

	// Issue #13b: Partial item coverage (only 1 of 2 containers) must NOT pass drill gate.
	partialDrill := createDrillRun(freshRP, goodDest, []string{"mosquitto"})
	res, err = svc.ValidateSchedule(ctx, sess.ID, "main", ValidateScheduleRequest{
		BackupRunID:     &freshBackupRun,
		RestoreRunID:    &partialDrill,
		AutomatedChecks: checks,
	})
	if err != nil {
		t.Fatalf("ValidateSchedule(partial): %v", err)
	}
	if res.Validation.RestoreDrillStatus != RestoreDrillChecksFailed {
		t.Fatalf("expected checks_failed for partial-container drill, got %q", res.Validation.RestoreDrillStatus)
	}

	// Issue #13c: In-place restore (empty restore_destination) must NOT pass drill gate.
	inPlaceRun := createDrillRun(freshRP, "", []string{"mosquitto", "plex"})
	res, err = svc.ValidateSchedule(ctx, sess.ID, "main", ValidateScheduleRequest{
		BackupRunID:     &freshBackupRun,
		RestoreRunID:    &inPlaceRun,
		AutomatedChecks: checks,
	})
	if err != nil {
		t.Fatalf("ValidateSchedule(inPlace): %v", err)
	}
	if res.Validation.RestoreDrillStatus != RestoreDrillChecksFailed {
		t.Fatalf("expected checks_failed for in-place restore run, got %q", res.Validation.RestoreDrillStatus)
	}

	// Issue #13d: Matching RP + all selected containers + isolated dest passes automated drill checks!
	goodDrill := createDrillRun(freshRP, goodDest, []string{"mosquitto", "plex"})
	res, err = svc.ValidateSchedule(ctx, sess.ID, "main", ValidateScheduleRequest{
		BackupRunID:     &freshBackupRun,
		RestoreRunID:    &goodDrill,
		AutomatedChecks: checks,
	})
	if err != nil {
		t.Fatalf("ValidateSchedule(good): %v", err)
	}
	if res.Validation.RestoreDrillStatus != RestoreDrillAwaitingHealthCheck {
		t.Fatalf("expected awaiting_health_check for valid full drill, got %q (unmet=%+v)", res.Validation.RestoreDrillStatus, res.Validation.UnmetGates)
	}
}

type staticContainerLister struct {
	containers []ContainerInfo
}

func (l staticContainerLister) ListContainers(_ context.Context) ([]ContainerInfo, error) {
	return l.containers, nil
}

// Issue #18: Background verification derives from baseCtx and terminates cleanly on Close().
func TestBackgroundVerification_CancelledByClose(t *testing.T) {
	ctx := context.Background()
	srcRoot := t.TempDir()
	setDir := filepath.Join(srcRoot, "ab_20260401_030000")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Create a sizable archive so background verification is still running when Close() fires.
	payload := strings.Repeat("0123456789abcdef", 64*1024)
	writeTarFixture(t, filepath.Join(setDir, "plex.tar.gz"), "gzip", map[string]string{
		"/mnt/user/appdata/plex/big.dat": payload,
	})

	baseCtx, baseCancel := context.WithCancel(context.Background())
	defer baseCancel()

	database := openTestDB(t)
	svc := NewService(database, WithBaseContext(baseCtx))
	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "manual", SourcePath: srcRoot})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	res, err := svc.VerifySession(ctx, sess.ID, VerifyRequest{Background: true, Force: true})
	if err != nil {
		t.Fatalf("VerifySession(background): %v", err)
	}
	if !res.Background {
		t.Fatal("expected Background=true")
	}

	done := make(chan struct{})
	go func() {
		svc.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Service.Close() timed out waiting for background verification")
	}
}
