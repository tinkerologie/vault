package migration

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

type fakeContainerLifecycle struct {
	mu         sync.Mutex
	running    map[string]bool
	exists     map[string]bool
	inspectErr map[string]error
	stopErr    map[string]error
	startErr   map[string]error
	stopCalls  []string
	startCalls []string
	onStop     func(name string)
	onStart    func(name string)
}

func newFakeContainerLifecycle() *fakeContainerLifecycle {
	return &fakeContainerLifecycle{
		running:    make(map[string]bool),
		exists:     make(map[string]bool),
		inspectErr: make(map[string]error),
		stopErr:    make(map[string]error),
		startErr:   make(map[string]error),
	}
}

func (f *fakeContainerLifecycle) setRunning(name string, running bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exists[name] = true
	f.running[name] = running
}

func (f *fakeContainerLifecycle) IsRunning(_ context.Context, name string) (bool, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.inspectErr[name]; ok {
		return false, false, err
	}
	return f.running[name], f.exists[name], nil
}

func (f *fakeContainerLifecycle) Stop(_ context.Context, name string) error {
	f.mu.Lock()
	f.stopCalls = append(f.stopCalls, name)
	err := f.stopErr[name]
	cb := f.onStop
	if err == nil {
		f.running[name] = false
	}
	f.mu.Unlock()
	if cb != nil {
		cb(name)
	}
	return err
}

func (f *fakeContainerLifecycle) Start(_ context.Context, name string) error {
	f.mu.Lock()
	f.startCalls = append(f.startCalls, name)
	err := f.startErr[name]
	cb := f.onStart
	if err == nil {
		f.running[name] = true
	}
	f.mu.Unlock()
	if cb != nil {
		cb(name)
	}
	return err
}

func (f *fakeContainerLifecycle) snapshotCalls() (stops, starts []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.stopCalls...), append([]string(nil), f.startCalls...)
}

type inPlaceBroadcaster struct {
	mu     sync.Mutex
	events []RestoreProgressEvent
}

func (b *inPlaceBroadcaster) Broadcast(msg []byte) {
	var ev RestoreProgressEvent
	if json.Unmarshal(msg, &ev) == nil {
		b.mu.Lock()
		b.events = append(b.events, ev)
		b.mu.Unlock()
	}
}

func (b *inPlaceBroadcaster) BroadcastLossy(msg []byte) {
	b.Broadcast(msg)
}

func (b *inPlaceBroadcaster) snapshot() []RestoreProgressEvent {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]RestoreProgressEvent(nil), b.events...)
}

type inPlaceTestEnv struct {
	svc       *Service
	sess      SessionView
	hostRoot  string
	setDir    string
	lifecycle *fakeContainerLifecycle
	broadcast *inPlaceBroadcaster
	now       time.Time
	artifacts map[string]ArtifactView
}

func setupInPlaceTestEnv(t *testing.T, extraArtifacts func(setDir string)) *inPlaceTestEnv {
	t.Helper()
	database := openTestDB(t)
	root := t.TempDir()
	hostRoot := filepath.Join(root, "host")
	backupDir := filepath.Join(root, "backups")
	setDir := filepath.Join(backupDir, "ab_20261206_153052")

	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(hostRoot, "mnt/user/appdata/mosquitto"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Pre-existing file to verify replaced_paths & overlay preservation.
	if err := os.WriteFile(filepath.Join(hostRoot, "mnt/user/appdata/mosquitto/mosquitto.conf"), []byte("old config\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostRoot, "mnt/user/appdata/mosquitto/keep.txt"), []byte("preserve me\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(setDir, "backup.log"), []byte("[06.12.2026 15:30:52] done\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTarFixture(t, filepath.Join(setDir, "mosquitto.tar.gz"), "gzip", map[string]string{
		"/mnt/user/appdata/mosquitto/mosquitto.conf": "listener 1883\n",
		"/mnt/user/appdata/mosquitto/data/new.db":    "fresh-data",
	})
	writeTarFixture(t, filepath.Join(setDir, "extra_files.tar.zst"), "zstd", map[string]string{
		"/mnt/user/custom/notes.txt": "extra content\n",
	})
	if err := os.WriteFile(filepath.Join(setDir, "my-mosquitto.xml"), []byte("<Container><Name>mosquitto</Name></Container>"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTarFixture(t, filepath.Join(setDir, "vm_meta.tgz"), "gzip", map[string]string{
		"etc/libvirt/qemu/ubuntu.xml": "<domain><name>ubuntu</name></domain>",
	})
	writeZipFixture(t, filepath.Join(setDir, "unraid-v7.4.1-boot-backup-20261206-1531.zip"), map[string]string{
		"config/ident.cfg": "NAME=unraid\n",
	})

	if extraArtifacts != nil {
		extraArtifacts(setDir)
	}

	// Write checksums for mosquitto.tar.gz and my-mosquitto.xml.
	checksums := fmt.Sprintf(
		"%s  mosquitto.tar.gz\n%s  my-mosquitto.xml\n",
		sha256File(t, filepath.Join(setDir, "mosquitto.tar.gz")),
		sha256File(t, filepath.Join(setDir, "my-mosquitto.xml")),
	)
	if err := os.WriteFile(filepath.Join(setDir, "checksums.sha256"), []byte(checksums), 0o644); err != nil {
		t.Fatal(err)
	}

	lc := newFakeContainerLifecycle()
	lc.setRunning("mosquitto", true)
	bc := &inPlaceBroadcaster{}
	env := &inPlaceTestEnv{
		hostRoot:  hostRoot,
		setDir:    setDir,
		lifecycle: lc,
		broadcast: bc,
		now:       time.Date(2026, 12, 6, 16, 0, 0, 0, time.UTC),
		artifacts: make(map[string]ArtifactView),
	}

	svc := NewService(
		database,
		WithContainerLifecycle(lc),
		WithInPlaceHostRoot(hostRoot),
		WithInPlaceClock(func() time.Time { return env.now }),
		WithInPlaceApprovalTTL(15*time.Minute),
		WithBroadcaster(bc),
	)
	env.svc = svc

	sess, err := svc.Discover(context.Background(), DiscoverRequest{
		Mode:       "manual",
		SourcePath: backupDir,
	})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	// Import the set so LegacyJobID is populated and JobRun creation is exercised.
	if _, err := svc.ImportSets(context.Background(), sess.ID, ImportRequest{
		SetIDs: []int64{sess.Sets[0].ID},
	}); err != nil {
		t.Fatalf("ImportSets: %v", err)
	}
	sess, err = svc.GetSession(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	env.sess = sess
	for _, a := range sess.Sets[0].Artifacts {
		env.artifacts[a.ArtifactName] = a
	}
	return env
}

func TestInPlacePlanApprovalAndExecution_ContainerTemplateExtra(t *testing.T) {
	ctx := context.Background()
	env := setupInPlaceTestEnv(t, nil)

	// 1. Build plan for container archive: must NOT stop container.
	mosq := env.artifacts["mosquitto.tar.gz"]
	plan, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, mosq.ID)
	if err != nil {
		t.Fatalf("BuildInPlacePlan: %v", err)
	}
	if plan.PlanHash == "" {
		t.Fatal("expected non-empty plan_hash")
	}
	if len(plan.ContainersToStop) != 1 || plan.ContainersToStop[0].Name != "mosquitto" || !plan.ContainersToStop[0].Running {
		t.Fatalf("unexpected containers_to_stop: %+v", plan.ContainersToStop)
	}
	if !slices.Contains(plan.ReplacedPaths, "/mnt/user/appdata/mosquitto/mosquitto.conf") {
		t.Errorf("expected mosquitto.conf in replaced_paths, got %v", plan.ReplacedPaths)
	}
	if !slices.Contains(plan.MergedPaths, "/mnt/user/appdata/mosquitto") {
		t.Errorf("expected /mnt/user/appdata/mosquitto in merged_paths, got %v", plan.MergedPaths)
	}
	if !slices.Contains(plan.CreatedPaths, "/mnt/user/appdata/mosquitto/data/new.db") {
		t.Errorf("expected new.db in created_paths, got %v", plan.CreatedPaths)
	}
	if len(plan.UnsupportedOperations) == 0 || len(plan.HostLevelEffects) == 0 {
		t.Errorf("expected unsupported_operations and host_level_effects populated")
	}

	stops, starts := env.lifecycle.snapshotCalls()
	if len(stops) != 0 || len(starts) != 0 {
		t.Fatalf("plan must not stop/start containers: stops=%v starts=%v", stops, starts)
	}

	// Deterministic hash check.
	plan2, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, mosq.ID)
	if err != nil {
		t.Fatalf("second BuildInPlacePlan: %v", err)
	}
	if plan2.PlanHash != plan.PlanHash {
		t.Fatalf("expected deterministic plan_hash, got %s vs %s", plan.PlanHash, plan2.PlanHash)
	}

	// 2. Approval requires confirmed=true and matching plan_hash.
	if _, err := env.svc.ApproveInPlacePlan(ctx, env.sess.ID, mosq.ID, ApproveInPlaceRequest{
		PlanHash:  plan.PlanHash,
		Confirmed: false,
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput when confirmed=false, got %v", err)
	}
	if _, err := env.svc.ApproveInPlacePlan(ctx, env.sess.ID, mosq.ID, ApproveInPlaceRequest{
		PlanHash:  "wrong-hash",
		Confirmed: true,
	}); !errors.Is(err, ErrApprovalPlanMismatch) {
		t.Fatalf("expected ErrApprovalPlanMismatch for wrong plan_hash, got %v", err)
	}

	appr, err := env.svc.ApproveInPlacePlan(ctx, env.sess.ID, mosq.ID, ApproveInPlaceRequest{
		PlanHash:   plan.PlanHash,
		Confirmed:  true,
		ApprovedBy: "admin",
	})
	if err != nil {
		t.Fatalf("ApproveInPlacePlan: %v", err)
	}
	stops, _ = env.lifecycle.snapshotCalls()
	if len(stops) != 0 {
		t.Fatalf("approve must not stop containers: %v", stops)
	}

	// 3. Execute in-place restore.
	res, err := env.svc.ExecuteInPlaceRestore(ctx, env.sess.ID, mosq.ID, ExecuteInPlaceRequest{
		ApprovalID: appr.ApprovalID,
		PlanHash:   appr.PlanHash,
	})
	if err != nil {
		t.Fatalf("ExecuteInPlaceRestore: %v", err)
	}
	if res.Status != "completed" || res.FilesRestored != 2 || res.JobRunID == 0 {
		t.Fatalf("unexpected execute result: %+v", res)
	}
	if len(res.ContainerOutcomes) != 1 || !res.ContainerOutcomes[0].Stopped || !res.ContainerOutcomes[0].Restarted {
		t.Fatalf("expected mosquitto stopped and restarted: %+v", res.ContainerOutcomes)
	}

	// Verify file contents and overlay preservation.
	gotConf, err := os.ReadFile(filepath.Join(env.hostRoot, "mnt/user/appdata/mosquitto/mosquitto.conf"))
	if err != nil || string(gotConf) != "listener 1883\n" {
		t.Fatalf("mosquitto.conf = %q, err=%v", string(gotConf), err)
	}
	gotNew, err := os.ReadFile(filepath.Join(env.hostRoot, "mnt/user/appdata/mosquitto/data/new.db"))
	if err != nil || string(gotNew) != "fresh-data" {
		t.Fatalf("new.db = %q, err=%v", string(gotNew), err)
	}
	gotKeep, err := os.ReadFile(filepath.Join(env.hostRoot, "mnt/user/appdata/mosquitto/keep.txt"))
	if err != nil || string(gotKeep) != "preserve me\n" {
		t.Fatalf("keep.txt should be preserved: %q, err=%v", string(gotKeep), err)
	}

	// Verify JobRun recorded as run_type=restore.
	run, err := env.svc.db.GetJobRun(res.JobRunID)
	if err != nil || run.RunType != "restore" || run.Status != "completed" {
		t.Fatalf("unexpected JobRun: %+v, err=%v", run, err)
	}

	// Verify WS events emitted.
	events := env.broadcast.snapshot()
	if len(events) < 2 || events[len(events)-1].Operation != "inplace_restore" || events[len(events)-1].Status != "completed" {
		t.Fatalf("expected inplace_restore progress events, got %+v", events)
	}

	// 4. Replay of consumed approval must be rejected.
	if _, err := env.svc.ExecuteInPlaceRestore(ctx, env.sess.ID, mosq.ID, ExecuteInPlaceRequest{
		ApprovalID: appr.ApprovalID,
	}); !errors.Is(err, ErrApprovalConsumed) {
		t.Fatalf("expected ErrApprovalConsumed on replay, got %v", err)
	}

	// 5. Template in-place restore writes to /boot/config/plugins/dockerMan/templates-user.
	tpl := env.artifacts["my-mosquitto.xml"]
	tplPlan, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, tpl.ID)
	if err != nil {
		t.Fatalf("BuildInPlacePlan template: %v", err)
	}
	if !slices.Contains(tplPlan.CreatedPaths, "/boot/config/plugins/dockerMan/templates-user/my-mosquitto.xml") {
		t.Fatalf("unexpected template created_paths: %v", tplPlan.CreatedPaths)
	}
	tplAppr, err := env.svc.ApproveInPlacePlan(ctx, env.sess.ID, tpl.ID, ApproveInPlaceRequest{
		PlanHash:  tplPlan.PlanHash,
		Confirmed: true,
	})
	if err != nil {
		t.Fatalf("ApproveInPlacePlan template: %v", err)
	}
	tplRes, err := env.svc.ExecuteInPlaceRestore(ctx, env.sess.ID, tpl.ID, ExecuteInPlaceRequest{
		ApprovalID: tplAppr.ApprovalID,
	})
	if err != nil || tplRes.FilesRestored != 1 {
		t.Fatalf("ExecuteInPlaceRestore template: res=%+v err=%v", tplRes, err)
	}
	gotXML, err := os.ReadFile(filepath.Join(env.hostRoot, "boot/config/plugins/dockerMan/templates-user/my-mosquitto.xml"))
	if err != nil || !strings.Contains(string(gotXML), "<Name>mosquitto</Name>") {
		t.Fatalf("restored template xml = %q, err=%v", string(gotXML), err)
	}

	// 6. Extra files (zstd) in-place restore.
	extra := env.artifacts["extra_files.tar.zst"]
	extraPlan, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, extra.ID)
	if err != nil {
		t.Fatalf("BuildInPlacePlan extra_files: %v", err)
	}
	if extraPlan.UnverifiedWarning == "" {
		t.Errorf("expected unverified_warning for extra_files without checksum")
	}
	extraAppr, err := env.svc.ApproveInPlacePlan(ctx, env.sess.ID, extra.ID, ApproveInPlaceRequest{
		PlanHash:  extraPlan.PlanHash,
		Confirmed: true,
	})
	if err != nil {
		t.Fatalf("ApproveInPlacePlan extra_files: %v", err)
	}
	extraRes, err := env.svc.ExecuteInPlaceRestore(ctx, env.sess.ID, extra.ID, ExecuteInPlaceRequest{
		ApprovalID: extraAppr.ApprovalID,
	})
	if err != nil || extraRes.FilesRestored != 1 {
		t.Fatalf("ExecuteInPlaceRestore extra_files: res=%+v err=%v", extraRes, err)
	}
	gotExtra, err := os.ReadFile(filepath.Join(env.hostRoot, "mnt/user/custom/notes.txt"))
	if err != nil || string(gotExtra) != "extra content\n" {
		t.Fatalf("restored extra file = %q, err=%v", string(gotExtra), err)
	}
}

func TestInPlaceRefusesVMMetadataFlashAndUnsupported(t *testing.T) {
	ctx := context.Background()
	env := setupInPlaceTestEnv(t, nil)

	for _, name := range []string{
		"vm_meta.tgz",
		"unraid-v7.4.1-boot-backup-20261206-1531.zip",
		"backup.log",
	} {
		art, ok := env.artifacts[name]
		if !ok {
			t.Fatalf("missing artifact %s in fixture", name)
		}
		if _, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, art.ID); !errors.Is(err, ErrInPlaceUnsupported) {
			t.Errorf("BuildInPlacePlan(%s) = %v, want ErrInPlaceUnsupported", name, err)
		}
		if _, err := env.svc.ApproveInPlacePlan(ctx, env.sess.ID, art.ID, ApproveInPlaceRequest{
			PlanHash:  "any",
			Confirmed: true,
		}); !errors.Is(err, ErrInPlaceUnsupported) {
			t.Errorf("ApproveInPlacePlan(%s) = %v, want ErrInPlaceUnsupported", name, err)
		}
	}
}

func TestInPlaceRejectsChangedPlanAndExpiredApproval(t *testing.T) {
	ctx := context.Background()

	t.Run("archive modified after approval", func(t *testing.T) {
		env := setupInPlaceTestEnv(t, nil)
		extra := env.artifacts["extra_files.tar.zst"]
		plan, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, extra.ID)
		if err != nil {
			t.Fatal(err)
		}
		appr, err := env.svc.ApproveInPlacePlan(ctx, env.sess.ID, extra.ID, ApproveInPlaceRequest{
			PlanHash:  plan.PlanHash,
			Confirmed: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Modify archive content after approval.
		writeTarFixture(t, filepath.Join(env.setDir, "extra_files.tar.zst"), "zstd", map[string]string{
			"/mnt/user/custom/notes.txt": "tampered content\n",
		})
		_, err = env.svc.ExecuteInPlaceRestore(ctx, env.sess.ID, extra.ID, ExecuteInPlaceRequest{
			ApprovalID: appr.ApprovalID,
		})
		if !errors.Is(err, ErrApprovalPlanMismatch) {
			t.Fatalf("expected ErrApprovalPlanMismatch when archive changed, got %v", err)
		}
	})

	t.Run("container state changed after approval", func(t *testing.T) {
		env := setupInPlaceTestEnv(t, nil)
		env.lifecycle.setRunning("mosquitto", false)
		mosq := env.artifacts["mosquitto.tar.gz"]
		plan, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, mosq.ID)
		if err != nil {
			t.Fatal(err)
		}
		appr, err := env.svc.ApproveInPlacePlan(ctx, env.sess.ID, mosq.ID, ApproveInPlaceRequest{
			PlanHash:  plan.PlanHash,
			Confirmed: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Container starts running after approval.
		env.lifecycle.setRunning("mosquitto", true)
		_, err = env.svc.ExecuteInPlaceRestore(ctx, env.sess.ID, mosq.ID, ExecuteInPlaceRequest{
			ApprovalID: appr.ApprovalID,
		})
		if !errors.Is(err, ErrApprovalPlanMismatch) {
			t.Fatalf("expected ErrApprovalPlanMismatch when container state changed, got %v", err)
		}
		stops, _ := env.lifecycle.snapshotCalls()
		if len(stops) != 0 {
			t.Fatalf("container must not be stopped on plan mismatch: %v", stops)
		}
	})

	t.Run("symlink introduced between approve and execute", func(t *testing.T) {
		env := setupInPlaceTestEnv(t, nil)
		mosq := env.artifacts["mosquitto.tar.gz"]
		plan, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, mosq.ID)
		if err != nil {
			t.Fatal(err)
		}
		appr, err := env.svc.ApproveInPlacePlan(ctx, env.sess.ID, mosq.ID, ApproveInPlaceRequest{
			PlanHash:  plan.PlanHash,
			Confirmed: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Swap mosquitto.conf with a symlink pointing outside.
		confPath := filepath.Join(env.hostRoot, "mnt/user/appdata/mosquitto/mosquitto.conf")
		if err := os.Remove(confPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/etc/passwd", confPath); err != nil {
			t.Fatal(err)
		}
		_, err = env.svc.ExecuteInPlaceRestore(ctx, env.sess.ID, mosq.ID, ExecuteInPlaceRequest{
			ApprovalID: appr.ApprovalID,
		})
		if !errors.Is(err, ErrUnsafeInPlaceTarget) {
			t.Fatalf("expected ErrUnsafeInPlaceTarget when symlink introduced, got %v", err)
		}
		stops, _ := env.lifecycle.snapshotCalls()
		if len(stops) != 0 {
			t.Fatalf("container must not be stopped when unsafe symlink introduced: %v", stops)
		}
	})

	t.Run("expired approval rejected", func(t *testing.T) {
		env := setupInPlaceTestEnv(t, nil)
		mosq := env.artifacts["mosquitto.tar.gz"]
		plan, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, mosq.ID)
		if err != nil {
			t.Fatal(err)
		}
		appr, err := env.svc.ApproveInPlacePlan(ctx, env.sess.ID, mosq.ID, ApproveInPlaceRequest{
			PlanHash:  plan.PlanHash,
			Confirmed: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		env.now = env.now.Add(16 * time.Minute)
		_, err = env.svc.ExecuteInPlaceRestore(ctx, env.sess.ID, mosq.ID, ExecuteInPlaceRequest{
			ApprovalID: appr.ApprovalID,
		})
		if !errors.Is(err, ErrApprovalExpired) {
			t.Fatalf("expected ErrApprovalExpired, got %v", err)
		}
	})
}

func TestInPlaceRejectsUnsafeTargetsAndProtectedTrees(t *testing.T) {
	ctx := context.Background()
	env := setupInPlaceTestEnv(t, func(setDir string) {
		writeTarFixture(t, filepath.Join(setDir, "evil_etc.tar.gz"), "gzip", map[string]string{
			"/etc/shadow": "nope",
		})
		writeTarFixture(t, filepath.Join(setDir, "evil_boot.tar.gz"), "gzip", map[string]string{
			"/boot/syslinux/syslinux.cfg": "nope",
		})
		writeTarFixture(t, filepath.Join(setDir, "evil_varlib.tar.gz"), "gzip", map[string]string{
			"/var/lib/other/data.bin": "nope",
		})
		writeTarFixture(t, filepath.Join(setDir, "docker_vol.tar.gz"), "gzip", map[string]string{
			"/var/lib/docker/volumes/mydata/_data/file.txt": "ok",
		})
	})

	for _, name := range []string{"evil_etc.tar.gz", "evil_boot.tar.gz", "evil_varlib.tar.gz"} {
		art := env.artifacts[name]
		if _, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, art.ID); !errors.Is(err, ErrUnsafeInPlaceTarget) {
			t.Errorf("BuildInPlacePlan(%s) = %v, want ErrUnsafeInPlaceTarget", name, err)
		}
	}

	// Docker named volume data dir is explicitly allowed.
	volArt := env.artifacts["docker_vol.tar.gz"]
	volPlan, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, volArt.ID)
	if err != nil {
		t.Fatalf("expected Docker named volume _data to be allowed, got %v", err)
	}
	if !slices.Contains(volPlan.CreatedPaths, "/var/lib/docker/volumes/mydata/_data/file.txt") {
		t.Errorf("unexpected created_paths for docker_vol: %v", volPlan.CreatedPaths)
	}
}

func TestInPlaceContainerStopRestartFailureAndCancellation(t *testing.T) {
	t.Run("stop failure aborts before writing", func(t *testing.T) {
		ctx := context.Background()
		env := setupInPlaceTestEnv(t, nil)
		mosq := env.artifacts["mosquitto.tar.gz"]
		plan, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, mosq.ID)
		if err != nil {
			t.Fatal(err)
		}
		appr, err := env.svc.ApproveInPlacePlan(ctx, env.sess.ID, mosq.ID, ApproveInPlaceRequest{
			PlanHash:  plan.PlanHash,
			Confirmed: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		env.lifecycle.stopErr["mosquitto"] = errors.New("docker daemon timeout")
		res, err := env.svc.ExecuteInPlaceRestore(ctx, env.sess.ID, mosq.ID, ExecuteInPlaceRequest{
			ApprovalID: appr.ApprovalID,
		})
		if err == nil || !strings.Contains(err.Error(), "docker daemon timeout") {
			t.Fatalf("expected stop error, got %v", err)
		}
		if len(res.ContainerOutcomes) != 1 || res.ContainerOutcomes[0].StopError == "" || res.ContainerOutcomes[0].Stopped {
			t.Fatalf("unexpected container outcomes: %+v", res.ContainerOutcomes)
		}
		// Original file must remain untouched.
		got, _ := os.ReadFile(filepath.Join(env.hostRoot, "mnt/user/appdata/mosquitto/mosquitto.conf"))
		if string(got) != "old config\n" {
			t.Fatalf("file should not have been overwritten on stop failure: %q", string(got))
		}
	})

	t.Run("extraction failure still restarts stopped container", func(t *testing.T) {
		ctx := context.Background()
		env := setupInPlaceTestEnv(t, nil)
		mosq := env.artifacts["mosquitto.tar.gz"]
		plan, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, mosq.ID)
		if err != nil {
			t.Fatal(err)
		}
		appr, err := env.svc.ApproveInPlacePlan(ctx, env.sess.ID, mosq.ID, ApproveInPlaceRequest{
			PlanHash:  plan.PlanHash,
			Confirmed: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Corrupt the archive right as the container stops so extraction fails.
		env.lifecycle.onStop = func(_ string) {
			_ = os.WriteFile(filepath.Join(env.setDir, "mosquitto.tar.gz"), []byte("not-a-gzip"), 0o644)
		}
		res, err := env.svc.ExecuteInPlaceRestore(ctx, env.sess.ID, mosq.ID, ExecuteInPlaceRequest{
			ApprovalID: appr.ApprovalID,
		})
		if err == nil {
			t.Fatal("expected extraction failure")
		}
		if len(res.ContainerOutcomes) != 1 || !res.ContainerOutcomes[0].Stopped || !res.ContainerOutcomes[0].Restarted {
			t.Fatalf("expected container restarted despite extraction failure: %+v", res.ContainerOutcomes)
		}
		_, starts := env.lifecycle.snapshotCalls()
		if len(starts) != 1 || starts[0] != "mosquitto" {
			t.Fatalf("expected Start(mosquitto) called, got %v", starts)
		}
	})

	t.Run("cancellation during execution still restarts stopped container", func(t *testing.T) {
		env := setupInPlaceTestEnv(t, nil)
		mosq := env.artifacts["mosquitto.tar.gz"]
		plan, err := env.svc.BuildInPlacePlan(context.Background(), env.sess.ID, mosq.ID)
		if err != nil {
			t.Fatal(err)
		}
		appr, err := env.svc.ApproveInPlacePlan(context.Background(), env.sess.ID, mosq.ID, ApproveInPlaceRequest{
			PlanHash:  plan.PlanHash,
			Confirmed: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		execCtx, cancel := context.WithCancel(context.Background())
		env.lifecycle.onStop = func(_ string) {
			cancel()
		}
		res, err := env.svc.ExecuteInPlaceRestore(execCtx, env.sess.ID, mosq.ID, ExecuteInPlaceRequest{
			ApprovalID: appr.ApprovalID,
		})
		if !errors.Is(err, ErrOperationCancelled) {
			t.Fatalf("expected ErrOperationCancelled, got %v", err)
		}
		if len(res.ContainerOutcomes) != 1 || !res.ContainerOutcomes[0].Stopped || !res.ContainerOutcomes[0].Restarted {
			t.Fatalf("expected container restarted on cancellation: %+v", res.ContainerOutcomes)
		}
		run, rErr := env.svc.db.GetJobRun(res.JobRunID)
		if rErr != nil || run.Status != "cancelled" {
			t.Fatalf("expected cancelled JobRun, got %+v err=%v", run, rErr)
		}
	})

	t.Run("restart failure after successful extraction reports partial honestly", func(t *testing.T) {
		ctx := context.Background()
		env := setupInPlaceTestEnv(t, nil)
		mosq := env.artifacts["mosquitto.tar.gz"]
		plan, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, mosq.ID)
		if err != nil {
			t.Fatal(err)
		}
		appr, err := env.svc.ApproveInPlacePlan(ctx, env.sess.ID, mosq.ID, ApproveInPlaceRequest{
			PlanHash:  plan.PlanHash,
			Confirmed: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		env.lifecycle.startErr["mosquitto"] = errors.New("port 1883 already bound")
		res, err := env.svc.ExecuteInPlaceRestore(ctx, env.sess.ID, mosq.ID, ExecuteInPlaceRequest{
			ApprovalID: appr.ApprovalID,
		})
		if err != nil {
			t.Fatalf("expected partial result without hard error when files restored: %v", err)
		}
		if res.Status != "partial" {
			t.Fatalf("expected status=partial, got %q", res.Status)
		}
		if len(res.ContainerOutcomes) != 1 || res.ContainerOutcomes[0].Restarted || !strings.Contains(res.ContainerOutcomes[0].RestartError, "port 1883") {
			t.Fatalf("expected restart_error reported honestly: %+v", res.ContainerOutcomes)
		}
		run, rErr := env.svc.db.GetJobRun(res.JobRunID)
		if rErr != nil || run.Status != "partial" || !strings.Contains(run.Log, "port 1883") {
			t.Fatalf("expected partial JobRun with restart error logged, got %+v err=%v", run, rErr)
		}
	})
}

func writeAdvancedTarGz(t *testing.T, destPath string, entries []struct {
	name     string
	typeflag byte
	body     string
	linkname string
}) {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for _, e := range entries {
		hdr := &tar.Header{
			Name:     e.name,
			Typeflag: e.typeflag,
			Mode:     0o644,
			Linkname: e.linkname,
		}
		if e.typeflag == tar.TypeDir {
			hdr.Mode = 0o755
		}
		if e.typeflag == tar.TypeReg {
			hdr.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("WriteHeader %s: %v", e.name, err)
		}
		if e.typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatalf("Write %s: %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destPath, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestInPlaceEdgeCasesAndTarMemberTypes(t *testing.T) {
	ctx := context.Background()

	// 1. Archive with dir, regular file, relative symlink, and hardlink.
	env := setupInPlaceTestEnv(t, func(setDir string) {
		writeAdvancedTarGz(t, filepath.Join(setDir, "richapp.tar.gz"), []struct {
			name     string
			typeflag byte
			body     string
			linkname string
		}{
			{name: "/mnt/user/appdata/richapp/", typeflag: tar.TypeDir},
			{name: "/mnt/user/appdata/richapp/data/", typeflag: tar.TypeDir},
			{name: "/mnt/user/appdata/richapp/data/orig.txt", typeflag: tar.TypeReg, body: "hello"},
			{name: "/mnt/user/appdata/richapp/data/sym.txt", typeflag: tar.TypeSymlink, linkname: "orig.txt"},
			{name: "/mnt/user/appdata/richapp/data/hard.txt", typeflag: tar.TypeLink, linkname: "/mnt/user/appdata/richapp/data/orig.txt"},
		})
		writeAdvancedTarGz(t, filepath.Join(setDir, "badsym.tar.gz"), []struct {
			name     string
			typeflag byte
			body     string
			linkname string
		}{
			{name: "/mnt/user/appdata/badsym/escape", typeflag: tar.TypeSymlink, linkname: "../../../../etc/passwd"},
		})
		writeTarFixture(t, filepath.Join(setDir, "plain.tar"), "none", map[string]string{
			"/boot/config/plugins/dockerMan/templates-user/my-plain.xml": "<Container/>\n",
		})
	})

	// Rich tar with dir, reg, symlink, hardlink succeeds end-to-end.
	rich := env.artifacts["richapp.tar.gz"]
	richPlan, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, rich.ID)
	if err != nil {
		t.Fatalf("BuildInPlacePlan richapp: %v", err)
	}
	richAppr, err := env.svc.ApproveInPlacePlan(ctx, env.sess.ID, rich.ID, ApproveInPlaceRequest{
		PlanHash:  richPlan.PlanHash,
		Confirmed: true,
	})
	if err != nil {
		t.Fatalf("ApproveInPlacePlan richapp: %v", err)
	}
	richRes, err := env.svc.ExecuteInPlaceRestore(ctx, env.sess.ID, rich.ID, ExecuteInPlaceRequest{
		ApprovalID: richAppr.ApprovalID,
	})
	if err != nil || richRes.FilesRestored != 3 {
		t.Fatalf("ExecuteInPlaceRestore richapp: res=%+v err=%v", richRes, err)
	}

	// Plain tar targeting /boot/config/plugins/dockerMan/templates-user succeeds.
	plain := env.artifacts["plain.tar"]
	plainPlan, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, plain.ID)
	if err != nil {
		t.Fatalf("BuildInPlacePlan plain.tar: %v", err)
	}
	plainAppr, err := env.svc.ApproveInPlacePlan(ctx, env.sess.ID, plain.ID, ApproveInPlaceRequest{
		PlanHash:  plainPlan.PlanHash,
		Confirmed: true,
	})
	if err != nil {
		t.Fatalf("ApproveInPlacePlan plain.tar: %v", err)
	}
	if _, err := env.svc.ExecuteInPlaceRestore(ctx, env.sess.ID, plain.ID, ExecuteInPlaceRequest{
		ApprovalID: plainAppr.ApprovalID,
	}); err != nil {
		t.Fatalf("ExecuteInPlaceRestore plain.tar: %v", err)
	}

	// Escaping symlink tar member is refused.
	badsym := env.artifacts["badsym.tar.gz"]
	if _, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, badsym.ID); !errors.Is(err, ErrUnsafeInPlaceTarget) && !errors.Is(err, ErrHostileArchive) {
		t.Fatalf("expected unsafe/hostile error for badsym, got %v", err)
	}

	// Error paths: cancelled context, missing IDs, invalid inputs, mismatching approval owner/hash.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := env.svc.BuildInPlacePlan(cancelledCtx, env.sess.ID, rich.ID); !errors.Is(err, ErrOperationCancelled) {
		t.Errorf("BuildInPlacePlan cancelled = %v", err)
	}
	if _, err := env.svc.ApproveInPlacePlan(cancelledCtx, env.sess.ID, rich.ID, ApproveInPlaceRequest{Confirmed: true, PlanHash: "x"}); !errors.Is(err, ErrOperationCancelled) {
		t.Errorf("ApproveInPlacePlan cancelled = %v", err)
	}
	if _, err := env.svc.ExecuteInPlaceRestore(cancelledCtx, env.sess.ID, rich.ID, ExecuteInPlaceRequest{ApprovalID: 1}); !errors.Is(err, ErrOperationCancelled) {
		t.Errorf("ExecuteInPlaceRestore cancelled = %v", err)
	}
	if _, err := env.svc.ApproveInPlacePlan(ctx, env.sess.ID, rich.ID, ApproveInPlaceRequest{Confirmed: true, PlanHash: ""}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("ApproveInPlacePlan empty hash = %v", err)
	}
	if _, err := env.svc.ExecuteInPlaceRestore(ctx, env.sess.ID, rich.ID, ExecuteInPlaceRequest{ApprovalID: 0}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("ExecuteInPlaceRestore id=0 = %v", err)
	}
	if _, err := env.svc.ExecuteInPlaceRestore(ctx, env.sess.ID, rich.ID, ExecuteInPlaceRequest{ApprovalID: 99999}); !errors.Is(err, ErrNotFound) {
		t.Errorf("ExecuteInPlaceRestore missing approval = %v", err)
	}
	if _, err := env.svc.ExecuteInPlaceRestore(ctx, env.sess.ID, plain.ID, ExecuteInPlaceRequest{ApprovalID: richAppr.ApprovalID}); !errors.Is(err, ErrNotFound) {
		t.Errorf("ExecuteInPlaceRestore wrong artifact = %v", err)
	}
	if _, err := env.svc.BuildInPlacePlan(ctx, 99999, rich.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("BuildInPlacePlan missing session = %v", err)
	}
	if _, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, 99999); !errors.Is(err, ErrNotFound) {
		t.Errorf("BuildInPlacePlan missing artifact = %v", err)
	}

	// Approval request plan_hash mismatch on execute.
	mosq := env.artifacts["mosquitto.tar.gz"]
	mosqPlan, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, mosq.ID)
	if err != nil {
		t.Fatal(err)
	}
	mosqAppr, err := env.svc.ApproveInPlacePlan(ctx, env.sess.ID, mosq.ID, ApproveInPlaceRequest{
		PlanHash:  mosqPlan.PlanHash,
		Confirmed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.ExecuteInPlaceRestore(ctx, env.sess.ID, mosq.ID, ExecuteInPlaceRequest{
		ApprovalID: mosqAppr.ApprovalID,
		PlanHash:   "wrong-plan-hash",
	}); !errors.Is(err, ErrApprovalPlanMismatch) {
		t.Errorf("ExecuteInPlaceRestore wrong plan_hash = %v", err)
	}

	// Container inspect error propagates.
	env.lifecycle.inspectErr["mosquitto"] = errors.New("docker unreachable")
	if _, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, mosq.ID); err == nil || !strings.Contains(err.Error(), "docker unreachable") {
		t.Errorf("expected inspect error, got %v", err)
	}
	delete(env.lifecycle.inspectErr, "mosquitto")

	// Checksum mismatch on disk returns ErrIntegrityFailed.
	if err := os.WriteFile(filepath.Join(env.setDir, "mosquitto.tar.gz"), []byte("corrupted"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, mosq.ID); !errors.Is(err, ErrIntegrityFailed) {
		t.Errorf("expected ErrIntegrityFailed on checksum mismatch, got %v", err)
	}

	// Missing artifact on disk returns ErrSourceUnavailable.
	if err := os.Remove(filepath.Join(env.setDir, "plain.tar")); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, plain.ID); !errors.Is(err, ErrSourceUnavailable) {
		t.Errorf("expected ErrSourceUnavailable on missing file, got %v", err)
	}

	// Direct unit checks on path helpers.
	validateInPlaceLogicalPath := func(artifactType, logicalPath string) error {
		return validateInPlaceLogicalPathWithPolicy(artifactType, logicalPath, inPlacePolicy{})
	}
	if err := validateInPlaceLogicalPath(ArtifactTypeContainerArchive, "/mnt/user/appdata/\x00bad"); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Errorf("expected control char rejected, got %v", err)
	}
	if err := validateInPlaceLogicalPath(ArtifactTypeContainerArchive, "relative/path"); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Errorf("expected relative path rejected, got %v", err)
	}
	if err := validateInPlaceLogicalPath(ArtifactTypeTemplate, "/boot/config/plugins/dockerMan/templates-user/notxml.txt"); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Errorf("expected non-xml template rejected, got %v", err)
	}
	if err := validateInPlaceLogicalPath(ArtifactTypeTemplate, "/etc/my.xml"); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Errorf("expected wrong dir template rejected, got %v", err)
	}
	if err := validateInPlaceLogicalPath(ArtifactTypeContainerArchive, "/tmp/evil/file.txt"); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Errorf("expected /tmp path rejected in production policy, got %v", err)
	}
	if err := validateInPlaceLogicalPathWithPolicy(ArtifactTypeContainerArchive, "/tmp/test/file.txt", inPlacePolicy{allowTestTmp: true}); err != nil {
		t.Errorf("expected /tmp path allowed under test hostRoot policy, got %v", err)
	}
	for _, denied := range []string{
		"/boot/config/plugins/vault/vault.db",
		"/boot/config/plugins/appdata.backup/config.json",
		"/boot/config/plugins/appdata.backup.beta/config.json",
		"/boot/config/plugins/other.plugin/secret.cfg",
	} {
		if err := validateInPlaceLogicalPath(ArtifactTypeContainerArchive, denied); !errors.Is(err, ErrUnsafeInPlaceTarget) {
			t.Errorf("expected %q rejected, got %v", denied, err)
		}
	}
	if err := validateInPlaceLogicalPathWithPolicy(ArtifactTypeExtraFiles, "/mnt/user/custom/config.json", inPlacePolicy{configPath: "/mnt/user/custom/config.json"}); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Errorf("expected session ConfigPath rejected, got %v", err)
	}
	if err := validateInPlaceLogicalPath(ArtifactTypeExtraFiles, "/boot/config/plugins/dockerMan/templates-user/my-app.xml"); err != nil {
		t.Errorf("expected dockerMan templates-user path allowed, got %v", err)
	}
	if err := validateInPlaceLogicalPath(ArtifactTypeVMMetadata, "/etc/libvirt/qemu/a.xml"); !errors.Is(err, ErrInPlaceUnsupported) {
		t.Errorf("expected vm_metadata rejected, got %v", err)
	}
	if got := resolveArtifactContainerName(db.MigrationArtifact{ArtifactName: "redis.tar.zst"}); got != "redis" {
		t.Errorf("resolveArtifactContainerName = %q, want redis", got)
	}
	if got := resolveTargetRoot(ArtifactTypeExtraFiles, "/mnt/disk1/share/a.txt"); got != "/mnt/disk1/share" {
		t.Errorf("resolveTargetRoot = %q, want /mnt/disk1/share", got)
	}
}

func TestInPlaceDefensiveBranches(t *testing.T) {
	ctx := context.Background()
	env := setupInPlaceTestEnv(t, func(setDir string) {
		writeTarFixture(t, filepath.Join(setDir, "empty.tar.gz"), "gzip", map[string]string{})
		writeAdvancedTarGz(t, filepath.Join(setDir, "dirreplace.tar.gz"), []struct {
			name     string
			typeflag byte
			body     string
			linkname string
		}{
			{name: "/mnt/user/appdata/dirfile", typeflag: tar.TypeDir},
			{name: "/mnt/user/appdata/existingdir", typeflag: tar.TypeDir},
		})
		writeTarFixture(t, filepath.Join(setDir, "fileparent.tar.gz"), "gzip", map[string]string{
			"/mnt/user/appdata/notadir/child.txt": "x",
		})
	})

	// Existing regular file where archive has a dir -> classified as replaced_paths;
	// existing dir -> classified as merged_paths.
	if err := os.MkdirAll(filepath.Join(env.hostRoot, "mnt/user/appdata/existingdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.hostRoot, "mnt/user/appdata/dirfile"), []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.hostRoot, "mnt/user/appdata/notadir"), []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}

	dirPlan, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, env.artifacts["dirreplace.tar.gz"].ID)
	if err != nil {
		t.Fatalf("BuildInPlacePlan dirreplace: %v", err)
	}
	if !slices.Contains(dirPlan.ReplacedPaths, "/mnt/user/appdata/dirfile") || !slices.Contains(dirPlan.MergedPaths, "/mnt/user/appdata/existingdir") {
		t.Errorf("unexpected dirreplace plan: replaced=%v merged=%v", dirPlan.ReplacedPaths, dirPlan.MergedPaths)
	}

	// Non-directory parent component -> ErrUnsafeInPlaceTarget.
	if _, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, env.artifacts["fileparent.tar.gz"].ID); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Errorf("expected ErrUnsafeInPlaceTarget for non-dir parent, got %v", err)
	}

	// Empty archive -> ErrInvalidInput.
	if _, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, env.artifacts["empty.tar.gz"].ID); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("expected ErrInvalidInput for empty archive, got %v", err)
	}

	// Artifact marked failed in DB -> ErrIntegrityFailed immediately.
	mosq := env.artifacts["mosquitto.tar.gz"]
	if err := os.WriteFile(filepath.Join(env.setDir, "mosquitto.tar.gz"), []byte("bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, mosq.ID); !errors.Is(err, ErrIntegrityFailed) {
		t.Fatalf("first call expected ErrIntegrityFailed, got %v", err)
	}
	if _, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, mosq.ID); !errors.Is(err, ErrIntegrityFailed) {
		t.Fatalf("second call (already failed in DB) expected ErrIntegrityFailed, got %v", err)
	}

	// Artifact file replaced with symlink on disk -> ErrHostileArchive.
	extraPath := filepath.Join(env.setDir, "extra_files.tar.zst")
	if err := os.Remove(extraPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", extraPath); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.BuildInPlacePlan(ctx, env.sess.ID, env.artifacts["extra_files.tar.zst"].ID); !errors.Is(err, ErrHostileArchive) {
		t.Errorf("expected ErrHostileArchive for symlink artifact, got %v", err)
	}

	// Direct helper branch checks for pinned root & tar extractor.
	rootDir := t.TempDir()
	resolvedDir, err := filepath.EvalSymlinks(rootDir)
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := os.OpenRoot(resolvedDir)
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()

	if err := os.Symlink("/etc", filepath.Join(resolvedDir, "sym")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(resolvedDir, "regfile"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyNoSymlinkInRoot(pinned, ""); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Errorf("verifyNoSymlinkInRoot empty = %v", err)
	}
	if err := verifyNoSymlinkInRoot(pinned, "sym/child"); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Errorf("verifyNoSymlinkInRoot symlink = %v", err)
	}
	if err := verifyNoSymlinkInRoot(pinned, "regfile/child"); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Errorf("verifyNoSymlinkInRoot non-dir parent = %v", err)
	}

	if _, _, err := extractTarToPinnedHostRoot(ctx, filepath.Join(rootDir, "missing.tar"), "none", ArtifactTypeContainerArchive, pinned, inPlacePolicy{}); err == nil {
		t.Errorf("expected error on missing tar")
	}
	badTarPath := filepath.Join(rootDir, "unsupported.tar")
	if err := os.WriteFile(badTarPath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := extractTarToPinnedHostRoot(ctx, badTarPath, "lz4", ArtifactTypeContainerArchive, pinned, inPlacePolicy{}); !errors.Is(err, ErrUnsupportedArtifact) {
		t.Errorf("expected ErrUnsupportedArtifact for lz4, got %v", err)
	}
	if _, _, err := extractTarToPinnedHostRoot(ctx, badTarPath, "zstd", ArtifactTypeContainerArchive, pinned, inPlacePolicy{}); err == nil {
		t.Errorf("expected error on bad zstd stream")
	}
	if _, _, err := copyTemplateToPinnedHostRoot(ctx, badTarPath, "notxml.txt", pinned); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Errorf("expected ErrUnsafeInPlaceTarget for non-xml template, got %v", err)
	}
	if _, _, err := copyTemplateToPinnedHostRoot(ctx, filepath.Join(rootDir, "missing.xml"), "my-app.xml", pinned); err == nil {
		t.Errorf("expected error for missing template file")
	}

	// Additional path/helper edge cases.
	if err := validateInPlaceLogicalPathWithPolicy(ArtifactTypeContainerArchive, "/home/user/data", inPlacePolicy{}); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Errorf("expected /home rejected, got %v", err)
	}
	if err := validateInPlaceSymlinkTargetWithPolicy(ArtifactTypeContainerArchive, "mnt/user/appdata/a/link", "/etc/passwd", inPlacePolicy{}); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Errorf("expected absolute symlink rejected, got %v", err)
	}
	if len(inPlaceUnsupportedOps("unknown")) != 0 {
		t.Errorf("expected empty unsupported ops for unknown type")
	}
	if got := resolveArtifactContainerName(db.MigrationArtifact{ArtifactName: "plainname"}); got != "plainname" {
		t.Errorf("resolveArtifactContainerName = %q, want plainname", got)
	}
	// Default clock and default host root checks.
	defaultSvc := NewService(openTestDB(t))
	if defaultSvc.inPlaceNow().IsZero() {
		t.Errorf("expected non-zero inPlaceNow")
	}
	defaultSvc.inPlaceHostRoot = filepath.Join(rootDir, "does-not-exist")
	if _, err := defaultSvc.openPinnedHostRoot(); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Errorf("expected ErrUnsafeInPlaceTarget for missing host root, got %v", err)
	}

	// Tar extractor defensive error branches.
	for _, tc := range []struct {
		name    string
		entries []struct {
			name     string
			typeflag byte
			body     string
			linkname string
		}
		wantErr error
	}{
		{
			name: "unsafe_path",
			entries: []struct {
				name     string
				typeflag byte
				body     string
				linkname string
			}{{name: "/etc/passwd", typeflag: tar.TypeReg, body: "x"}},
			wantErr: ErrUnsafeInPlaceTarget,
		},
		{
			name: "bad_symlink",
			entries: []struct {
				name     string
				typeflag byte
				body     string
				linkname string
			}{{name: "/mnt/user/appdata/a/l", typeflag: tar.TypeSymlink, linkname: "../../../../../etc/passwd"}},
			wantErr: ErrUnsafeInPlaceTarget,
		},
		{
			name: "bad_hardlink",
			entries: []struct {
				name     string
				typeflag byte
				body     string
				linkname string
			}{{name: "/mnt/user/appdata/a/h", typeflag: tar.TypeLink, linkname: "/etc/passwd"}},
			wantErr: ErrUnsafeInPlaceTarget,
		},
		{
			name: "unsupported_typeflag",
			entries: []struct {
				name     string
				typeflag byte
				body     string
				linkname string
			}{{name: "/mnt/user/appdata/a/dev", typeflag: tar.TypeChar}},
			wantErr: ErrHostileArchive,
		},
	} {
		tarPath := filepath.Join(rootDir, tc.name+".tar.gz")
		writeAdvancedTarGz(t, tarPath, tc.entries)
		if _, _, err := extractTarToPinnedHostRoot(ctx, tarPath, "gzip", ArtifactTypeContainerArchive, pinned, inPlacePolicy{}); !errors.Is(err, tc.wantErr) {
			t.Errorf("extractTarToPinnedHostRoot(%s) = %v, want %v", tc.name, err, tc.wantErr)
		}
	}

	// Existing symlink on pinned root blocks extraction.
	if err := os.MkdirAll(filepath.Join(resolvedDir, "mnt/user/appdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc", filepath.Join(resolvedDir, "mnt/user/appdata/swapped")); err != nil {
		t.Fatal(err)
	}
	swappedTar := filepath.Join(rootDir, "swapped.tar.gz")
	writeTarFixture(t, swappedTar, "gzip", map[string]string{"/mnt/user/appdata/swapped/f.txt": "x"})
	if _, _, err := extractTarToPinnedHostRoot(ctx, swappedTar, "gzip", ArtifactTypeContainerArchive, pinned, inPlacePolicy{}); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Errorf("expected ErrUnsafeInPlaceTarget on swapped symlink, got %v", err)
	}

	// Hardlink whose target traverses an existing symlink on the pinned host root must be refused.
	hardlinkEscapeTar := filepath.Join(rootDir, "hardlink_escape.tar.gz")
	writeAdvancedTarGz(t, hardlinkEscapeTar, []struct {
		name     string
		typeflag byte
		body     string
		linkname string
	}{
		{name: "/mnt/user/appdata/safe/escape.txt", typeflag: tar.TypeLink, linkname: "/mnt/user/appdata/swapped/passwd"},
	})
	if _, _, err := extractTarToPinnedHostRoot(ctx, hardlinkEscapeTar, "gzip", ArtifactTypeContainerArchive, pinned, inPlacePolicy{}); !errors.Is(err, ErrUnsafeInPlaceTarget) {
		t.Errorf("expected ErrUnsafeInPlaceTarget on hardlink-to-symlink escape, got %v", err)
	}

	// computeFileSHA256 missing file and cancelled ctx.
	if _, err := computeFileSHA256(ctx, filepath.Join(rootDir, "nope.bin")); err == nil {
		t.Errorf("expected error for missing file in computeFileSHA256")
	}
	cancCtx, canc := context.WithCancel(ctx)
	canc()
	if _, err := computeFileSHA256(cancCtx, swappedTar); !errors.Is(err, ErrOperationCancelled) {
		t.Errorf("expected ErrOperationCancelled in computeFileSHA256, got %v", err)
	}
}
