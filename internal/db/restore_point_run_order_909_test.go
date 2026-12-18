package db

import (
	"context"
	"testing"
	"time"
)

// TestListRestorePointsGroupsFanOutRunPrimaryFirst covers #909: a fan-out
// Backup Run writes one Restore Point per Destination at slightly different
// times. The list must keep each run's points together, newest run first, with
// the Primary Destination's point leading its run whatever the timestamps.
// fanOutRunFixture is a fan-out Job with two Backup Runs. In each run the
// Secondary Destination's point is stamped one second after the Primary's, and
// the newer run's Primary shares a second with the older run's Secondary.
type fanOutRunFixture struct {
	d                                        *DB
	jobID                                    int64
	olderPrim, olderSec, newerPrim, newerSec int64
}

func newFanOutRunFixture(t *testing.T) fanOutRunFixture {
	t.Helper()
	d, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	ctx := context.Background()

	primID, err := d.CreateStorageDestination(StorageDestination{Name: "primary", Type: "local", Config: `{"path":"/tmp/p"}`})
	if err != nil {
		t.Fatalf("CreateStorageDestination primary: %v", err)
	}
	secID, err := d.CreateStorageDestination(StorageDestination{Name: "secondary", Type: "local", Config: `{"path":"/tmp/s"}`})
	if err != nil {
		t.Fatalf("CreateStorageDestination secondary: %v", err)
	}
	job, _, err := d.CreateJobWithItems(ctx, Job{
		Name:                  "fan-out",
		StorageDestID:         primID,
		SecondaryDestinations: []JobDestination{{StorageDestID: secID, InheritRetention: true}},
	}, nil, nil)
	if err != nil {
		t.Fatalf("CreateJobWithItems: %v", err)
	}

	base := time.Date(2026, 12, 1, 2, 0, 0, 0, time.UTC)
	point := func(runID, destID int64, at time.Time) int64 {
		t.Helper()
		id, err := d.CreateRestorePoint(RestorePoint{JobRunID: runID, JobID: job.ID, StorageDestID: destID, BackupType: "full", StoragePath: "fan-out/run"})
		if err != nil {
			t.Fatalf("CreateRestorePoint: %v", err)
		}
		if _, err := d.Exec(`UPDATE restore_points SET created_at = ? WHERE id = ?`, at.Format("2006-01-02 15:04:05"), id); err != nil {
			t.Fatalf("stamp restore point: %v", err)
		}
		return id
	}
	run := func() int64 {
		t.Helper()
		id, err := d.CreateJobRun(JobRun{JobID: job.ID, Status: "completed", BackupType: "full"})
		if err != nil {
			t.Fatalf("CreateJobRun: %v", err)
		}
		return id
	}

	f := fanOutRunFixture{d: d, jobID: job.ID}
	olderRun := run()
	f.olderPrim = point(olderRun, primID, base)
	f.olderSec = point(olderRun, secID, base.Add(time.Second))
	newerRun := run()
	f.newerPrim = point(newerRun, primID, base.Add(time.Second))
	f.newerSec = point(newerRun, secID, base.Add(2*time.Second))
	return f
}

// TestListRestorePointsGroupsFanOutRunPrimaryFirst covers #909: a fan-out
// Backup Run writes one Restore Point per Destination at slightly different
// times. The list must keep each run's points together, newest run first, with
// the Primary Destination's point leading its run whatever the timestamps.
func TestListRestorePointsGroupsFanOutRunPrimaryFirst(t *testing.T) {
	f := newFanOutRunFixture(t)
	d, ctx := f.d, context.Background()
	olderPrim, olderSec, newerPrim, newerSec := f.olderPrim, f.olderSec, f.newerPrim, f.newerSec

	t.Run("full list groups runs newest first with Primary leading", func(t *testing.T) {
		rps, err := d.ListRestorePointsContext(ctx, f.jobID)
		if err != nil {
			t.Fatalf("ListRestorePointsContext: %v", err)
		}
		want := []int64{newerPrim, newerSec, olderPrim, olderSec}
		got := make([]int64, 0, len(rps))
		for _, rp := range rps {
			got = append(got, rp.ID)
		}
		if len(got) != len(want) {
			t.Fatalf("ListRestorePointsContext IDs = %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("ListRestorePointsContext IDs = %v, want %v", got, want)
			}
		}
	})

	t.Run("paged listing returns the newest run's Primary", func(t *testing.T) {
		rps, err := d.ListRestorePointsPage(ctx, f.jobID, 1)
		if err != nil {
			t.Fatalf("ListRestorePointsPage: %v", err)
		}
		if len(rps) != 1 || rps[0].ID != newerPrim {
			t.Fatalf("ListRestorePointsPage(limit 1) = %+v, want only Restore Point %d", rps, newerPrim)
		}
	})

	t.Run("chain links follow the same page as the listing", func(t *testing.T) {
		// The Recovery Catalog pages with ListRestorePointsPage and reads chain
		// health from RestorePointChainLinks; both must select the same points.
		links, truncated, err := d.RestorePointChainLinks(ctx, f.jobID, 1, 10)
		if err != nil {
			t.Fatalf("RestorePointChainLinks: %v", err)
		}
		if truncated {
			t.Fatal("RestorePointChainLinks truncated = true, want false")
		}
		if len(links) != 1 {
			t.Fatalf("RestorePointChainLinks(page 1) = %v, want only Restore Point %d", links, newerPrim)
		}
		if _, ok := links[newerPrim]; !ok {
			t.Fatalf("RestorePointChainLinks(page 1) = %v, want only Restore Point %d", links, newerPrim)
		}
	})
}

// TestLastRestorePointPicksNewestRunPrimary covers #909 for the single-row
// queries: "the latest Restore Point" is the newest run's Primary point, even
// when that run's Secondary point is stamped later.
func TestLastRestorePointPicksNewestRunPrimary(t *testing.T) {
	f := newFanOutRunFixture(t)
	cases := []struct {
		name string
		get  func() (RestorePoint, error)
	}{
		{"GetLastRestorePoint", func() (RestorePoint, error) { return f.d.GetLastRestorePoint(f.jobID) }},
		{"GetLastRestorePointByType", func() (RestorePoint, error) { return f.d.GetLastRestorePointByType(f.jobID, "full") }},
		{"GetLastRestorePointPreferPrimary", func() (RestorePoint, error) { return f.d.GetLastRestorePointPreferPrimary(f.jobID) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rp, err := tc.get()
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if rp.ID != f.newerPrim {
				t.Fatalf("%s = Restore Point %d, want the newest run's Primary %d", tc.name, rp.ID, f.newerPrim)
			}
		})
	}
}

// TestListRestorePointsSingleDestinationOrderUnchanged pins the order for Jobs
// with one Restore Point per run (single-destination, Imported History and
// Replicated Jobs): newest point first, including out-of-order inserts.
func TestListRestorePointsSingleDestinationOrderUnchanged(t *testing.T) {
	d, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()
	ctx := context.Background()

	destID, err := d.CreateStorageDestination(StorageDestination{Name: "only", Type: "local", Config: `{"path":"/tmp/o"}`})
	if err != nil {
		t.Fatalf("CreateStorageDestination: %v", err)
	}
	jobID, err := d.CreateJob(Job{Name: "single", StorageDestID: destID})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	base := time.Date(2026, 12, 1, 2, 0, 0, 0, time.UTC)
	ids := map[int]int64{}
	// Insert in a non-chronological order so run IDs and timestamps disagree.
	for _, offset := range []int{2, 0, 1} {
		runID, err := d.CreateJobRun(JobRun{JobID: jobID, Status: "completed", BackupType: "full"})
		if err != nil {
			t.Fatalf("CreateJobRun: %v", err)
		}
		id, err := d.CreateRestorePoint(RestorePoint{JobRunID: runID, JobID: jobID, BackupType: "full", StoragePath: "single/run"})
		if err != nil {
			t.Fatalf("CreateRestorePoint: %v", err)
		}
		at := base.Add(time.Duration(offset) * time.Hour).Format("2006-01-02 15:04:05")
		if _, err := d.Exec(`UPDATE restore_points SET created_at = ? WHERE id = ?`, at, id); err != nil {
			t.Fatalf("stamp restore point: %v", err)
		}
		ids[offset] = id
	}

	rps, err := d.ListRestorePointsContext(ctx, jobID)
	if err != nil {
		t.Fatalf("ListRestorePointsContext: %v", err)
	}
	want := []int64{ids[2], ids[1], ids[0]}
	if len(rps) != len(want) {
		t.Fatalf("got %d Restore Points, want %d", len(rps), len(want))
	}
	for i, rp := range rps {
		if rp.ID != want[i] {
			t.Fatalf("Restore Point %d = %d, want %d (want order %v)", i, rp.ID, want[i], want)
		}
	}
}
