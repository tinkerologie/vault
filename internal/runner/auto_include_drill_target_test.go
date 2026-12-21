package runner

import (
	"context"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// An auto-include Job never adopts a Drill Target (#856): drills replace its
// data. A drill target list that cannot be read adopts nothing.
func TestAutoIncludeContainers_SkipsDrillTargets(t *testing.T) {
	t.Parallel()
	r, d := newTestRunner(t)
	destID := createTestLocalDest(t, d)
	jobID, err := d.CreateJob(db.Job{
		Name: "job-skip-drill-target-" + nextUniqueRunner(t), StorageDestID: destID,
		BackupTypeChain: "full", Enabled: true, AutoIncludeContainers: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddDrillTarget(context.Background(), db.DrillTarget{ContainerName: "pg-drill", ContainerID: "c-drill", DBKind: "postgres", ConfirmedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	r.containerLister = func() ([]engine.BackupItem, error) {
		return []engine.BackupItem{
			{Name: "pg-drill", Type: "container", Settings: map[string]any{"id": "c-drill", "image": "postgres:16"}},
			{Name: "postgres", Type: "container", Settings: map[string]any{"id": "c-pg", "image": "postgres:16"}},
		}, nil
	}
	job, err := d.GetJob(jobID)
	if err != nil {
		t.Fatal(err)
	}
	var items []db.JobItem
	r.reconcileAutoIncludeContainers(job, &items)
	got, err := d.GetJobItems(jobID)
	if err != nil || len(got) != 1 || got[0].ItemName != "postgres" {
		t.Fatalf("items = %+v, %v; want only postgres", got, err)
	}

	if _, err := d.Exec(`DROP TABLE drill_targets`); err != nil {
		t.Fatal(err)
	}
	r.containerLister = func() ([]engine.BackupItem, error) {
		return []engine.BackupItem{{Name: "brand-new", Type: "container", Settings: map[string]any{"id": "c-new", "image": "alpine"}}}, nil
	}
	r.reconcileAutoIncludeContainers(job, &items)
	if got, _ := d.GetJobItems(jobID); len(got) != 1 {
		t.Fatalf("adopted with no readable drill targets: %+v", got)
	}
}
