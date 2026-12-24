package restorerequest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/storage"
)

// lockedContainerInput selects the container "app" in a repository that another
// server made, whose recovery copy opens with escrow; "" writes none.
func lockedContainerInput(t *testing.T, f writeTargetFixture, escrow string) Input {
	t.Helper()
	dest, err := f.database.GetStorageDestination(f.job.StorageDestID)
	if err != nil {
		t.Fatal(err)
	}
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		t.Fatal(err)
	}
	defer storage.CloseAdapter(adapter)
	repo, err := dedup.InitRepo(f.database, adapter, dest.ID, bytes.Repeat([]byte{2}, dedup.SecretSize))
	if err != nil {
		t.Fatal(err)
	}
	config := []byte(`{"Name":"/app","Config":{"Image":"fixture/app:backup"},"State":{"Running":true}}`)
	chunk, err := repo.Put(config)
	if err != nil {
		t.Fatal(err)
	}
	id, err := repo.PutManifest("app", dedup.Manifest{Files: map[string]dedup.ManifestEntry{
		engine.ContainerInspectKey: {Size: int64(len(config)), Chunks: []dedup.ID{chunk}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	if escrow != "" {
		if _, err := repo.EnsurePassphraseEscrow(escrow); err != nil {
			t.Fatal(err)
		}
	}
	point := db.RestorePoint{
		JobRunID: f.point.JobRunID, JobID: f.job.ID, BackupType: "full", StoragePath: "points/chunked",
		Metadata: fmt.Sprintf(`{"item_manifests":{"app":"%x"},"item_sizes":{"app":20},"item_types":{"app":"container"}}`, id[:]),
	}
	if point.ID, err = f.database.CreateRestorePoint(point); err != nil {
		t.Fatal(err)
	}
	return Input{JobID: f.job.ID, RestorePointID: point.ID, ItemName: "app", ItemType: "container", WriteMode: "merge"}
}

func lockedRunner(f writeTargetFixture) *runner.Runner {
	return runner.New(f.database, nil, bytes.Repeat([]byte{1}, dedup.SecretSize))
}

// The preview opens a locked Destination with the passphrases that the restore
// tries: the supplied one, then the saved one.
func TestPreviewWriteTargetsLockedDestination(t *testing.T) {
	for _, c := range []struct{ name, escrow, supplied, saved, status, reason string }{
		{"saved passphrase", "pw", "", "pw", "resolved", ""},
		{"saved after a wrong one", "pw", "wrong", "pw", "resolved", ""},
		{"supplied passphrase", "pw", "pw", "old", "resolved", ""},
		{"no passphrase", "pw", "", "", "unavailable", "backup_metadata_locked"},
		{"wrong passphrases", "pw", "wrong", "old", "unavailable", "passphrase_required"},
		{"no recovery copy", "", "", "", "unavailable", "no_recovery_copy"},
		{"no recovery copy, passphrase supplied", "", "pw", "pw", "unavailable", "no_recovery_copy"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newWriteTargetFixture(t, `{}`)
			in := lockedContainerInput(t, f, c.escrow)
			if err := f.database.SetSetting("encryption_passphrase", c.saved); err != nil {
				t.Fatal(err)
			}
			got := PreviewWriteTargets(t.Context(), f.database, lockedRunner(f), in, c.supplied)
			if got.Status != c.status || got.Reason != c.reason {
				t.Errorf("preview = %+v, want %s with reason %q", got, c.status, c.reason)
			}
		})
	}
}

// A Restore Request always asks the operator for the passphrase (ADR 0009), but
// not when no passphrase can open the Destination.
func TestRestoreRequestLockedDestination(t *testing.T) {
	for _, c := range []struct {
		escrow, reason string
		review         bool
	}{
		{"pw", "backup_metadata_locked", true},
		{"", "no_recovery_copy", false},
	} {
		t.Run(c.reason, func(t *testing.T) {
			f := newWriteTargetFixture(t, `{}`)
			in := lockedContainerInput(t, f, c.escrow)
			if err := f.database.SetSetting("encryption_passphrase", "pw"); err != nil {
				t.Fatal(err)
			}
			service := &Service{db: f.database, runner: lockedRunner(f)}
			op, err := service.capture(t.Context(), in, "")
			if err != nil {
				t.Fatal(err)
			}
			if op.Eligible || op.RequiresMetadataReview != c.review || op.RequiresPassphrase != c.review || !slices.Contains(op.Reasons, c.reason) {
				t.Errorf("operation = %+v, want reason %q", op.Review, c.reason)
			}
		})
	}
}

// A request that was locked before keeps a way forward when its recovery copy
// is gone: the review says so instead of refusing every passphrase.
func TestReviewMetadataWithoutRecoveryCopy(t *testing.T) {
	f := newFldcovService(t)
	f.runner = runner.New(f.db, nil, bytes.Repeat([]byte{1}, dedup.SecretSize))
	job, err := f.db.GetJob(f.job)
	if err != nil {
		t.Fatal(err)
	}
	runID, err := f.db.CreateJobRun(db.JobRun{JobID: f.job, Status: "completed"})
	if err != nil {
		t.Fatal(err)
	}
	in := lockedContainerInput(t, writeTargetFixture{database: f.db, job: job, point: db.RestorePoint{JobRunID: runID}}, "")
	stored, err := f.capture(t.Context(), in, "")
	if err != nil {
		t.Fatal(err)
	}
	stored.RequiresMetadataReview, stored.Reasons = true, []string{"backup_metadata_locked"}
	operation, err := json.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	id := fldcovID("e")
	digest := f.admit(t, id, string(operation))
	if _, err := f.ReviewMetadata(t.Context(), id, digest, "pw"); err != nil {
		t.Fatalf("review: %v", err)
	}
	saved, err := f.db.GetRestoreRequest(t.Context(), id, "")
	if err != nil {
		t.Fatal(err)
	}
	var reviewed Operation
	if err := json.Unmarshal(saved.Operation, &reviewed); err != nil {
		t.Fatal(err)
	}
	if reviewed.RequiresMetadataReview || !slices.Contains(reviewed.Reasons, "no_recovery_copy") {
		t.Errorf("reviewed operation = %+v", reviewed.Review)
	}
}
