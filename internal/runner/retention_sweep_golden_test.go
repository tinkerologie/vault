package runner

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/retention"
)

// sweepScenario is one Job with Restore Points on its Primary, an inheriting
// Secondary, a Secondary with its own retention and a former Destination.
type sweepScenario struct {
	desc   string
	job    db.Job
	points []db.RestorePoint // oldest inserted first
}

// sweepCutoff is where every days policy in the scenarios cuts off. No point
// lies within a day of it, and every point is between 08:00 and 12:00 UTC, so
// the outcome depends on neither the clock nor the time zone.
var sweepCutoff = time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)

// seedSweepScenario builds scenario n from a fixed random sequence.
func seedSweepScenario(t *testing.T, d *db.DB, dests [4]db.StorageDestination, n int) sweepScenario {
	t.Helper()
	rng := rand.New(rand.NewPCG(1074, uint64(n)))
	keepDays := int(time.Since(sweepCutoff) / (24 * time.Hour))
	type policy struct{ count, days, latest, daily, weekly, monthly, yearly int }
	pick := func() (policy, string) {
		switch rng.IntN(7) {
		case 0:
			return policy{}, "none"
		case 1:
			c := 1 + rng.IntN(4)
			return policy{count: c}, fmt.Sprintf("count=%d", c)
		case 2:
			return policy{days: keepDays}, "days"
		case 3:
			c := 1 + rng.IntN(4)
			return policy{count: c, days: keepDays}, fmt.Sprintf("count=%d+days", c)
		default:
			// Long-term retention, with a count that it must override.
			p := policy{1, 0, rng.IntN(3), rng.IntN(4), rng.IntN(3), rng.IntN(3), rng.IntN(3)}
			if p.latest+p.daily+p.weekly+p.monthly+p.yearly == 0 {
				p.latest = 1
			}
			return p, fmt.Sprintf("ltr=%d/%d/%d/%d/%d", p.latest, p.daily, p.weekly, p.monthly, p.yearly)
		}
	}
	own, ownDesc := pick()
	sec, secDesc := pick()
	jobID, err := d.CreateJob(db.Job{
		Name: fmt.Sprintf("sweep-%d", n), BackupTypeChain: "incremental", StorageDestID: dests[0].ID,
		RetentionCount: own.count, RetentionDays: own.days,
		KeepLatest: own.latest, KeepDaily: own.daily, KeepWeekly: own.weekly, KeepMonthly: own.monthly, KeepYearly: own.yearly,
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	if err := d.SetJobDestinations(t.Context(), jobID, []db.JobDestination{
		{StorageDestID: dests[1].ID, InheritRetention: true, RetentionCount: 1},
		{
			StorageDestID: dests[2].ID, RetentionCount: sec.count, RetentionDays: sec.days,
			KeepLatest: sec.latest, KeepDaily: sec.daily, KeepWeekly: sec.weekly, KeepMonthly: sec.monthly, KeepYearly: sec.yearly,
		},
	}); err != nil {
		t.Fatalf("SetJobDestinations: %v", err)
	}
	s := sweepScenario{desc: fmt.Sprintf("job %s, own %s", ownDesc, secDesc)}
	if s.job, err = d.GetJob(jobID); err != nil {
		t.Fatalf("GetJob: %v", err)
	}

	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "completed", BackupType: "full"})
	if err != nil {
		t.Fatalf("CreateJobRun: %v", err)
	}
	for range 10 + rng.IntN(14) {
		rp := db.RestorePoint{JobRunID: runID, JobID: jobID, BackupType: "full"}
		dest := rng.IntN(len(dests))
		var parents, elsewhere []int64
		for _, p := range s.points {
			if p.StorageDestID == dests[dest].ID {
				parents = append(parents, p.ID)
			} else {
				elsewhere = append(elsewhere, p.ID)
			}
		}
		// Mostly a chain on the same Destination; now and then a parent on
		// another one, as a Job that moved could record.
		if rng.IntN(8) == 0 {
			parents = elsewhere
		}
		if len(parents) > 0 && rng.IntN(5) < 3 {
			rp.BackupType, rp.ParentRestorePointID = "incremental", parents[len(parents)-1-rng.IntN(min(2, len(parents)))]
		}
		if rng.IntN(10) == 0 {
			rp.LegacySource = "appdata.backup"
		}
		at := time.Date(2024, 9, 1+rng.IntN(640), 8+rng.IntN(4), 0, 0, 0, time.UTC)
		if rng.IntN(2) == 0 { // a cluster, so points share days, weeks and times
			at = time.Date(2026, 3, 1+rng.IntN(20), 8+rng.IntN(2), 0, 0, 0, time.UTC)
		}
		if gap := at.Sub(sweepCutoff).Abs(); gap < 72*time.Hour {
			at = at.AddDate(0, 0, 10)
		}
		if rp.ID, err = d.CreateRestorePoint(rp); err != nil {
			t.Fatalf("CreateRestorePoint: %v", err)
		}
		rp.StorageDestID = dests[dest].ID
		stored := rp.StorageDestID
		if dest == 0 && rng.IntN(3) == 0 {
			stored = 0 // recorded before Restore Points named their Destination
		}
		if _, err := d.Exec(`UPDATE restore_points SET created_at = ?, storage_dest_id = ? WHERE id = ?`,
			at.Format(time.DateTime), stored, rp.ID); err != nil {
			t.Fatalf("place Restore Point: %v", err)
		}
		s.points = append(s.points, rp)
	}
	return s
}

// TestRetentionSweepDeletesTheSameRestorePoints pins which Restore Points a
// whole sweep deletes, and which ones the Restore Point list marks as kept for
// others, so a difference here is a changed deletion rule. The golden file was
// written by the code before retention evaluation became one module (#1074);
// #1079 then kept the ancestors that chains on other Destinations need, at first
// for kept points and then for every point still recorded there (#1071). The
// preview must foretell every deletion, and no kept point may lose its parent.
func TestRetentionSweepDeletesTheSameRestorePoints(t *testing.T) {
	const scenarios = 80
	r, d, root := setupTestRunner(t)
	var dests [4]db.StorageDestination
	for i := range dests {
		dests[i] = createLocalDestWithMode(t, d, fmt.Sprintf("sweep-%d", i), filepath.Join(root, fmt.Sprint(i)), false)
	}

	var got bytes.Buffer
	for n := range scenarios {
		s := seedSweepScenario(t, d, dests, n)
		before, err := d.ListRestorePoints(s.job.ID)
		if err != nil {
			t.Fatalf("ListRestorePoints: %v", err)
		}
		index := func(id int64) int {
			return slices.IndexFunc(s.points, func(p db.RestorePoint) bool { return p.ID == id })
		}
		preserved := map[int]int{}
		annotated, err := AnnotateRestorePoints(t.Context(), d, s.job, before)
		if err != nil {
			t.Fatalf("AnnotateRestorePoints: %v", err)
		}
		for _, a := range annotated {
			if a.RetentionPreserved {
				preserved[index(a.ID)] = a.RetentionPreservedFor
			}
		}

		evaluation, err := retention.New(t.Context(), d, s.job, before)
		if err != nil {
			t.Fatalf("retention.New: %v", err)
		}
		preview := evaluation.Preview()
		// A preview of the Job's saved policy as a draft is the same preview.
		other := s.job
		other.RetentionCount, other.KeepLatest = 99, 99
		if evaluation, err = retention.New(t.Context(), d, other, before); err != nil {
			t.Fatalf("retention.New: %v", err)
		}
		fromDraft := evaluation.WithDraft(retention.ForJob(s.job)).Preview()

		var current []int64
		for _, dest := range dests[:3] {
			current = append(current, dest.ID)
			if retention.ForDestination(s.job, dest.ID).Active() {
				r.enforceRetention(t.Context(), dest, s.job, 0)
			}
		}
		r.enforceStaleDestinationRetention(t.Context(), s.job.ID, 0, current)

		after, err := d.ListRestorePoints(s.job.ID)
		if err != nil {
			t.Fatalf("ListRestorePoints: %v", err)
		}
		deleted := []int{}
		for i, p := range s.points {
			gone := !slices.ContainsFunc(after, func(left db.RestorePoint) bool { return left.ID == p.ID })
			if gone {
				deleted = append(deleted, i)
			} else if p.ParentRestorePointID > 0 && !slices.ContainsFunc(after, func(left db.RestorePoint) bool { return left.ID == p.ParentRestorePointID }) {
				t.Errorf("scenario %d (%s): the sweep kept point %d and deleted its parent %d", n, s.desc, i, index(p.ParentRestorePointID))
			}
			for name, plan := range map[string]retention.Plan{"preview": preview, "draft preview": fromDraft} {
				if expired := plan.Of(p.ID).Outcome == retention.Expired; expired != gone {
					t.Errorf("scenario %d (%s): %s says point %d expires: %v; the sweep deleted it: %v", n, s.desc, name, i, expired, gone)
				}
			}
		}
		fmt.Fprintf(&got, "%d: %s, %d points: deleted %v, kept for others %v\n", n, s.desc, len(s.points), deleted, preserved)
	}

	golden := filepath.Join("testdata", "retention_sweep.golden")
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	gotLines, wantLines := bytes.Split(got.Bytes(), []byte("\n")), bytes.Split(want, []byte("\n"))
	if len(gotLines) != len(wantLines) {
		t.Fatalf("%d lines, want %d", len(gotLines), len(wantLines))
	}
	for i := range wantLines {
		if !bytes.Equal(gotLines[i], wantLines[i]) {
			t.Errorf("sweep changed\n got %s\nwant %s", gotLines[i], wantLines[i])
		}
	}
}
