package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/flash"
)

// flashFixture backs up a folder laid out like a boot drive, then marks the
// Job item with the flash preset, which is exactly how a legacy Flash Drive
// Restore Point (no flash_items metadata) looks. The returned point can be
// given config scope with withFlashScope.
type flashFixture struct {
	r     *Runner
	db    *db.DB
	jobID int64
	point db.RestorePoint
}

func newFlashFixture(t *testing.T, files map[string]string) flashFixture {
	t.Helper()
	r, database, storageDir := setupTestRunner(t)
	dest := createLocalDest(t, database, storageDir)
	source := t.TempDir()
	for name, body := range files {
		p := filepath.Join(source, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	jobID, err := database.CreateJob(db.Job{Name: "flash-job", StorageDestID: dest.ID, BackupTypeChain: "full", Enabled: true})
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
	flashSettings, _ := json.Marshal(map[string]any{"path": "/boot", "preset": "flash"})
	if err := database.UpdateJobItemSettings(itemID, string(flashSettings)); err != nil {
		t.Fatal(err)
	}
	return flashFixture{r: r, db: database, jobID: jobID, point: rps[0]}
}

// withFlashScope records scope in the point's metadata, as a Restore Point
// written since scopes exist carries it.
func withFlashScope(t *testing.T, rp db.RestorePoint, scope string) db.RestorePoint {
	t.Helper()
	meta := map[string]any{}
	if rp.Metadata != "" {
		if err := json.Unmarshal([]byte(rp.Metadata), &meta); err != nil {
			t.Fatal(err)
		}
	}
	meta["flash_items"] = map[string]any{"Flash Drive": map[string]any{"flash_scope": scope, "include_logs": false}}
	b, _ := json.Marshal(meta)
	rp.Metadata = string(b)
	return rp
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestFlashRestoreRefusesInPlaceAndBootTargets(t *testing.T) {
	f := newFlashFixture(t, map[string]string{"bzimage": "k", "config/disk.cfg": "startArray=\"yes\"\n"})
	for _, dest := range []string{"", "/boot", "/boot/", "/boot/config", "/mnt/../boot", "//boot/config/plugins/x"} {
		err := f.r.RestoreItem(f.point, "Flash Drive", "folder", dest, "")
		if !errors.Is(err, flash.ErrBootOverwrite) {
			t.Errorf("RestoreItem to %q = %v, want ErrBootOverwrite", dest, err)
		}
		if err := f.r.CheckFlashRestoreTarget(t.Context(), f.point, "Flash Drive", "folder", dest); !errors.Is(err, flash.ErrBootOverwrite) {
			t.Errorf("CheckFlashRestoreTarget(%q) = %v, want ErrBootOverwrite", dest, err)
		}
	}
	// StartRestoreItem (the background entry point) reports the refusal
	// straight away instead of claiming the restore started.
	if err := f.r.StartRestoreItem(context.Background(), f.point, "Flash Drive", "folder", "", ""); !errors.Is(err, flash.ErrBootOverwrite) {
		t.Errorf("StartRestoreItem = %v, want ErrBootOverwrite", err)
	}
}

func TestFlashRestoreFullScopeToStagingSetsStartArrayNo(t *testing.T) {
	f := newFlashFixture(t, map[string]string{
		"bzimage": "kernel", "config/disk.cfg": "startArray=\"yes\"\nspindownDelay=\"0\"\n", "config/super.dat": "slots",
	})
	stage := t.TempDir()
	if err := f.r.RestoreItem(f.point, "Flash Drive", "folder", stage, ""); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(stage, "bzimage")); got != "kernel" {
		t.Errorf("bzimage = %q", got)
	}
	if got := readFile(t, filepath.Join(stage, "config", "disk.cfg")); got != "startArray=\"no\"\nspindownDelay=\"0\"\n" {
		t.Errorf("disk.cfg = %q, want startArray=\"no\"", got)
	}
	if got := readFile(t, filepath.Join(stage, "config", "super.dat")); got != "slots" {
		t.Errorf("super.dat = %q", got)
	}

	// The stored Restore Point is untouched: a second extraction with the
	// safeguard off still gets "yes".
	keep := t.TempDir()
	ctx := withFlashKeepAutostart(context.Background(), true)
	if err := f.r.restoreItemWithReporter(ctx, f.point, "Flash Drive", "folder", keep, "", nil, true, restoreProgressReporter{}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(keep, "config", "disk.cfg")); got != "startArray=\"yes\"\nspindownDelay=\"0\"\n" {
		t.Errorf("kept disk.cfg = %q", got)
	}
}

func TestFlashRestoreConfigScopeKeepsBootLayout(t *testing.T) {
	// A config-scope backup stores entries relative to /boot/config.
	f := newFlashFixture(t, map[string]string{"disk.cfg": "startArray=\"yes\"\n", "ident.cfg": "NAME=\"Tower\"\n"})
	rp := withFlashScope(t, f.point, flash.ScopeConfig)
	stage := t.TempDir()
	if err := f.r.RestoreItem(rp, "Flash Drive", "folder", stage, ""); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(stage, "config", "ident.cfg")); got != "NAME=\"Tower\"\n" {
		t.Errorf("config/ident.cfg = %q", got)
	}
	if got := readFile(t, filepath.Join(stage, "config", "disk.cfg")); got != "startArray=\"no\"\n" {
		t.Errorf("config/disk.cfg = %q", got)
	}
	if _, err := os.Stat(filepath.Join(stage, "disk.cfg")); !os.IsNotExist(err) {
		t.Errorf("config-scope entries must not land at the staging root: %v", err)
	}
}

func TestFlashRestoreSelectiveLeavesDiskCfgAlone(t *testing.T) {
	f := newFlashFixture(t, map[string]string{"bzimage": "k", "config/disk.cfg": "startArray=\"yes\"\n", "config/ident.cfg": "id"})
	stage := t.TempDir()
	// A disk.cfg the restore does not write is not the restore's output.
	if err := os.MkdirAll(filepath.Join(stage, "config"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "config", "disk.cfg"), []byte("startArray=\"yes\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.r.restoreItemWithReporter(context.Background(), f.point, "Flash Drive", "folder", stage, "", []string{"config/ident.cfg"}, false, restoreProgressReporter{}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(stage, "config", "ident.cfg")); got != "id" {
		t.Errorf("ident.cfg = %q", got)
	}
	if got := readFile(t, filepath.Join(stage, "config", "disk.cfg")); got != "startArray=\"yes\"\n" {
		t.Errorf("unrelated disk.cfg rewritten: %q", got)
	}
}

func TestNonFlashFolderIsNotGuarded(t *testing.T) {
	r, database, storageDir := setupTestRunner(t)
	dest := createLocalDest(t, database, storageDir)
	jobID, err := database.CreateJob(db.Job{Name: "plain", StorageDestID: dest.ID, BackupTypeChain: "full", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "plugin-custom", Settings: `{"path":"/boot/config/plugins/demo"}`}); err != nil {
		t.Fatal(err)
	}
	if _, err := database.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "boot-custom", Settings: `{"path":"/boot"}`}); err != nil {
		t.Fatal(err)
	}
	rp := db.RestorePoint{JobID: jobID}
	// A custom folder deeper on the boot drive restores in place as before.
	if err := r.CheckFlashRestoreTarget(t.Context(), rp, "plugin-custom", "folder", ""); err != nil {
		t.Errorf("custom plugin folder = %v, want nil", err)
	}
	// A custom folder of the whole boot drive is treated as one (review
	// finding 1: it may have replaced a Flash Drive item).
	if err := r.CheckFlashRestoreTarget(t.Context(), rp, "boot-custom", "folder", ""); !errors.Is(err, flash.ErrBootOverwrite) {
		t.Errorf("custom /boot folder = %v, want ErrBootOverwrite", err)
	}
	if err := r.CheckFlashRestoreTarget(t.Context(), rp, "anything", "container", ""); err != nil {
		t.Errorf("container = %v, want nil", err)
	}
}

func TestApprovedFlashRestoreRechecksTheBootDrive(t *testing.T) {
	f := newFlashFixture(t, map[string]string{"config/disk.cfg": "startArray=\"yes\"\n"})
	plan := ApprovedRestorePlan{Point: f.point, Item: ItemSelection{ItemType: "folder", ItemName: "Flash Drive"}}
	staging := t.TempDir()
	cases := []struct {
		name string
		work FolderRestoreWork
		want bool // true = refused
	}{
		{"captured before the item was flash", FolderRestoreWork{Target: engineTarget(staging, false)}, true},
		{"original location", FolderRestoreWork{Target: engineTarget("/boot", true), Flash: true}, true},
		{"boot as flash root", FolderRestoreWork{Target: engineTarget(staging, false), Flash: true, FlashRoot: "/boot"}, true},
		{"resolved onto boot", FolderRestoreWork{Target: engineTarget("/boot/config", false), Flash: true, FlashRoot: staging}, true},
		{"staging", FolderRestoreWork{Target: engineTarget(staging, false), Flash: true, FlashRoot: staging}, false},
	}
	for _, c := range cases {
		err := f.r.checkApprovedFlashTarget(plan, c.work)
		if refused := errors.Is(err, flash.ErrBootOverwrite); refused != c.want {
			t.Errorf("%s: err = %v, want refused=%v", c.name, err, c.want)
		}
	}
	// A plain folder plan with no flash marker passes untouched, except over
	// the boot drive's root or config folder.
	plain := plan
	plain.Item.ItemName = "other"
	if err := f.r.checkApprovedFlashTarget(plain, FolderRestoreWork{Target: engineTarget("/boot/config/plugins/demo", true)}); err != nil {
		t.Errorf("non-flash plan = %v", err)
	}
	if err := f.r.checkApprovedFlashTarget(plain, FolderRestoreWork{Target: engineTarget("/boot", true)}); !errors.Is(err, flash.ErrBootDriveRoot) {
		t.Errorf("non-flash plan over /boot = %v, want ErrBootDriveRoot", err)
	}
}

func engineTarget(p string, original bool) engine.ReviewedFolderTarget {
	return engine.ReviewedFolderTarget{Configured: p, Resolved: p, Original: original}
}

func TestPreflightBlocksFlashBootOverwrite(t *testing.T) {
	f := newFlashFixture(t, map[string]string{"bzimage": "k"})
	job, err := f.db.GetJob(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	find := func(res PreflightResult) (PreflightCheck, bool) {
		for _, c := range res.Checks {
			if c.ID == "boot_drive" {
				return c, true
			}
		}
		return PreflightCheck{}, false
	}
	for _, opts := range []PreflightRestoreOptions{
		{},
		{Items: []string{"Flash Drive"}},
		{Items: []string{"Flash Drive"}, Destination: "/boot/config"},
	} {
		res := f.r.PreflightRestore(t.Context(), job, f.point, opts)
		c, ok := find(res)
		if !ok || c.Status != "fail" || res.OK || !strings.Contains(c.Detail, "boot drive") {
			t.Errorf("%+v: check=%+v ok=%v result.OK=%v", opts, c, ok, res.OK)
		}
	}
	res := f.r.PreflightRestore(t.Context(), job, f.point, PreflightRestoreOptions{Items: []string{"Flash Drive"}, Destination: t.TempDir()})
	if c, ok := find(res); !ok || c.Status != "ok" {
		t.Errorf("staging destination: %+v %v", c, ok)
	}

	// A selection without a Flash Drive Backup gets no boot-drive check.
	other := f.point
	other.Metadata = `{"item_types":{"x":"container"},"item_sizes":{"x":1}}`
	if c, ok := find(f.r.PreflightRestore(t.Context(), job, other, PreflightRestoreOptions{})); ok {
		t.Errorf("non-flash selection got %+v", c)
	}
}

func TestRestoreFlashItemReportsEveryStep(t *testing.T) {
	r, _, _ := setupTestRunner(t)
	ctx := context.Background()
	full := flash.Options{Scope: flash.ScopeFull}

	// A config-scope extraction whose config folder is a link to the boot
	// drive is refused before anything is written.
	linked := t.TempDir()
	if err := os.Symlink("/boot/config", filepath.Join(linked, "config")); err != nil {
		t.Fatal(err)
	}
	called := false
	err := r.restoreFlashItem(ctx, flash.Options{Scope: flash.ScopeConfig}, linked, nil, 0, func(string) error { called = true; return nil })
	if !errors.Is(err, flash.ErrBootOverwrite) || called {
		t.Errorf("config linked to the boot drive = %v (restore called %v), want ErrBootOverwrite", err, called)
	}

	failed := errors.New("restore failed")
	if err := r.restoreFlashItem(ctx, full, t.TempDir(), nil, 0, func(string) error { return failed }); !errors.Is(err, failed) {
		t.Errorf("restore failure = %v", err)
	}

	// A restored disk.cfg that is not a regular file is never rewritten.
	odd := t.TempDir()
	err = r.restoreFlashItem(ctx, full, odd, nil, 0, func(dest string) error {
		return os.MkdirAll(filepath.Join(dest, "config", "disk.cfg"), 0o750)
	})
	if err == nil || !strings.Contains(err.Error(), "startArray safeguard") {
		t.Errorf("disk.cfg as a folder = %v", err)
	}
}

func TestStageFlashExportRefusals(t *testing.T) {
	f := newFlashFixture(t, map[string]string{"bzimage": "k"})
	ctx := context.Background()
	if _, err := f.r.StageFlashExport(ctx, f.point, "not-flash", "", nil, false); !errors.Is(err, ErrNotFlashBackup) {
		t.Errorf("non-flash item = %v, want ErrNotFlashBackup", err)
	}
}

func TestFlashChecksReportADatabaseFailure(t *testing.T) {
	f := newFlashFixture(t, map[string]string{"bzimage": "k"})
	job, err := f.db.GetJob(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.r.StageFlashExport(context.Background(), f.point, "Flash Drive", "", nil, false); err == nil {
		t.Error("StageFlashExport with a closed database succeeded")
	}
	plan := ApprovedRestorePlan{Point: f.point, Item: ItemSelection{ItemType: "folder", ItemName: "Flash Drive"}}
	if err := f.r.checkApprovedFlashTarget(plan, FolderRestoreWork{Target: engineTarget(t.TempDir(), false)}); err == nil {
		t.Error("checkApprovedFlashTarget with a closed database succeeded")
	}
	res := f.r.PreflightRestore(t.Context(), job, f.point, PreflightRestoreOptions{Items: []string{"Flash Drive"}, Destination: t.TempDir()})
	failed := false
	for _, c := range res.Checks {
		failed = failed || (c.ID == "boot_drive" && c.Status == "fail")
	}
	if !failed || res.OK {
		t.Errorf("boot_drive with a closed database did not fail: %+v", res.Checks)
	}
}

func TestApprovedFlashRestoreRefusesBeforeStaging(t *testing.T) {
	f := newFlashFixture(t, map[string]string{"config/disk.cfg": "startArray=\"yes\"\n"})
	approved := &ApprovedRestore{Plan: ApprovedRestorePlan{Point: f.point, Item: ItemSelection{ItemType: "folder", ItemName: "Flash Drive"}}}
	work := FolderRestoreWork{Target: engineTarget("/boot", true), Flash: true}
	if err := work.restore(context.Background(), f.r, approved, "", restoreProgressReporter{}); !errors.Is(err, flash.ErrBootOverwrite) {
		t.Errorf("approved in-place flash restore = %v, want ErrBootOverwrite", err)
	}
}
