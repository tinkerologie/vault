package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/flash"
)

// legacyFlashFixture is a Flash Drive Backup made before flash scopes: the
// point has no flash_items metadata and, on a classic Destination, its
// folder_meta.json records the source path /boot without a preset. The Job
// item still has the preset; each scenario then changes it.
type legacyFlashFixture struct {
	flashFixture
	itemID int64
}

func newLegacyFlashFixture(t *testing.T, dedup bool) legacyFlashFixture {
	t.Helper()
	r, database, _ := setupTestRunner(t)
	r.serverKey = make([]byte, 32)
	storage := t.TempDir()
	cfg, _ := json.Marshal(map[string]string{"path": storage})
	destID, err := database.CreateStorageDestination(db.StorageDestination{Name: "flash-" + nextUniqueRunner(t), Type: "local", Config: string(cfg), DedupEnabled: dedup})
	if err != nil {
		t.Fatal(err)
	}
	source := t.TempDir()
	for name, body := range map[string]string{"bzimage": "k", "bzroot": "r", "config/disk.cfg": "startArray=\"yes\"\n", "config/super.dat": "slots"} {
		p := filepath.Join(source, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	jobID, err := database.CreateJob(db.Job{Name: "flash-" + nextUniqueRunner(t), StorageDestID: destID, BackupTypeChain: "full", Enabled: true, Compression: "none", Encryption: "none"})
	if err != nil {
		t.Fatal(err)
	}
	settings, _ := json.Marshal(map[string]any{"path": source})
	itemID, err := database.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "Flash Drive", Settings: string(settings)})
	if err != nil {
		t.Fatal(err)
	}
	r.RunJob(jobID)
	rps, err := database.ListRestorePoints(jobID)
	if err != nil || len(rps) != 1 {
		t.Fatalf("restore points = %v, %v", rps, err)
	}
	if strings.Contains(rps[0].Metadata, "flash_items") {
		t.Fatalf("fixture point is not legacy: %s", rps[0].Metadata)
	}
	// As the real backup recorded it: the source was /boot.
	_ = filepath.WalkDir(storage, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Name() == "folder_meta.json" {
			return os.WriteFile(p, []byte(`{"path":"/boot","name":"Flash Drive"}`), 0o600)
		}
		return nil
	})
	if err := database.UpdateJobItemSettings(itemID, `{"path":"/boot","preset":"flash"}`); err != nil {
		t.Fatal(err)
	}
	return legacyFlashFixture{flashFixture: flashFixture{r: r, db: database, jobID: jobID, point: rps[0]}, itemID: itemID}
}

func refusedForTheBootDrive(err error) bool {
	return errors.Is(err, flash.ErrBootOverwrite) || errors.Is(err, flash.ErrBootDriveRoot)
}

// TestOlderFlashPointWithoutItsJobItemNeverReachesTheBootDrive is review
// finding 1 at the runner entry points (RestoreItem, which the REST restore,
// drills and exports share, CheckFlashRestoreTarget, which the REST handler
// calls, and pre-flight).
func TestOlderFlashPointWithoutItsJobItemNeverReachesTheBootDrive(t *testing.T) {
	scenarios := map[string]func(t *testing.T, f legacyFlashFixture){
		"deleted": func(t *testing.T, f legacyFlashFixture) {
			if err := f.db.DeleteJobItem(f.itemID); err != nil {
				t.Fatal(err)
			}
		},
		"renamed": func(t *testing.T, f legacyFlashFixture) {
			if _, err := f.db.Exec(`UPDATE job_items SET item_name = 'Boot stick' WHERE id = ?`, f.itemID); err != nil {
				t.Fatal(err)
			}
		},
		"replaced by a plain folder at /boot": func(t *testing.T, f legacyFlashFixture) {
			if err := f.db.UpdateJobItemSettings(f.itemID, `{"path":"/boot"}`); err != nil {
				t.Fatal(err)
			}
		},
	}
	for _, dedup := range []bool{false, true} {
		for name, change := range scenarios {
			label := name + map[bool]string{false: " (classic)", true: " (deduplicated)"}[dedup]
			t.Run(label, func(t *testing.T) {
				f := newLegacyFlashFixture(t, dedup)
				change(t, f)
				plugin := "/boot/config/plugins/vault-797-review"
				if err := f.r.RestoreItem(f.point, "Flash Drive", "folder", plugin, ""); !refusedForTheBootDrive(err) {
					t.Errorf("restore to a boot-drive plugin folder = %v, want a boot-drive refusal", err)
				}
				// In place: refused outright, or (no path recorded and no
				// Job item) it has nowhere to go; never a write.
				err := f.r.RestoreItem(f.point, "Flash Drive", "folder", "", "")
				if err == nil || (name == "replaced by a plain folder at /boot" && !refusedForTheBootDrive(err)) ||
					(!dedup && !refusedForTheBootDrive(err)) {
					t.Errorf("in-place restore = %v, want a refusal", err)
				}
				if name == "replaced by a plain folder at /boot" {
					if err := f.r.CheckFlashRestoreTarget(t.Context(), f.point, "Flash Drive", "folder", ""); !refusedForTheBootDrive(err) {
						t.Errorf("CheckFlashRestoreTarget in place = %v, want a boot-drive refusal", err)
					}
					if err := f.r.CheckFlashRestoreTarget(t.Context(), f.point, "Flash Drive", "folder", plugin); !refusedForTheBootDrive(err) {
						t.Errorf("CheckFlashRestoreTarget to a plugin folder = %v, want a boot-drive refusal", err)
					}
				}
			})
		}
	}
}

// TestPreflightFlagsAWholePointRestoreOfAnOlderFlashPoint is finding 5: a
// point that records no item list, restored whole, still gets the check.
func TestPreflightFlagsAWholePointRestoreOfAnOlderFlashPoint(t *testing.T) {
	f := newLegacyFlashFixture(t, false)
	job, err := f.db.GetJob(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	point := f.point
	point.Metadata = ""
	if _, known := point.BackedUpItems(); known {
		t.Fatal("fixture point still lists its items")
	}
	res := f.r.PreflightRestore(t.Context(), job, point, PreflightRestoreOptions{})
	failed := false
	for _, c := range res.Checks {
		failed = failed || (c.ID == "boot_drive" && c.Status == "fail")
	}
	if !failed || res.OK {
		t.Errorf("whole-point pre-flight = %+v, want a failing boot_drive check", res.Checks)
	}
	// A caller-supplied type cannot talk the check out of a recorded folder.
	f.point.Metadata = `{"item_types":{"Flash Drive":"folder"},"item_sizes":{"Flash Drive":1}}`
	res = f.r.PreflightRestore(t.Context(), job, f.point, PreflightRestoreOptions{Items: []string{"Flash Drive"}, ItemTypes: map[string]string{"Flash Drive": "container"}})
	failed = false
	for _, c := range res.Checks {
		failed = failed || (c.ID == "boot_drive" && c.Status == "fail")
	}
	if !failed {
		t.Errorf("caller type override = %+v, want a failing boot_drive check", res.Checks)
	}
	// A plain folder restored over /boot/config fails the same check.
	if err := f.db.UpdateJobItemSettings(f.itemID, `{"path":"/mnt/user/x"}`); err != nil {
		t.Fatal(err)
	}
	res = f.r.PreflightRestore(t.Context(), job, f.point, PreflightRestoreOptions{Items: []string{"Flash Drive"}, Destination: "/boot/config"})
	failed = false
	for _, c := range res.Checks {
		failed = failed || (c.ID == "boot_drive" && c.Status == "fail")
	}
	if !failed {
		t.Errorf("plain folder over /boot/config = %+v, want a failing boot_drive check", res.Checks)
	}
}

// TestApprovedFolderRestoreRefusesTheBootDriveRoot: approved Restore Request
// work for a plain folder never writes over /boot or /boot/config.
func TestApprovedFolderRestoreRefusesTheBootDriveRoot(t *testing.T) {
	f := newLegacyFlashFixture(t, false)
	plan := ApprovedRestorePlan{Point: f.point, Item: ItemSelection{ItemType: "folder", ItemName: "Flash Drive"}}
	// Replaced by a plain folder at /boot: still treated as the boot drive.
	if err := f.db.UpdateJobItemSettings(f.itemID, `{"path":"/boot"}`); err != nil {
		t.Fatal(err)
	}
	if err := f.r.checkApprovedFlashTarget(plan, FolderRestoreWork{Target: engineTarget("/boot", true)}); !refusedForTheBootDrive(err) {
		t.Errorf("approved replaced item in place = %v, want a boot-drive refusal", err)
	}
	// Any other folder: never over /boot or /boot/config.
	if err := f.db.UpdateJobItemSettings(f.itemID, `{"path":"/mnt/user/x"}`); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"/boot", "/boot/config"} {
		work := FolderRestoreWork{Target: engineTarget(target, false)}
		if err := f.r.checkApprovedFlashTarget(plan, work); !errors.Is(err, flash.ErrBootDriveRoot) {
			t.Errorf("approved plain folder to %s = %v, want ErrBootDriveRoot", target, err)
		}
	}
}

// TestDedupFlashRestoreTellsTheEngine is finding 4: the runner passes the
// flash preset to the engine on a deduplicated restore.
func TestDedupFlashRestoreTellsTheEngine(t *testing.T) {
	f := newLegacyFlashFixture(t, true)
	stage := t.TempDir()
	if err := f.r.RestoreItem(f.point, "Flash Drive", "folder", stage, ""); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(stage, "config", "disk.cfg")); got != "startArray=\"no\"\n" {
		t.Errorf("disk.cfg = %q", got)
	}
	// The runner check bypassed, the engine still refuses: restoreItemChainTo
	// is what restoreItemChain calls after the boundary.
	ctx := context.Background()
	err := f.r.restoreItemChainTo(ctx, f.point, "Flash Drive", "folder", "/boot/config/plugins/vault-797-review", "", nil, false, restoreProgressReporter{})
	if !errors.Is(err, flash.ErrBootOverwrite) {
		t.Errorf("engine-level dedup flash restore = %v, want ErrBootOverwrite", err)
	}
}

// TestArrayStartSafeguardLogsWhatItDid is finding 7 at the runner.
func TestArrayStartSafeguardLogsWhatItDid(t *testing.T) {
	f := newFlashFixture(t, map[string]string{"config/disk.cfg": "startArray=\"auto\"\n"})
	stage := t.TempDir()
	if err := f.r.RestoreItem(f.point, "Flash Drive", "folder", stage, ""); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(stage, "config", "disk.cfg")); got != "startArray=\"auto\"\n" {
		t.Errorf("non-standard value changed: %q", got)
	}
	runID, err := f.db.CreateJobRun(db.JobRun{JobID: f.jobID, Status: "running", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	f.r.logArrayStartSafeguard(runID, flash.AutostartResult{Changed: true, Before: "YES"})
	f.r.logArrayStartSafeguard(runID, flash.AutostartResult{Unrecognised: `"auto"`})
	f.r.logArrayStartSafeguard(0, flash.AutostartResult{Unrecognised: `"auto"`})
	entries, err := f.db.ListRunLogEntries(context.Background(), runID, 0, 10)
	if err != nil || len(entries) != 2 {
		t.Fatalf("run log = %+v, %v", entries, err)
	}
	if !strings.Contains(entries[0].Message, "from YES to") || entries[1].Level != runLogLevelWarn || !strings.Contains(entries[1].Message, `startArray="auto"`) {
		t.Errorf("run log = %+v", entries)
	}
}

func TestRestoreItemRefusesAPlainFolderOverTheBootDriveRoot(t *testing.T) {
	f := newLegacyFlashFixture(t, false)
	if err := f.db.UpdateJobItemSettings(f.itemID, `{"path":"/mnt/user/x"}`); err != nil {
		t.Fatal(err)
	}
	// folder_meta.json still says /boot, so make it a plain archive too.
	plain := f.point
	for _, dest := range []string{"/boot/config", "/"} {
		if err := f.r.CheckFlashRestoreTarget(t.Context(), plain, "other", "folder", dest); !errors.Is(err, flash.ErrBootDriveRoot) {
			t.Errorf("CheckFlashRestoreTarget to %s = %v, want ErrBootDriveRoot", dest, err)
		}
		if err := f.r.RestoreItem(plain, "other", "folder", dest, ""); !errors.Is(err, flash.ErrBootDriveRoot) {
			t.Errorf("RestoreItem to %s = %v, want ErrBootDriveRoot", dest, err)
		}
	}
	// A Flash Drive restore whose staging folder cannot be created fails
	// before anything is restored.
	f2 := newFlashFixture(t, map[string]string{"config/disk.cfg": "startArray=\"yes\"\n"})
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f2.r.RestoreItem(f2.point, "Flash Drive", "folder", filepath.Join(blocker, "sub"), ""); err == nil {
		t.Error("restore into a folder under a file succeeded")
	}
}
