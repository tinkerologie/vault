package destinations

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/jobs"
	"github.com/tinkerologie/vault/internal/maintlock"
	"github.com/tinkerologie/vault/internal/runner"
)

var deleteEffects = []string{"flush", "config_changed:storage", "config_changed:jobs", "anomaly.bulk_resolved"}

// writeBackup puts one classic backup run under root and returns its manifest.
func writeBackup(t *testing.T, root string) string {
	t.Helper()
	manifest := filepath.Join(root, "job", "run", "manifest.json")
	writeFile(t, manifest, `{"job_name":"job","run_id":1,"backup_type":"full","items_done":1}`)
	return manifest
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Stat(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return err == nil
}

// addJob saves an enabled Job with primary as its Primary Destination.
func addJob(t *testing.T, d *db.DB, name string, primary int64) int64 {
	t.Helper()
	id, err := d.CreateJob(db.Job{Name: name, StorageDestID: primary, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// addPoint records a Restore Point of jobID stored on dest at path.
func addPoint(t *testing.T, d *db.DB, jobID, dest int64, path string) {
	t.Helper()
	run, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "success", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateRestorePoint(db.RestorePoint{
		JobRunID: run, JobID: jobID, StorageDestID: dest, BackupType: "full", StoragePath: path, Metadata: "{}",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDelete(t *testing.T) {
	for _, files := range []bool{false, true} {
		t.Run(fmt.Sprintf("files %v", files), func(t *testing.T) {
			i, d, e := newIntake(t)
			root := t.TempDir()
			dest := create(t, i, db.StorageDestination{Name: "nas", Type: "local", Config: localConfig(root)})
			backup, foreign := writeBackup(t, root), filepath.Join(root, "photos", "keep.txt")
			writeFile(t, foreign, "keep")
			e.take()

			out, err := i.Delete(dest.ID, DeleteOptions{Files: files})
			if err != nil || out != (Deleted{}) {
				t.Fatalf("Delete = %+v, %v", out, err)
			}
			if _, err := d.GetStorageDestination(dest.ID); !errors.Is(err, db.ErrNotFound) {
				t.Errorf("record read = %v, want it deleted", err)
			}
			if exists(t, backup) == files || !exists(t, foreign) {
				t.Errorf("backup kept %v, other file kept %v", exists(t, backup), exists(t, foreign))
			}
			if got := e.take(); !slices.Equal(got, deleteEffects) {
				t.Errorf("effects = %v, want %v", got, deleteEffects)
			}
		})
	}
}

// A refused delete leaves the record, the backup files and the Jobs alone, and
// runs no effect.
func TestRefusedDeleteRemovesNothing(t *testing.T) {
	plain := func(t *testing.T, root string) db.StorageDestination {
		return db.StorageDestination{Name: "nas", Type: "local", Config: localConfig(root)}
	}
	inUse := func(want InUseError) func(error) bool {
		return func(err error) bool {
			got, ok := errors.AsType[*InUseError](err)
			return ok && *got == want
		}
	}
	is := func(want error) func(error) bool { return func(err error) bool { return errors.Is(err, want) } }
	for _, tt := range []struct {
		name  string
		setup func(t *testing.T, i *Intake, d *db.DB, root string, id int64)
		opts  []DeleteOptions
		want  func(error) bool
	}{
		{
			"read-only legacy", func(t *testing.T, _ *Intake, d *db.DB, _ string, id int64) {
				if _, err := d.Exec(`UPDATE storage_destinations SET read_only = 1, migration_source = 'appdata.backup' WHERE id = ?`, id); err != nil {
					t.Fatal(err)
				}
			},
			[]DeleteOptions{{}, {Files: true}, {Force: true, Files: true}}, is(ErrReadOnlyLegacyDelete),
		},
		{
			"held by a Backup Run", func(t *testing.T, _ *Intake, d *db.DB, _ string, id int64) {
				t.Cleanup(maintlock.HoldDestination(d, id))
			},
			[]DeleteOptions{{}, {Files: true}, {Force: true, Files: true}}, is(ErrBusy),
		},
		{
			"Primary of a Job", func(t *testing.T, _ *Intake, d *db.DB, _ string, id int64) { addJob(t, d, "daily", id) },
			[]DeleteOptions{{}, {Files: true}}, inUse(InUseError{PrimaryJobs: 1}),
		},
		{
			"holds Restore Points", func(t *testing.T, _ *Intake, d *db.DB, _ string, id int64) {
				addPoint(t, d, addJob(t, d, "moved", seed(t, d, local(t, "elsewhere"))), id, "job/run")
			},
			[]DeleteOptions{{}, {Files: true}}, inUse(InUseError{RestorePoints: 1}),
		},
		{
			"another Destination stores there too", func(t *testing.T, _ *Intake, d *db.DB, root string, _ int64) {
				seed(t, d, db.StorageDestination{Name: "twin", Type: "local", Config: localConfig(root)})
			},
			[]DeleteOptions{{Files: true}, {Force: true, Files: true}}, is(runner.ErrCleanupUnavailable),
		},
		{
			"no Runner", func(_ *testing.T, i *Intake, _ *db.DB, _ string, _ int64) { i.runner = nil },
			[]DeleteOptions{{Files: true}, {Force: true, Files: true}}, is(ErrNoRunner),
		},
		{
			"the uses cannot be counted", func(t *testing.T, _ *Intake, d *db.DB, _ string, _ int64) {
				if _, err := d.Exec(`DROP TABLE restore_points`); err != nil {
					t.Fatal(err)
				}
			},
			[]DeleteOptions{{}, {Files: true}, {Force: true, Files: true}},
			func(err error) bool { return err != nil && strings.Contains(err.Error(), "restore_points") },
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i, d, e := newIntake(t)
			root := t.TempDir()
			id := seed(t, d, plain(t, root))
			backup := writeBackup(t, root)
			tt.setup(t, i, d, root, id)
			before, err := d.ListJobs()
			if err != nil {
				t.Fatal(err)
			}
			for _, opts := range tt.opts {
				if out, err := i.Delete(id, opts); !tt.want(err) || out != (Deleted{}) {
					t.Errorf("Delete %+v = %+v, %v", opts, out, err)
				}
				if _, err := d.GetStorageDestination(id); err != nil {
					t.Errorf("Delete %+v removed the record: %v", opts, err)
				}
				if !exists(t, backup) {
					t.Fatalf("Delete %+v removed backup files", opts)
				}
			}
			after, err := d.ListJobs()
			if err != nil || len(after) != len(before) {
				t.Fatalf("jobs = %d (err %v), want %d", len(after), err, len(before))
			}
			for n := range after {
				if !after[n].Enabled || after[n].StorageDestID != before[n].StorageDestID {
					t.Errorf("a refused delete changed Job %q", after[n].Name)
				}
			}
			if got := e.take(); len(got) != 0 {
				t.Errorf("refused deletes ran %v", got)
			}
		})
	}
}

func TestDeleteOfAMissingDestination(t *testing.T) {
	i, d, _ := newIntake(t)
	if _, err := i.Delete(999, DeleteOptions{}); err != nil {
		t.Errorf("Delete = %v, want nil as before", err)
	}
	if _, err := i.Delete(999, DeleteOptions{Files: true}); !errors.Is(err, ErrNotFound) {
		t.Errorf("Delete with files = %v, want ErrNotFound", err)
	}
	_ = d.Close()
	if _, err := i.Delete(999, DeleteOptions{}); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("Delete on an unreadable database = %v, want the read failure", err)
	}
}

func TestDeleteDetachesSecondaryReferences(t *testing.T) {
	i, d, e := newIntake(t)
	primary, secondary := create(t, i, local(t, "primary")), create(t, i, local(t, "secondary"))
	job := addJob(t, d, "daily", primary.ID)
	if err := d.SetJobDestinations(t.Context(), job, []db.JobDestination{{StorageDestID: secondary.ID}}); err != nil {
		t.Fatal(err)
	}
	e.take()
	out, err := i.Delete(secondary.ID, DeleteOptions{Force: true})
	if err != nil || out != (Deleted{DetachedJobs: 1}) {
		t.Errorf("Delete = %+v, %v, want one detached Job", out, err)
	}
	if got := e.take(); !slices.Equal(got, deleteEffects) {
		t.Errorf("effects = %v, want %v and no scheduler reload", got, deleteEffects)
	}
	if got, err := d.GetJob(job); err != nil || !got.Enabled || len(got.SecondaryDestinations) != 0 {
		t.Errorf("Job = enabled %v, secondaries %v (err %v), want it enabled and detached", got.Enabled, got.SecondaryDestinations, err)
	}
}

func TestForcedDelete(t *testing.T) {
	i, d, e := newIntake(t)
	root := t.TempDir()
	dest := create(t, i, db.StorageDestination{Name: "nas", Type: "local", Config: localConfig(root)})
	job := addJob(t, d, "daily", dest.ID)
	backup, foreign := writeBackup(t, root), filepath.Join(root, "top", "keep.txt")
	writeFile(t, foreign, "keep")
	addPoint(t, d, job, dest.ID, "job/run")
	// The cleanup refuses a recorded path that is not <job>/<run>.
	addPoint(t, d, job, dest.ID, "top")
	e.take()

	out, err := i.Delete(dest.ID, DeleteOptions{Force: true, Files: true})
	if err != nil {
		t.Fatal(err)
	}
	if out.DisabledJobs != 1 || out.OrphanedRestorePoints != 2 || out.CleanupErr == nil {
		t.Errorf("Delete = %+v, want one disabled Job, two orphaned Restore Points and a cleanup error", out)
	}
	if exists(t, backup) || !exists(t, foreign) {
		t.Errorf("backup kept %v, other file kept %v", exists(t, backup), exists(t, foreign))
	}
	if got, err := d.GetJob(job); err != nil || got.Enabled || got.StorageDestID != 0 {
		t.Errorf("Job = enabled %v on %d (err %v), want it disabled without a Destination", got.Enabled, got.StorageDestID, err)
	}
	// The delete disabled a Job, so the scheduler has to drop it (#1081).
	if got, want := e.take(), append([]string{"reload"}, deleteEffects...); !slices.Equal(got, want) {
		t.Errorf("effects = %v, want %v", got, want)
	}
}

// A failed delete changes nothing, and so runs no effects.
func TestFailedDelete(t *testing.T) {
	for _, table := range []string{"UPDATE ON jobs", "DELETE ON storage_destinations"} {
		t.Run(table, func(t *testing.T) {
			i, d, e := newIntake(t)
			dest := create(t, i, local(t, "nas"))
			job := addJob(t, d, "daily", dest.ID)
			e.take()
			if _, err := d.Exec(`CREATE TRIGGER fail_delete BEFORE ` + table + ` BEGIN SELECT RAISE(ABORT, 'disk fault'); END`); err != nil {
				t.Fatal(err)
			}
			if out, err := i.Delete(dest.ID, DeleteOptions{Force: true}); err == nil || !strings.Contains(err.Error(), "disk fault") || out != (Deleted{}) {
				t.Errorf("Delete = %+v, %v, want the write failure", out, err)
			}
			if _, err := d.GetStorageDestination(dest.ID); err != nil {
				t.Errorf("failed delete removed the record: %v", err)
			}
			if got, err := d.GetJob(job); err != nil || !got.Enabled || got.StorageDestID != dest.ID {
				t.Errorf("Job = enabled %v on %d (err %v), want it untouched", got.Enabled, got.StorageDestID, err)
			}
			if got := e.take(); len(got) != 0 {
				t.Errorf("failed delete ran %v", got)
			}
		})
	}
}

// While backup files are deleted, the Destination stays claimed and nothing can
// move into its location, where the cleanup would delete its backups. Edits of
// other Destinations do not wait for the cleanup.
func TestChangesDuringAFileCleanup(t *testing.T) {
	i, d, e := newIntake(t)
	root := t.TempDir()
	dest := create(t, i, db.StorageDestination{Name: "going", Type: "local", Config: localConfig(root)})
	other := create(t, i, local(t, "other"))
	ran := false
	e.cleaning = func() {
		ran = true
		if release, ok := maintlock.TryExclusiveDestination(d, dest.ID); ok {
			release()
			t.Error("the Destination is not claimed during its file cleanup")
		}
		into := db.StorageDestination{Name: "new", Type: "local", Config: localConfig(root + "/")}
		_, createErr := i.Create(into)
		_, _, updateErr := i.Update(other.ID, Change{Config: &into.Config})
		for name, err := range map[string]error{"Create": createErr, "Update": updateErr, "Remap": i.Remap(other.ID, root)} {
			if !errors.Is(err, ErrLocationEmptying) {
				t.Errorf("%s into the location = %v, want ErrLocationEmptying", name, err)
			}
		}
		if _, _, err := i.Update(other.ID, Change{Name: new("renamed")}); err != nil {
			t.Errorf("an unrelated edit = %v", err)
		}
		create(t, i, local(t, "unrelated"))
	}
	if _, err := i.Delete(dest.ID, DeleteOptions{Files: true}); err != nil || !ran {
		t.Fatalf("Delete = %v, cleanup ran %v", err, ran)
	}
	if err := i.Remap(other.ID, root); err != nil {
		t.Errorf("Remap after the delete = %v, want the location free again", err)
	}
}

// A Job that another path, such as replication, saves during the cleanup is
// disabled with the delete, and the scheduler drops it (#1071).
func TestForcedDeleteDisablesAJobSavedMeanwhile(t *testing.T) {
	i, d, e := newIntake(t)
	dest := create(t, i, local(t, "nas"))
	e.take()
	var late int64
	e.cleaning = func() { late = addJob(t, d, "late", dest.ID) }
	out, err := i.Delete(dest.ID, DeleteOptions{Force: true, Files: true})
	if err != nil || out.DisabledJobs != 1 {
		t.Errorf("Delete = %+v, %v, want one disabled Job", out, err)
	}
	if got, err := d.GetJob(late); err != nil || got.Enabled || got.StorageDestID != 0 {
		t.Errorf("late Job = enabled %v on %d (err %v), want it disabled without a Destination", got.Enabled, got.StorageDestID, err)
	}
	if got, want := e.take(), append([]string{"reload"}, deleteEffects...); !slices.Equal(got, want) {
		t.Errorf("effects = %v, want %v", got, want)
	}
}

// newJobIntake returns a Job Intake that asks i which Destinations it is
// emptying, as the server wires it.
func newJobIntake(i *Intake, d *db.DB) *jobs.Intake {
	intake := jobs.New(d, nil, nil, nil, nil)
	intake.SetEmptyingCheck(i.EmptyingFiles)
	return intake
}

// While its files are deleted, no Job can name the Destination, so the delete
// cannot be refused after the files are gone. Other Jobs can be saved.
func TestJobsDuringAFileCleanup(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("force %v", force), func(t *testing.T) {
			i, d, e := newIntake(t)
			intake := newJobIntake(i, d)
			going, other := create(t, i, local(t, "going")), create(t, i, local(t, "other"))
			job := func(name string, primary int64, secondaries ...db.JobDestination) db.Job {
				return db.Job{Name: name, Enabled: true, BackupTypeChain: "full", StorageDestID: primary, SecondaryDestinations: secondaries}
			}
			saved, _, err := intake.Create(job("saved", other.ID), nil)
			if err != nil {
				t.Fatal(err)
			}
			e.cleaning = func() {
				for name, j := range map[string]db.Job{
					"Primary":   job("a", going.ID),
					"Secondary": job("b", other.ID, db.JobDestination{StorageDestID: going.ID, InheritRetention: true}),
				} {
					if _, _, err := intake.Create(j, nil); !errors.Is(err, jobs.ErrDestinationEmptying) {
						t.Errorf("Create with it as %s = %v, want ErrDestinationEmptying", name, err)
					}
					j.Name = saved.Name
					if _, _, err := intake.Update(saved.ID, j, nil); !errors.Is(err, jobs.ErrDestinationEmptying) {
						t.Errorf("Update with it as %s = %v, want ErrDestinationEmptying", name, err)
					}
				}
				if _, _, err := intake.Create(job("unrelated", other.ID), nil); err != nil {
					t.Errorf("an unrelated Job = %v", err)
				}
			}
			if out, err := i.Delete(going.ID, DeleteOptions{Force: force, Files: true}); err != nil || out != (Deleted{}) {
				t.Errorf("Delete = %+v, %v", out, err)
			}
			if i.EmptyingFiles(going.ID) {
				t.Error("the Destination is still marked after its delete")
			}
		})
	}
}

// Whichever of a delete and a Job save comes first, a refused delete has removed
// no files.
func TestRefusedDeleteAgainstAJobSaveRemovesNothing(t *testing.T) {
	i, d, _ := newIntake(t)
	i.onChange, i.runner = nil, runner.New(d, nil, make([]byte, 32))
	i.reload = nil
	intake := newJobIntake(i, d)
	var refused, deleted int
	for round := range 40 {
		root := t.TempDir()
		dest := create(t, i, db.StorageDestination{Name: fmt.Sprintf("nas-%d", round), Type: "local", Config: localConfig(root)})
		backup := writeBackup(t, root)
		start, saved := make(chan struct{}), make(chan error, 1)
		go func() {
			<-start
			_, _, err := intake.Create(db.Job{Name: fmt.Sprintf("job-%d", round), BackupTypeChain: "full", StorageDestID: dest.ID}, nil)
			saved <- err
		}()
		close(start)
		_, err := i.Delete(dest.ID, DeleteOptions{Files: true})
		saveErr := <-saved
		if _, inUse := errors.AsType[*InUseError](err); inUse {
			refused++
			if !exists(t, backup) || saveErr != nil {
				t.Fatalf("round %d: the refused delete left the files: %v; the Job save: %v", round, exists(t, backup), saveErr)
			}
		} else if err != nil {
			t.Fatal(err)
		} else {
			deleted++
			if saveErr == nil {
				t.Fatalf("round %d: the Job was saved on a Destination that was deleted", round)
			}
		}
	}
	t.Logf("%d deletes refused, %d made", refused, deleted)
}

func TestRemap(t *testing.T) {
	i, d, e := newIntake(t)
	dest := local(t, "nas")
	dest.Config = `{"bandwidth_limit_mbps":5,"path":"/mnt/gone"}`
	dest.ReadOnly, dest.MigrationSource = true, "appdata.backup"
	id := seed(t, d, dest)
	path := t.TempDir()
	if err := i.Remap(id, path+"/"); err != nil {
		t.Fatalf("Remap of a legacy Destination = %v, want it moved", err)
	}
	got, err := d.GetStorageDestination(id)
	if want := `{"bandwidth_limit_mbps":5,"path":"` + path + `"}`; err != nil || got.Config != want || !got.IsReadOnlyLegacy() {
		t.Errorf("saved %s, legacy %v (err %v), want %s", got.Config, got.IsReadOnlyLegacy(), err, want)
	}
	if log := e.take(); !slices.Equal(log, []string{"flush", "config_changed:storage"}) {
		t.Errorf("effects = %v", log)
	}
}

func TestRefusedRemapChangesNothing(t *testing.T) {
	i, d, e := newIntake(t)
	first := local(t, "first")
	first.DedupEnabled = true
	seed(t, d, first)
	dedup := local(t, "second")
	dedup.DedupEnabled = true
	dedupID := seed(t, d, dedup)
	s3 := db.StorageDestination{Name: "s3", Type: "s3", Config: `{"bucket":"b","region":"r","access_key":"k","secret_key":"s"}`}
	s3ID := seed(t, d, s3)
	broken := seed(t, d, db.StorageDestination{Name: "broken", Type: "local", Config: "{"})
	empty := seed(t, d, db.StorageDestination{Name: "empty", Type: "local", Config: "null"})
	firstPath := strings.TrimSuffix(strings.TrimPrefix(first.Config, `{"path":"`), `"}`)

	wantInvalid(t, i.Remap(s3ID, t.TempDir()), "type", "only local destinations can be remapped")
	wantInvalid(t, i.Remap(dedupID, "/"), "path", "protected")
	wantInvalid(t, i.Remap(broken, t.TempDir()), "config", "could not read destination config")
	wantInvalid(t, i.Remap(empty, t.TempDir()), "config", "could not read destination config")
	if err := i.Remap(999, t.TempDir()); !errors.Is(err, ErrNotFound) {
		t.Errorf("Remap of a missing Destination = %v, want ErrNotFound", err)
	}
	if err := i.Remap(dedupID, firstPath); !errors.Is(err, runner.ErrDedupLocationShared) || !strings.Contains(err.Error(), "first") {
		t.Errorf("Remap = %v, want a refusal that names the other Destination", err)
	}
	if got, err := d.GetStorageDestination(dedupID); err != nil || got.Config != dedup.Config {
		t.Errorf("refused remap saved %s (err %v)", got.Config, err)
	}
	if got := e.take(); len(got) != 0 {
		t.Errorf("refused remaps ran %v", got)
	}
}
