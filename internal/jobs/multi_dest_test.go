package jobs_test

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/jobs"
	"github.com/tinkerologie/vault/internal/runner"
)

type recordingCleanupRunner struct {
	filesDeleted []bool
	mu           sync.Mutex
	cleanups     map[int64][]string
}

func (r *recordingCleanupRunner) SetJobFilesDeleted(_ int64, deleted bool) {
	r.filesDeleted = append(r.filesDeleted, deleted)
}

func (r *recordingCleanupRunner) Status() runner.RunStatus { return runner.RunStatus{} }
func (r *recordingCleanupRunner) CancelJob(int64) error    { return nil }
func (r *recordingCleanupRunner) Broadcast(map[string]any) {}
func (r *recordingCleanupRunner) ForgetJobSnapshotsAsync(_ int64, _ string, dest db.StorageDestination, points []db.RestorePoint) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cleanups == nil {
		r.cleanups = map[int64][]string{}
	}
	for _, rp := range points {
		r.cleanups[dest.ID] = append(r.cleanups[dest.ID], fmt.Sprintf("snapshot of point %d", rp.ID))
	}
}
func (r *recordingCleanupRunner) CleanupJobStorageAsync(_ int64, _ string, dest db.StorageDestination, paths []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cleanups == nil {
		r.cleanups = map[int64][]string{}
	}
	r.cleanups[dest.ID] = append(r.cleanups[dest.ID], paths...)
}

func TestIntakeSecondaryDestinationsValidationAndLifecycle(t *testing.T) {
	d, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()

	rootDir := t.TempDir()
	primDir := filepath.Join(rootDir, "primary")
	secDir := filepath.Join(rootDir, "secondary")
	srcDir := filepath.Join(rootDir, "source")

	primID, _ := d.CreateStorageDestination(db.StorageDestination{Name: "primary", Type: "local", Config: `{"path":"` + primDir + `"}`})
	secID, _ := d.CreateStorageDestination(db.StorageDestination{Name: "secondary", Type: "local", Config: `{"path":"` + secDir + `"}`})
	roID, _ := d.CreateStorageDestination(db.StorageDestination{Name: "legacy-ro", Type: "local", Config: `{"path":"/tmp/ro"}`, ReadOnly: true})
	overlapID, _ := d.CreateStorageDestination(db.StorageDestination{Name: "overlap", Type: "local", Config: `{"path":"` + srcDir + `"}`})

	fakeRunner := &recordingCleanupRunner{}
	intake := jobs.New(d, fakeRunner, nil, nil, nil)

	validItem := db.JobItem{ItemType: "folder", ItemName: "docs", ItemID: srcDir, Settings: `{"path":"` + srcDir + `"}`}

	cases := []struct {
		name    string
		job     db.Job
		items   []db.JobItem
		wantErr string
	}{
		{
			name: "zero secondary id",
			job: db.Job{
				Name: "bad-zero", StorageDestID: primID,
				SecondaryDestinations: []db.JobDestination{{StorageDestID: 0, InheritRetention: true}},
			},
			wantErr: "positive integer",
		},
		{
			name: "secondary equals primary",
			job: db.Job{
				Name: "bad-same", StorageDestID: primID,
				SecondaryDestinations: []db.JobDestination{{StorageDestID: primID, InheritRetention: true}},
			},
			wantErr: "cannot match the primary",
		},
		{
			name: "duplicate secondary",
			job: db.Job{
				Name: "bad-dup", StorageDestID: primID,
				SecondaryDestinations: []db.JobDestination{
					{StorageDestID: secID, InheritRetention: true},
					{StorageDestID: secID, InheritRetention: true},
				},
			},
			wantErr: "duplicate secondary",
		},
		{
			name: "non-existent secondary",
			job: db.Job{
				Name: "bad-missing", StorageDestID: primID,
				SecondaryDestinations: []db.JobDestination{{StorageDestID: 99999, InheritRetention: true}},
			},
			wantErr: "not found",
		},
		{
			name: "read-only legacy secondary",
			job: db.Job{
				Name: "bad-ro", StorageDestID: primID,
				SecondaryDestinations: []db.JobDestination{{StorageDestID: roID, InheritRetention: true}},
			},
			wantErr: "read-only legacy",
		},
		{
			name: "replicated job with secondary",
			job: db.Job{
				Name: "bad-repl", StorageDestID: primID, SourceID: 1,
				SecondaryDestinations: []db.JobDestination{{StorageDestID: secID, InheritRetention: true}},
			},
			wantErr: "replicated jobs",
		},
		{
			name: "legacy history job with secondary",
			job: db.Job{
				Name: "bad-hist", StorageDestID: primID, JobKind: db.JobKindLegacyHistory,
				SecondaryDestinations: []db.JobDestination{{StorageDestID: secID, InheritRetention: true}},
			},
			wantErr: "legacy history jobs",
		},
		{
			name: "negative retention_count override",
			job: db.Job{
				Name: "bad-ret-count", StorageDestID: primID,
				SecondaryDestinations: []db.JobDestination{{StorageDestID: secID, InheritRetention: false, RetentionCount: -1}},
			},
			wantErr: "retention_count",
		},
		{
			name: "negative retention_days override",
			job: db.Job{
				Name: "bad-ret-days", StorageDestID: primID,
				SecondaryDestinations: []db.JobDestination{{StorageDestID: secID, InheritRetention: false, RetentionDays: -1}},
			},
			wantErr: "retention_days",
		},
		{
			name: "negative LTR override",
			job: db.Job{
				Name: "bad-ltr", StorageDestID: primID,
				SecondaryDestinations: []db.JobDestination{{StorageDestID: secID, InheritRetention: false, KeepWeekly: -2}},
			},
			wantErr: "LTR retention",
		},
		{
			name: "secondary overlaps folder source",
			job: db.Job{
				Name: "bad-overlap", StorageDestID: primID,
				SecondaryDestinations: []db.JobDestination{{StorageDestID: overlapID, InheritRetention: true}},
			},
			items:   []db.JobItem{validItem},
			wantErr: "overlaps",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := intake.Create(tc.job, tc.items)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if _, ok := jobs.IsValidation(err); !ok {
				t.Fatalf("expected ValidationError, got %T: %v", err, err)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}

	// Verify atomic rollback: zero jobs created so far.
	if all, _ := d.ListJobs(); len(all) != 0 {
		t.Fatalf("expected 0 jobs after rejected creates, got %d", len(all))
	}

	// Create a valid multi-dest job.
	created, _, err := intake.Create(db.Job{
		Name:          "valid-multi",
		StorageDestID: primID,
		SecondaryDestinations: []db.JobDestination{
			{StorageDestID: secID, InheritRetention: false, RetentionCount: 2},
		},
	}, []db.JobItem{validItem})
	if err != nil {
		t.Fatalf("Create valid multi-dest: %v", err)
	}
	if len(created.SecondaryDestinations) != 1 || created.SecondaryDestinations[0].StorageDestID != secID {
		t.Fatalf("unexpected SecondaryDestinations: %+v", created.SecondaryDestinations)
	}

	// Reject switching Primary to existing Secondary when SecondaryDestinations is omitted.
	swapPrimary := created
	swapPrimary.StorageDestID = secID
	swapPrimary.SecondaryDestinations = nil
	if _, _, err := intake.Update(created.ID, swapPrimary, nil); err == nil || !strings.Contains(err.Error(), "already attached as a secondary") {
		t.Fatalf("expected collision error when switching primary to attached secondary, got %v", err)
	}

	// Record restore points on both destinations, then detach secondary and verify RP survives.
	runID, _ := d.CreateJobRun(db.JobRun{JobID: created.ID, Status: "completed", BackupType: "full"})
	_, _ = d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: created.ID, StorageDestID: primID, BackupType: "full", StoragePath: "valid-multi/r1"})
	secRPID, _ := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: created.ID, StorageDestID: secID, BackupType: "full", StoragePath: "valid-multi/r1"})

	detach := created
	detach.SecondaryDestinations = []db.JobDestination{}
	detached, _, err := intake.Update(created.ID, detach, nil)
	if err != nil {
		t.Fatalf("Update detach: %v", err)
	}
	if len(detached.SecondaryDestinations) != 0 {
		t.Fatalf("expected 0 secondary destinations after detach, got %d", len(detached.SecondaryDestinations))
	}
	if rp, err := d.GetRestorePoint(secRPID); err != nil || rp.StorageDestID != secID {
		t.Fatalf("detaching secondary must preserve its Restore Point, got %+v, %v", rp, err)
	}

	// Delete with DeleteFiles=true cleans up BOTH Primary and detached Secondary destinations!
	outcome, err := intake.Delete(created.ID, jobs.DeleteOptions{DeleteFiles: true})
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if !outcome.CleanupStarted {
		t.Fatalf("expected CleanupStarted=true")
	}
	if len(fakeRunner.cleanups[primID]) != 1 || len(fakeRunner.cleanups[secID]) != 1 {
		t.Fatalf("expected cleanup on both primary (%d) and secondary (%d), got %+v", primID, secID, fakeRunner.cleanups)
	}

	// Reject secondary destinations on Replicated Jobs and Legacy History Jobs.
	if _, _, err := intake.Create(db.Job{
		Name: "replicated-sec", StorageDestID: primID, SourceID: 1,
		SecondaryDestinations: []db.JobDestination{{StorageDestID: secID, InheritRetention: true}},
	}, []db.JobItem{validItem}); err == nil || !strings.Contains(err.Error(), "replicated jobs") {
		t.Fatalf("expected replicated job secondary rejection, got %v", err)
	}
	if _, _, err := intake.Create(db.Job{
		Name: "legacy-sec", StorageDestID: primID, JobKind: db.JobKindLegacyHistory,
		SecondaryDestinations: []db.JobDestination{{StorageDestID: secID, InheritRetention: true}},
	}, []db.JobItem{validItem}); err == nil || !strings.Contains(err.Error(), "legacy history") {
		t.Fatalf("expected legacy history job secondary rejection, got %v", err)
	}

	// Delete with DeleteFiles=true when a job still has an attached secondary dest,
	// and when a restore point references a deleted destination (skipped gracefully).
	attachedJob, _, err := intake.Create(db.Job{
		Name: "attached-del", StorageDestID: primID,
		SecondaryDestinations: []db.JobDestination{{StorageDestID: secID, InheritRetention: true}},
	}, []db.JobItem{validItem})
	if err != nil {
		t.Fatalf("Create attached-del: %v", err)
	}
	goneDestID, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "gone-sec", Type: "local", Config: `{"path":"` + filepath.Join(t.TempDir(), "gone") + `"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	run2, _ := d.CreateJobRun(db.JobRun{JobID: attachedJob.ID, Status: "completed", BackupType: "full"})
	_, _ = d.CreateRestorePoint(db.RestorePoint{JobRunID: run2, JobID: attachedJob.ID, StorageDestID: goneDestID, BackupType: "full", StoragePath: "attached-del/r1"})
	_, _ = d.DeleteStorageDestination(goneDestID)
	if out2, err := intake.Delete(attachedJob.ID, jobs.DeleteOptions{DeleteFiles: true}); err != nil || !out2.CleanupStarted {
		t.Fatalf("Delete attached-del with deleted RP dest: out=%+v err=%v", out2, err)
	}

	// Delete with DeleteFiles=true refuses if any RP resides on a read-only legacy destination.
	roJob, _, err := intake.Create(db.Job{
		Name: "ro-rp-del", StorageDestID: primID,
	}, []db.JobItem{validItem})
	if err != nil {
		t.Fatal(err)
	}
	run3, _ := d.CreateJobRun(db.JobRun{JobID: roJob.ID, Status: "completed", BackupType: "full"})
	_, _ = d.CreateRestorePoint(db.RestorePoint{JobRunID: run3, JobID: roJob.ID, StorageDestID: roID, BackupType: "full", StoragePath: "ro-rp-del/r1"})
	if _, err := intake.Delete(roJob.ID, jobs.DeleteOptions{DeleteFiles: true}); err == nil || !strings.Contains(err.Error(), "read-only legacy") {
		t.Fatalf("expected read-only legacy delete refusal, got %v", err)
	}

	// Reject adding secondary destinations on Update of existing legacy history and replicated jobs.
	legacyID, err := d.CreateJob(db.Job{Name: "existing-legacy", StorageDestID: primID, JobKind: db.JobKindLegacyHistory, BackupTypeChain: "full"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := intake.Update(legacyID, db.Job{
		Name: "existing-legacy", StorageDestID: primID, BackupTypeChain: "full",
		SecondaryDestinations: []db.JobDestination{{StorageDestID: secID, InheritRetention: true}},
	}, nil); err == nil || !strings.Contains(err.Error(), "legacy history") {
		t.Fatalf("expected Update legacy secondary rejection, got %v", err)
	}
	srcID, err := d.CreateReplicationSource(db.ReplicationSource{Name: "peer", Type: "remote_vault", URL: "http://peer.local", StorageDestID: primID, Config: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	replicatedID, err := d.CreateReplicatedJob(db.Job{Name: "[peer] rep", StorageDestID: primID, SourceID: srcID, BackupTypeChain: "full"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := intake.Update(replicatedID, db.Job{
		Name: "[peer] rep", StorageDestID: primID, BackupTypeChain: "full",
		SecondaryDestinations: []db.JobDestination{{StorageDestID: secID, InheritRetention: true}},
	}, nil); err == nil || !strings.Contains(err.Error(), "replicated jobs") {
		t.Fatalf("expected Update replicated secondary rejection, got %v", err)
	}
}

// A Job on PBS Destinations has its snapshots deleted only where Vault manages
// the retention, also on a former Destination (#1128).
func TestDeleteJobWithBackupsOnPBS(t *testing.T) {
	d, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	id := func(id int64, err error) int64 {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	byVault := id(d.CreateStorageDestination(db.StorageDestination{Name: "vault", Type: "pbs", Config: `{"retention_mode":"vault"}`}))
	byPBS := id(d.CreateStorageDestination(db.StorageDestination{Name: "pbs", Type: "pbs", Config: `{}`}))
	empty := id(d.CreateStorageDestination(db.StorageDestination{Name: "empty", Type: "pbs", Config: `{"retention_mode":"vault"}`}))
	for name, tc := range map[string]struct {
		points []int64
		want   int
	}{
		"both":        {[]int64{byVault, byPBS, byVault}, 2},
		"only by PBS": {[]int64{byPBS}, 0},
		"no backups":  {nil, 0},
	} {
		job := id(d.CreateJob(db.Job{Name: name, StorageDestID: empty}))
		run := id(d.CreateJobRun(db.JobRun{JobID: job, Status: "completed"}))
		for _, dest := range tc.points {
			id(d.CreateRestorePoint(db.RestorePoint{JobRunID: run, JobID: job, StorageDestID: dest}))
		}
		fake := &recordingCleanupRunner{}
		outcome, err := jobs.New(d, fake, nil, nil, nil).Delete(job, jobs.DeleteOptions{DeleteFiles: true})
		if err != nil || outcome.CleanupStarted != (tc.want > 0) {
			t.Errorf("%s: %+v, %v", name, outcome, err)
		}
		// The Job is gone, so a second request has no say about its backups.
		if _, err := jobs.New(d, fake, nil, nil, nil).Delete(job, jobs.DeleteOptions{}); err != nil {
			t.Errorf("%s: second request: %v", name, err)
		}
		if !slices.Equal(fake.filesDeleted, []bool{true}) {
			t.Errorf("%s: the Runner was told %v", name, fake.filesDeleted)
		}
		if len(fake.cleanups[byVault]) != tc.want || len(fake.cleanups[byPBS]) != 0 || len(fake.cleanups[empty]) != 0 {
			t.Errorf("%s: cleanups = %v", name, fake.cleanups)
		}
	}
}

// PBS lets one session at a time write to a Backup Group, so two Destinations of
// one Job cannot share the server, datastore and namespace (#1093).
func TestIntakeRefusesOnePBSGroupTwice(t *testing.T) {
	d, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	dest := func(name, namespace string) int64 {
		t.Helper()
		id, err := d.CreateStorageDestination(db.StorageDestination{Name: name, Type: "pbs", Config: `{"host":"pbs.example","datastore":"store","namespace":"` + namespace + `"}`})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	first, same, other := dest("first", "a"), dest("same", "/a/"), dest("other", "b")
	intake := jobs.New(d, nil, nil, nil, nil)
	for second, refused := range map[int64]bool{same: true, other: false} {
		_, _, err := intake.Create(db.Job{
			Name: fmt.Sprint("job ", second), StorageDestID: first, BackupTypeChain: "full",
			SecondaryDestinations: []db.JobDestination{{StorageDestID: second, InheritRetention: true}},
		}, []db.JobItem{{ItemType: "folder", ItemName: "docs", Settings: `{"path":"/mnt/user/docs"}`}})
		if (err != nil) != refused || refused && !strings.Contains(err.Error(), "same") {
			t.Errorf("destination %d: %v", second, err)
		}
	}
}
