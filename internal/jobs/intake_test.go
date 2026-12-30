package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/runner"
)

// fakeRunner records what Job Intake asked the runner to do, and reports
// whatever run status a test sets up.
type fakeRunner struct {
	status     runner.RunStatus
	cancelled  []int64
	cleanups   int
	broadcasts []map[string]any
}

func (f *fakeRunner) Status() runner.RunStatus { return f.status }

func (f *fakeRunner) CancelJob(jobID int64) error {
	f.cancelled = append(f.cancelled, jobID)
	return nil
}

func (f *fakeRunner) ForgetJobSnapshotsAsync(int64, string, db.StorageDestination, []db.RestorePoint) {
}

func (f *fakeRunner) SetJobFilesDeleted(int64, bool) {}

func (f *fakeRunner) CleanupJobStorageAsync(int64, string, db.StorageDestination, []string) {
	f.cleanups++
}

func (f *fakeRunner) Broadcast(data map[string]any) {
	f.broadcasts = append(f.broadcasts, data)
}

// effects counts each step of the chain a successful Job write must run.
type effects struct {
	reloads int
	flushes int
	runner  *fakeRunner
}

func newIntake(t *testing.T) (*Intake, *db.DB, *effects) {
	t.Helper()
	d, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("opening db: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	e := &effects{runner: &fakeRunner{}}
	i := New(d, e.runner,
		func() error { e.reloads++; return nil },
		func() { e.flushes++ },
		nil)
	return i, d, e
}

func validJob() db.Job {
	j := db.DefaultJob()
	j.Name = "nightly"
	j.Schedule = "0 3 * * *"
	return j
}

// TestCreateRunsTheWholeEffectChain is the regression test for the defect that
// motivated this module: a Job created outside the REST handler was persisted
// but never handed to the scheduler, so it silently never ran. The scheduler
// does not reload on its own, so a missed reload means the Job is dead until
// the daemon restarts.
func TestCreateRunsTheWholeEffectChain(t *testing.T) {
	i, _, e := newIntake(t)

	job, _, err := i.Create(validJob(), nil)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if job.ID == 0 {
		t.Error("Create returned a job with no ID")
	}
	if e.reloads != 1 {
		t.Errorf("scheduler reloads = %d, want 1 — the job would never run", e.reloads)
	}
	if e.flushes != 1 {
		t.Errorf("config flushes = %d, want 1 — the job would not survive a reboot", e.flushes)
	}
	if len(e.runner.broadcasts) != 1 {
		t.Fatalf("broadcasts = %d, want 1", len(e.runner.broadcasts))
	}
	if got := e.runner.broadcasts[0]["entity"]; got != "job" {
		t.Errorf("broadcast entity = %v, want \"job\"", got)
	}
}

// TestUpdateAndDeleteAlsoRunTheEffectChain pins the same guarantee on the other
// two writes. A schedule changed by Update, or a Job removed by Delete, is just
// as invisible to a stale scheduler as a newly created one.
func TestUpdateAndDeleteAlsoRunTheEffectChain(t *testing.T) {
	i, _, e := newIntake(t)
	job, _, err := i.Create(validJob(), nil)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	job.Schedule = "0 5 * * *"
	if _, _, err := i.Update(job.ID, job, nil); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if e.reloads != 2 || e.flushes != 2 {
		t.Errorf("after Update: reloads=%d flushes=%d, want 2 and 2", e.reloads, e.flushes)
	}

	if _, err := i.Delete(job.ID, DeleteOptions{}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if e.reloads != 3 || e.flushes != 3 {
		t.Errorf("after Delete: reloads=%d flushes=%d, want 3 and 3", e.reloads, e.flushes)
	}
}

// TestDeleteRefusesDuringRestore is the safety invariant that used to live only
// in the REST handler, leaving every other caller free to delete a Job while a
// restore for it was mid-write — which both interrupts the write and
// cascade-deletes the restore's own records.
func TestDeleteRefusesDuringRestore(t *testing.T) {
	i, d, e := newIntake(t)
	job, _, err := i.Create(validJob(), nil)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	e.runner.status = runner.RunStatus{Active: true, JobID: job.ID, RunType: "restore"}

	if _, err := i.Delete(job.ID, DeleteOptions{}); !errors.Is(err, ErrRestoreInProgress) {
		t.Fatalf("Delete during restore = %v, want ErrRestoreInProgress", err)
	}
	if _, err := d.GetJob(job.ID); err != nil {
		t.Errorf("job was deleted despite the refusal: %v", err)
	}
	if e.reloads != 1 {
		t.Errorf("a refused delete must not run the effect chain; reloads = %d, want 1", e.reloads)
	}
}

// TestDeleteCancelsARunningBackup covers the other half of that guard: a Job
// that is merely running is cancelled rather than refused, so its goroutine
// does not keep writing after the rows are gone (issue #235).
func TestDeleteCancelsARunningBackup(t *testing.T) {
	i, _, e := newIntake(t)
	job, _, err := i.Create(validJob(), nil)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	e.runner.status = runner.RunStatus{Active: true, JobID: job.ID, RunType: "backup"}

	if _, err := i.Delete(job.ID, DeleteOptions{}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if len(e.runner.cancelled) == 0 {
		t.Error("running backup was not cancelled before the rows were removed")
	}
}

// TestRejectedWriteRunsNoEffects guards against the module reporting a change
// that never happened — a spurious reload or broadcast would make clients
// re-fetch state that did not move.
func TestRejectedWriteRunsNoEffects(t *testing.T) {
	i, _, e := newIntake(t)
	bad := validJob()
	bad.Name = "   "

	if _, _, err := i.Create(bad, nil); err == nil {
		t.Fatal("Create with a blank name succeeded, want rejection")
	}
	if e.reloads != 0 || e.flushes != 0 || len(e.runner.broadcasts) != 0 {
		t.Errorf("a rejected write ran effects: reloads=%d flushes=%d broadcasts=%d",
			e.reloads, e.flushes, len(e.runner.broadcasts))
	}
}

// TestValidationErrorsAreCallerFaults checks the error classification adapters
// depend on. A ValidationError becomes a 400 or an MCP tool error; anything
// else must stay a server fault, so misclassifying one sends the operator
// hunting for a config mistake during an outage.
func TestValidationErrorsAreCallerFaults(t *testing.T) {
	i, _, _ := newIntake(t)

	cases := []struct {
		name      string
		mutate    func(*db.Job)
		wantField string
	}{
		{"blank name", func(j *db.Job) { j.Name = "  " }, "name"},
		{"overlong name", func(j *db.Job) { j.Name = strings.Repeat("a", MaxJobNameLen+1) }, "name"},
		{"bad schedule", func(j *db.Job) { j.Schedule = "not a cron" }, "schedule"},
		{"bad enum", func(j *db.Job) { j.Encryption = "aes" }, "encryption"},
		{"negative retention", func(j *db.Job) { j.RetentionCount = -1 }, "retention_count"},
		{"missing dest", func(j *db.Job) { j.StorageDestID = 999999 }, "storage_dest_id"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job := validJob()
			tc.mutate(&job)
			_, _, err := i.Create(job, nil)
			ve, ok := IsValidation(err)
			if !ok {
				t.Fatalf("Create = %v, want a ValidationError", err)
			}
			if ve.Field != tc.wantField {
				t.Errorf("Field = %q, want %q", ve.Field, tc.wantField)
			}
		})
	}
}

// TestNormalizeClampsRatherThanRejects pins the fields that are deliberately
// corrected instead of refused. Job.EffectiveUploadConcurrency relies on this
// contract, so rejecting these would break it.
func TestNormalizeClampsRatherThanRejects(t *testing.T) {
	i, _, _ := newIntake(t)

	job := validJob()
	job.Schedule = "  0 3 * * *  "
	job.MaxParallelUploads = 999
	job.Compression = "none"
	job.CompressionLevel = "best"

	saved, _, err := i.Create(job, nil)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if saved.MaxParallelUploads != maxParallelUploadsLimit {
		t.Errorf("MaxParallelUploads = %d, want clamped to %d", saved.MaxParallelUploads, maxParallelUploadsLimit)
	}
	if saved.CompressionLevel != "" {
		t.Errorf("CompressionLevel = %q, want cleared for non-gzip/zstd", saved.CompressionLevel)
	}
	if saved.Schedule != "0 3 * * *" {
		t.Errorf("Schedule = %q, want trimmed", saved.Schedule)
	}
}

// TestWhitespaceScheduleBecomesManualOnly is the specific normalisation that a
// caller cannot be trusted to do: a whitespace-only schedule passes
// ValidateSchedule (which trims internally) but, if persisted verbatim, makes
// the scheduler's `Schedule != ""` check try to cron-parse "   ", fail, and
// leave the Job marked scheduled while never running.
func TestWhitespaceScheduleBecomesManualOnly(t *testing.T) {
	i, _, _ := newIntake(t)
	job := validJob()
	job.Schedule = "   "

	saved, _, err := i.Create(job, nil)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if saved.Schedule != "" {
		t.Errorf("Schedule = %q, want \"\" (manual-only)", saved.Schedule)
	}
}

// TestUpdateMissingJobIsNotFound pins the guard against a silent no-op:
// UpdateJob is an UPDATE … WHERE that does not error on zero rows.
func TestUpdateMissingJobIsNotFound(t *testing.T) {
	i, _, e := newIntake(t)
	if _, _, err := i.Update(4242, validJob(), nil); !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("Update of a missing job = %v, want ErrJobNotFound", err)
	}
	if e.reloads != 0 || e.flushes != 0 || len(e.runner.broadcasts) != 0 {
		t.Fatalf("missing update ran effects: %+v", e)
	}
}

// TestUpdateWithNilItemsKeepsPersistedItems pins the contract that a request
// omitting items edits the Job without destroying its items.
func TestUpdateWithNilItemsKeepsPersistedItems(t *testing.T) {
	i, _, _ := newIntake(t)
	job, items, err := i.Create(validJob(), []db.JobItem{
		{ItemType: "container", ItemName: "keep-me", ItemID: "keep-me"},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("Create returned %d items, want 1", len(items))
	}

	job.Name = "renamed"
	_, after, err := i.Update(job.ID, job, nil)
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if len(after) != 1 || after[0].ItemName != "keep-me" {
		t.Errorf("items after a nil-items update = %#v, want the persisted item untouched", after)
	}
}

// TestDefaultJobMatchesTheEnumAllowLists guards the shared defaults against
// drifting out of the sets Job Intake accepts — a default that fails
// validation would reject every Job that relied on it.
func TestDefaultJobMatchesTheEnumAllowLists(t *testing.T) {
	d := db.DefaultJob()
	for field, value := range map[string]string{
		"backup_type_chain": d.BackupTypeChain,
		"compression":       d.Compression,
		"encryption":        d.Encryption,
		"container_mode":    d.ContainerMode,
		"notify_on":         d.NotifyOn,
	} {
		if err := validateEnum(field, value); err != nil {
			t.Errorf("DefaultJob().%s: %v", field, err)
		}
	}
}

// failItemInserts makes any job_items insert carrying the sentinel name fail,
// so the partial-write recovery paths can be exercised through the module's
// own interface rather than by reaching past it.
func failItemInserts(t *testing.T, d *db.DB) {
	t.Helper()
	_, err := d.Exec(`CREATE TRIGGER fail_boom BEFORE INSERT ON job_items
		WHEN NEW.item_name = 'boom'
		BEGIN SELECT RAISE(ABORT, 'boom'); END;`)
	if err != nil {
		t.Fatalf("installing trigger: %v", err)
	}
}

func item(name string) db.JobItem {
	return db.JobItem{ItemType: "container", ItemName: name, ItemID: name}
}

// A Job and its items are one unit to the caller. A failed item insert used to
// leave the Job row behind holding only the items that made it in — a Job that
// looks configured in the UI but backs up the wrong set of things.
func TestCreateLeavesNothingBehindWhenAnItemFails(t *testing.T) {
	i, d, e := newIntake(t)
	failItemInserts(t, d)

	_, _, err := i.Create(validJob(), []db.JobItem{item("plex"), item("boom")})
	if err == nil {
		t.Fatal("expected the failing item insert to surface")
	}

	jobs, listErr := d.ListJobs()
	if listErr != nil {
		t.Fatalf("listing jobs: %v", listErr)
	}
	if len(jobs) != 0 {
		t.Fatalf("half-built job survived the failure: %+v", jobs)
	}
	if items, err := d.ListJobItems(t.Context()); err != nil || len(items) != 0 {
		t.Fatalf("items after create failure = %v, error = %v", items, err)
	}
	if e.reloads != 0 || e.flushes != 0 || len(e.runner.broadcasts) != 0 {
		t.Fatalf("effects ran for a write that failed: %+v", e)
	}
}

func TestFailedUpdatePreservesTheJobAndItems(t *testing.T) {
	for _, tt := range []struct{ name, trigger, wantError string }{
		{"insert", `CREATE TRIGGER fail_item_insert BEFORE INSERT ON job_items
			WHEN NEW.item_name = 'boom' BEGIN SELECT RAISE(ABORT, 'item insert failed'); END`, "item insert failed"},
		{"delete", `CREATE TRIGGER fail_item_delete BEFORE DELETE ON job_items
			BEGIN SELECT RAISE(ABORT, 'item delete failed'); END`, "item delete failed"},
		{"commit", `CREATE TABLE commit_failure (
			job_id INTEGER REFERENCES jobs(id) DEFERRABLE INITIALLY DEFERRED);
			CREATE TRIGGER fail_job_commit AFTER INSERT ON job_items
			BEGIN INSERT INTO commit_failure (job_id) VALUES (-1); END;`, "commit job mutation"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i, d, e := newIntake(t)
			job := validJob()
			job.StorageDestID = createLocalDest(t, d, "old", `{"path":"/mnt/old"}`)
			first, second := item("plex"), item("sonarr")
			first.Settings, second.SortOrder = `{"option":true}`, 1
			created, items, err := i.Create(job, []db.JobItem{first, second})
			if err != nil {
				t.Fatal(err)
			}
			if err := d.MarkJobItemsMissing([]int64{items[0].ID}, "2026-11-01 01:00:00"); err != nil {
				t.Fatal(err)
			}
			before, err := d.GetJob(created.ID)
			if err != nil {
				t.Fatal(err)
			}
			beforeItems, err := d.GetJobItems(created.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := d.Exec(tt.trigger); err != nil {
				t.Fatal(err)
			}
			updated := before
			updated.Name, updated.Schedule, updated.RetentionCount = "edited", "0 5 * * *", before.RetentionCount+1
			updated.StorageDestID = createLocalDest(t, d, "new", `{"path":"/mnt/new"}`)
			if _, _, err := i.Update(created.ID, updated, []db.JobItem{item("radarr"), item("boom")}); err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("expected injected %s failure, got %v", tt.name, err)
			}
			after, err := d.GetJob(created.ID)
			if err != nil {
				t.Fatal(err)
			}
			afterItems, err := d.GetJobItems(created.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(after, before) || !reflect.DeepEqual(afterItems, beforeItems) {
				t.Fatalf("failed update changed persisted state: job = %+v, items = %+v", after, afterItems)
			}
			if e.reloads != 1 || e.flushes != 1 || len(e.runner.broadcasts) != 1 {
				t.Fatalf("failed update ran effects: %+v", e)
			}
		})
	}
}

func TestIntakeRefusesUnsafeItemPaths(t *testing.T) {
	i, d, _ := newIntake(t)
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "s", Type: "local", Config: `{"path":"/mnt/x"}`})
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "share")
	if err := os.Symlink("/etc", link); err != nil {
		t.Fatal(err)
	}
	settings, err := json.Marshal(map[string]string{"path": link})
	if err != nil {
		t.Fatal(err)
	}
	for name, item := range map[string]db.JobItem{
		"plugin traversal": {ItemType: "plugin", ItemName: "../../etc"},
		"plugin dot":       {ItemType: "plugin", ItemName: "."},
		"folder symlink":   {ItemType: "folder", ItemName: "f", Settings: string(settings)},
	} {
		job := db.Job{Name: "j-" + strings.ReplaceAll(name, " ", "-"), StorageDestID: destID, Schedule: "0 0 * * *", BackupTypeChain: "full", Compression: "none"}
		if _, _, err := i.Create(job, []db.JobItem{item}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestIntakeEnablesUnlockedMigratedJobs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.db")
	d, err := db.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	destID := createLocalDest(t, d, "vault-dest", `{"path":"/mnt/vault-backups"}`)
	legacyDestID, err := d.CreateStorageDestination(db.StorageDestination{
		Name:            "legacy-ro",
		Type:            "local",
		Config:          `{"path":"/mnt/legacy-backups"}`,
		ReadOnly:        true,
		MigrationSource: "appdata.backup",
	})
	if err != nil {
		t.Fatalf("CreateStorageDestination legacy: %v", err)
	}

	// Seed a newly migrated unlocked Job and a previously locked migrated Job,
	// plus a read-only Imported History Job.
	newMigrated, _, err := d.CreateJobWithItems(context.Background(), db.Job{
		Name:               "Migrated AppData",
		Enabled:            false,
		Schedule:           "0 3 * * 0",
		BackupTypeChain:    "full",
		Compression:        "zstd",
		Encryption:         "none",
		ContainerMode:      "one_by_one",
		VMMode:             "snapshot",
		NotifyOn:           "failure",
		StorageDestID:      destID,
		JobKind:            db.JobKindMigrationProduction,
		MigrationSessionID: 1,
		ScheduleLocked:     false,
	}, nil, nil)
	if err != nil {
		t.Fatalf("create new migrated job: %v", err)
	}

	oldLocked, _, err := d.CreateJobWithItems(context.Background(), db.Job{
		Name:               "Previously Locked Migrated",
		Enabled:            false,
		Schedule:           "0 4 * * 0",
		BackupTypeChain:    "full",
		Compression:        "zstd",
		Encryption:         "none",
		ContainerMode:      "one_by_one",
		VMMode:             "snapshot",
		NotifyOn:           "failure",
		StorageDestID:      destID,
		JobKind:            db.JobKindMigrationProduction,
		MigrationSessionID: 1,
		ScheduleLocked:     true,
	}, nil, nil)
	if err != nil {
		t.Fatalf("create old locked job: %v", err)
	}

	legacyHist, _, err := d.CreateJobWithItems(context.Background(), db.Job{
		Name:               "Imported History",
		Enabled:            false,
		BackupTypeChain:    "full",
		Compression:        "zstd",
		Encryption:         "none",
		ContainerMode:      "one_by_one",
		VMMode:             "snapshot",
		NotifyOn:           "failure",
		StorageDestID:      legacyDestID,
		JobKind:            db.JobKindLegacyHistory,
		MigrationSessionID: 1,
		ScheduleLocked:     true,
	}, nil, nil)
	if err != nil {
		t.Fatalf("create legacy history job: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Re-open to run the #807 unlock data migration.
	d2, err := db.Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = d2.Close() })
	intake := New(d2, nil, nil, nil, nil)

	// 1. Newly migrated unlocked Job can be enabled cleanly without ErrScheduleLocked.
	newMigrated.Enabled = true
	savedNew, _, err := intake.Update(newMigrated.ID, newMigrated, nil)
	if err != nil {
		t.Fatalf("enabling newly migrated job failed: %v", err)
	}
	if !savedNew.Enabled || savedNew.ScheduleLocked {
		t.Errorf("new migrated job = (Enabled=%v, ScheduleLocked=%v), want (true, false)", savedNew.Enabled, savedNew.ScheduleLocked)
	}

	// 2. Previously schedule-locked migrated Job unlocked by DB migration can be enabled cleanly.
	oldLocked.Enabled = true
	savedOld, _, err := intake.Update(oldLocked.ID, oldLocked, nil)
	if err != nil {
		t.Fatalf("enabling upgraded previously-locked job failed: %v", err)
	}
	if !savedOld.Enabled || savedOld.ScheduleLocked {
		t.Errorf("upgraded migrated job = (Enabled=%v, ScheduleLocked=%v), want (true, false)", savedOld.Enabled, savedOld.ScheduleLocked)
	}

	// 3. Read-only Imported History Job remains refused from being enabled.
	legacyHist.Enabled = true
	if _, _, err := intake.Update(legacyHist.ID, legacyHist, nil); err == nil {
		t.Fatal("expected enabling legacy_history job to be refused")
	}
}

type effectOrderRunner struct {
	fakeRunner
	recordBroadcast func()
}

func (r *effectOrderRunner) Broadcast(map[string]any) {
	r.recordBroadcast()
}

func TestMutationReturnsStoredRecordsAndRunsEffectsAfterCommit(t *testing.T) {
	i, d, _ := newIntake(t)
	created := validJob()
	created.SourceID = 123 // Job Intake persists source ownership only through replication.
	created.AnomalySensitivity = "strict"
	var order []string
	var readErr error
	var gotName string
	var gotItems int
	wantName := created.Name
	i.reload = func() error {
		order = append(order, "reload")
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		readErr = d.QueryRowContext(ctx, `SELECT name, (SELECT COUNT(*) FROM job_items WHERE job_id = jobs.id)
			FROM jobs WHERE name = ?`, wantName).Scan(&gotName, &gotItems)
		return errors.New("injected reload failure")
	}
	i.onChange = func() { order = append(order, "flush") }
	i.runner = &effectOrderRunner{recordBroadcast: func() { order = append(order, "broadcast") }}
	assertCommitted := func(saved db.Job, items []db.JobItem, wantItems int) {
		t.Helper()
		if readErr != nil || gotName != wantName || gotItems != wantItems {
			t.Fatalf("reload saw job %q and %d items, error %v", gotName, gotItems, readErr)
		}
		if !reflect.DeepEqual(order, []string{"reload", "flush", "broadcast"}) {
			t.Fatalf("effects = %v", order)
		}
		got, err := d.GetJob(saved.ID)
		if err != nil || !reflect.DeepEqual(got, saved) {
			t.Fatalf("returned job differs from stored job: %+v, %v", got, err)
		}
		persisted, err := d.GetJobItems(saved.ID)
		if err != nil || !reflect.DeepEqual(persisted, items) || len(items) != wantItems {
			t.Fatalf("returned items differ from stored selection: %v, %v", persisted, err)
		}
	}
	saved, items, err := i.Create(created, []db.JobItem{item("first")})
	if err != nil {
		t.Fatal(err)
	}
	if saved.CreatedAt.IsZero() || saved.UpdatedAt.IsZero() || saved.SourceID != 0 {
		t.Fatalf("create did not return persisted values: %+v", saved)
	}
	if saved.AnomalySensitivity != created.AnomalySensitivity {
		t.Fatalf("created Job sensitivity = %q, want %q", saved.AnomalySensitivity, created.AnomalySensitivity)
	}
	assertCommitted(saved, items, 1)

	order = nil
	wantName = "renamed"
	saved.Name = wantName
	saved, items, err = i.Update(saved.ID, saved, []db.JobItem{})
	if err != nil {
		t.Fatal(err)
	}
	assertCommitted(saved, items, 0)
}

// A Notification Channel selection naming a missing channel is the caller's
// fault on create and update (#783), and leaves nothing behind.
func TestUnknownNotificationChannelIsAValidationError(t *testing.T) {
	i, d, _ := newIntake(t)
	ids := []int64{4242}
	job := validJob()
	job.NotificationChannelIDs = &ids
	_, _, err := i.Create(job, nil)
	if ve, ok := IsValidation(err); !ok || ve.Field != "notification_channel_ids" {
		t.Fatalf("create err = %v", err)
	}
	if jobs, _ := d.ListJobs(); len(jobs) != 0 {
		t.Fatalf("a rejected create left %d jobs", len(jobs))
	}
	saved, _, err := i.Create(validJob(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := i.Update(saved.ID, job, nil); err == nil {
		t.Fatal("update with an unknown channel succeeded")
	} else if _, ok := IsValidation(err); !ok {
		t.Fatalf("update err = %v", err)
	}
}

func TestTooManyNotificationChannelsIsAValidationError(t *testing.T) {
	i, _, _ := newIntake(t)
	ids := make([]int64, db.MaxJobNotificationChannels+1)
	for n := range ids {
		ids[n] = int64(n + 1)
	}
	job := validJob()
	job.NotificationChannelIDs = &ids
	_, _, err := i.Create(job, nil)
	ve, ok := IsValidation(err)
	if !ok || ve.Field != "notification_channel_ids" || !strings.Contains(ve.Message, "at most 32") || strings.Contains(ve.Message, "does not exist") {
		t.Fatalf("err = %v", err)
	}
}

// A delete resolves the Job's open Anomalies, so clients showing them must
// refetch (#989). A refused delete resolves nothing.
func TestDeleteTellsClientsItsAnomaliesResolved(t *testing.T) {
	i, _, e := newIntake(t)
	job, _, err := i.Create(validJob(), nil)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	resolved := func() (events []map[string]any) {
		for _, msg := range e.runner.broadcasts {
			if msg["type"] == "anomaly.bulk_resolved" {
				events = append(events, msg)
			}
		}
		return events
	}

	e.runner.status = runner.RunStatus{Active: true, JobID: job.ID, RunType: "restore"}
	if _, err := i.Delete(job.ID, DeleteOptions{}); !errors.Is(err, ErrRestoreInProgress) {
		t.Fatalf("Delete during restore = %v, want ErrRestoreInProgress", err)
	}
	if got := resolved(); len(got) != 0 {
		t.Fatalf("refused delete broadcast %v", got)
	}

	e.runner.status = runner.RunStatus{}
	if _, err := i.Delete(job.ID, DeleteOptions{}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	got := resolved()
	if len(got) != 1 {
		t.Fatalf("bulk_resolved events = %v, want one", got)
	}
	if data, _ := got[0]["data"].(map[string]any); data["job_id"] != job.ID {
		t.Errorf("event data = %v, want job_id %d", got[0]["data"], job.ID)
	}
}
