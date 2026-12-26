package jobs

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// A switch or a rename sent from an older copy of a Job changes nothing else
// (#1046).
func TestPatchKeepsEveryOtherSetting(t *testing.T) {
	i, d, e := newIntake(t)
	job := validJob()
	job.Encryption = "age"
	job.RetentionCount = 9
	job, _, err := i.Create(job, []db.JobItem{{ItemType: "folder", ItemName: "docs", ItemID: "/mnt/user/docs", Settings: `{"path":"/mnt/user/docs"}`}})
	if err != nil {
		t.Fatal(err)
	}
	reloads := e.reloads

	off, name := false, "  renamed "
	saved, items, err := i.Patch(job.ID, &name, &off)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Name != "renamed" || saved.Enabled || saved.Encryption != "age" || saved.RetentionCount != 9 || saved.Schedule != job.Schedule || len(items) != 1 {
		t.Fatalf("saved = %+v with %d items", saved, len(items))
	}
	if e.reloads != reloads+1 {
		t.Errorf("scheduler reloads = %d, want %d", e.reloads, reloads+1)
	}

	empty := " "
	for what, call := range map[string]func() error{
		"nothing to change": func() error { _, _, err := i.Patch(job.ID, nil, nil); return err },
		"empty name":        func() error { _, _, err := i.Patch(job.ID, &empty, nil); return err },
	} {
		if _, ok := IsValidation(call()); !ok {
			t.Errorf("%s: want a validation error", what)
		}
	}
	if _, _, err := i.Patch(9999, nil, &off); !errors.Is(err, ErrJobNotFound) {
		t.Errorf("missing Job: %v", err)
	}

	on := true
	if _, err := d.ExecContext(context.Background(), "UPDATE jobs SET job_kind = 'migration_production', schedule_locked = 1 WHERE id = ?", job.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := i.Patch(job.ID, nil, &on); !errors.Is(err, ErrScheduleLocked) {
		t.Errorf("enabling a locked Job: %v", err)
	}
	if _, err := d.ExecContext(context.Background(), "UPDATE jobs SET job_kind = 'legacy_history', schedule_locked = 0 WHERE id = ?", job.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := i.Patch(job.ID, nil, &on); err == nil {
		t.Error("an imported history Job was enabled")
	}
}

func TestUpdateUnchangedRefusesAnOlderCopy(t *testing.T) {
	i, d, _ := newIntake(t)
	job, _, err := i.Create(validJob(), nil)
	if err != nil {
		t.Fatal(err)
	}
	job.Description = "first"
	if _, _, err := i.UpdateUnchanged(job.ID, job, nil, job.UpdatedAt); err != nil {
		t.Fatalf("unchanged Job: %v", err)
	}
	_, _, err = i.UpdateUnchanged(job.ID, job, nil, job.UpdatedAt.Add(-time.Minute))
	if !errors.Is(err, ErrJobChanged) {
		t.Fatalf("changed Job: %v, want ErrJobChanged", err)
	}
	if got, _ := d.GetJob(job.ID); got.Description != "first" {
		t.Errorf("description = %q: a refused update was saved", got.Description)
	}
}

// Saves within one second are told apart.
func TestUpdateUnchangedSeesAChangeWithinTheSameSecond(t *testing.T) {
	i, _, _ := newIntake(t)
	read, _, err := i.Create(validJob(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for n := range 3 {
		name := "renamed " + strings.Repeat("x", n+1)
		saved, _, err := i.Patch(read.ID, &name, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !saved.UpdatedAt.After(read.UpdatedAt) {
			t.Fatalf("change %d: updated_at %v is not after %v", n, saved.UpdatedAt, read.UpdatedAt)
		}
		if _, _, err := i.UpdateUnchanged(read.ID, read, nil, read.UpdatedAt); !errors.Is(err, ErrJobChanged) {
			t.Fatalf("change %d: %v, want ErrJobChanged", n, err)
		}
		read = saved
	}
}
