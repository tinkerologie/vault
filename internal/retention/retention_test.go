package retention

import (
	"slices"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

const (
	primary = 1
	second  = 2
	own     = 3
	former  = 4
	former2 = 5
)

var now = time.Date(2026, 5, 18, 12, 0, 0, 0, time.UTC) // a Monday

func at(date string) time.Time {
	t, err := time.Parse("2006-01-02 15:04", date)
	if err != nil {
		panic(err)
	}
	return t
}

// point is a Restore Point on dest, needing parent when parent is not 0.
func point(id int64, date string, dest, parent int64) db.RestorePoint {
	return db.RestorePoint{ID: id, CreatedAt: at(date), StorageDestID: dest, ParentRestorePointID: parent}
}

func legacy(rp db.RestorePoint) db.RestorePoint {
	rp.LegacySource = "appdata.backup"
	return rp
}

func jobWith(p Policy, secondaries ...db.JobDestination) db.Job {
	return withPolicy(db.Job{StorageDestID: primary, SecondaryDestinations: secondaries}, p)
}

// outcomes groups the IDs of points by what plan does with them, ascending.
func outcomes(plan Plan, points []db.RestorePoint) map[Outcome][]int64 {
	out := map[Outcome][]int64{}
	for _, rp := range points {
		o := plan.Of(rp.ID).Outcome
		out[o] = append(out[o], rp.ID)
		slices.Sort(out[o])
	}
	return out
}

func assertOutcomes(t *testing.T, plan Plan, points []db.RestorePoint, want map[Outcome][]int64) {
	t.Helper()
	got := outcomes(plan, points)
	for name, o := range map[string]Outcome{"unknown": Unknown, "kept directly": KeptDirectly, "kept as ancestor": KeptAsAncestor, "exempt": Exempt, "expired": Expired} {
		if !slices.Equal(got[o], want[o]) {
			t.Errorf("%s = %v, want %v", name, got[o], want[o])
		}
	}
}

func TestEvaluatePolicies(t *testing.T) {
	t.Parallel()
	// One full a day on the Primary, except point 1, from the year before.
	// 17 May is a Sunday, so 18 May opens a new ISO week.
	daily := []db.RestorePoint{
		point(6, "2026-05-18 03:00", primary, 0),
		point(5, "2026-05-17 20:00", primary, 0),
		point(4, "2026-05-17 03:00", primary, 0),
		point(3, "2026-05-10 03:00", primary, 0),
		point(2, "2026-04-30 03:00", primary, 0),
		point(1, "2025-12-31 03:00", primary, 0),
	}
	cases := []struct {
		name   string
		job    db.Job
		points []db.RestorePoint
		in     Input // Now, Draft and the like; Job and Points come from above
		want   map[Outcome][]int64
	}{
		{name: "no policy keeps everything", job: jobWith(Policy{}), points: daily,
			want: map[Outcome][]int64{KeptDirectly: {1, 2, 3, 4, 5, 6}}},
		{name: "count", job: jobWith(Policy{Count: 2}), points: daily,
			want: map[Outcome][]int64{KeptDirectly: {5, 6}, Expired: {1, 2, 3, 4}}},
		{name: "count above the number of points", job: jobWith(Policy{Count: 9}), points: daily,
			want: map[Outcome][]int64{KeptDirectly: {1, 2, 3, 4, 5, 6}}},
		{name: "days", job: jobWith(Policy{Days: 10}), points: daily,
			want: map[Outcome][]int64{KeptDirectly: {3, 4, 5, 6}, Expired: {1, 2}}},
		{name: "a point exactly at the cutoff stays", job: jobWith(Policy{Days: 1}),
			points: []db.RestorePoint{point(2, "2026-05-17 12:00", primary, 0), point(1, "2026-05-17 11:59", primary, 0)},
			want:   map[Outcome][]int64{KeptDirectly: {2}, Expired: {1}}},
		{name: "count and days both have to keep a point", job: jobWith(Policy{Count: 3, Days: 1}), points: daily,
			want: map[Outcome][]int64{KeptDirectly: {5, 6}, Expired: {1, 2, 3, 4}}},
		{name: "days alone may expire everything", job: jobWith(Policy{Days: 1}), points: daily[3:],
			want: map[Outcome][]int64{Expired: {1, 2, 3}}},
		{name: "latest", job: jobWith(Policy{Latest: 3}), points: daily,
			want: map[Outcome][]int64{KeptDirectly: {4, 5, 6}, Expired: {1, 2, 3}}},
		{name: "daily keeps the newest of each day", job: jobWith(Policy{Daily: 3}), points: daily,
			want: map[Outcome][]int64{KeptDirectly: {3, 5, 6}, Expired: {1, 2, 4}}},
		{name: "weekly", job: jobWith(Policy{Weekly: 2}), points: daily,
			want: map[Outcome][]int64{KeptDirectly: {5, 6}, Expired: {1, 2, 3, 4}}},
		{name: "monthly", job: jobWith(Policy{Monthly: 2}), points: daily,
			want: map[Outcome][]int64{KeptDirectly: {2, 6}, Expired: {1, 3, 4, 5}}},
		{name: "yearly", job: jobWith(Policy{Yearly: 5}), points: daily,
			want: map[Outcome][]int64{KeptDirectly: {1, 6}, Expired: {2, 3, 4, 5}}},
		{name: "buckets add up", job: jobWith(Policy{Latest: 1, Daily: 2, Monthly: 2}), points: daily,
			want: map[Outcome][]int64{KeptDirectly: {2, 5, 6}, Expired: {1, 3, 4}}},
		{name: "long-term retention overrides count and days", job: jobWith(Policy{Count: 1, Days: 1, Latest: 4}), points: daily,
			want: map[Outcome][]int64{KeptDirectly: {3, 4, 5, 6}, Expired: {1, 2}}},
		{name: "days begin at local midnight", job: jobWith(Policy{Daily: 2}), points: daily,
			in:   Input{Location: time.FixedZone("AEST", 10*60*60)}, // point 5 is on the 18th there
			want: map[Outcome][]int64{KeptDirectly: {4, 6}, Expired: {1, 2, 3, 5}}},
		{name: "equal times fall back to the higher ID, whatever the order given", job: jobWith(Policy{Count: 1}),
			points: []db.RestorePoint{point(1, "2026-05-18 03:00", primary, 0), point(3, "2026-05-18 03:00", primary, 0), point(2, "2026-05-18 03:00", primary, 0)},
			want:   map[Outcome][]int64{KeptDirectly: {3}, Expired: {1, 2}}},

		{name: "ancestors of a kept incremental stay", job: jobWith(Policy{Count: 1}),
			points: []db.RestorePoint{point(1, "2026-05-01 03:00", primary, 0), point(2, "2026-05-02 03:00", primary, 0), point(3, "2026-05-03 03:00", primary, 2), point(4, "2026-05-04 03:00", primary, 3)},
			want:   map[Outcome][]int64{KeptDirectly: {4}, KeptAsAncestor: {2, 3}, Expired: {1}}},
		{name: "ancestors stay under long-term retention", job: jobWith(Policy{Latest: 1}),
			points: []db.RestorePoint{point(1, "2026-05-01 03:00", primary, 0), point(2, "2026-05-02 03:00", primary, 0), point(3, "2026-05-03 03:00", primary, 2)},
			want:   map[Outcome][]int64{KeptDirectly: {3}, KeptAsAncestor: {2}, Expired: {1}}},
		{name: "a missing parent and a looping chain end the walk", job: jobWith(Policy{Count: 2}),
			points: []db.RestorePoint{point(1, "2026-05-01 03:00", primary, 2), point(2, "2026-05-02 03:00", primary, 1), point(3, "2026-05-03 03:00", primary, 99)},
			want:   map[Outcome][]int64{KeptDirectly: {2, 3}, KeptAsAncestor: {1}}},

		{name: "each Destination by its own policy", job: jobWith(Policy{Count: 1},
			db.JobDestination{StorageDestID: second, InheritRetention: true, RetentionCount: 9},
			db.JobDestination{StorageDestID: own, KeepLatest: 2}),
			points: []db.RestorePoint{
				point(1, "2026-05-01 03:00", 0, 0), point(2, "2026-05-02 03:00", primary, 0), // 0 means the Primary
				point(3, "2026-05-01 03:00", second, 0), point(4, "2026-05-02 03:00", second, 0),
				point(5, "2026-05-01 03:00", own, 0), point(6, "2026-05-02 03:00", own, 0), point(7, "2026-05-03 03:00", own, 0),
			},
			want: map[Outcome][]int64{KeptDirectly: {2, 4, 6, 7}, Expired: {1, 3, 5}}},
		{name: "a draft replaces the Job's policy but not a Secondary's own", job: jobWith(Policy{Latest: 9, Count: 9},
			db.JobDestination{StorageDestID: second, InheritRetention: true},
			db.JobDestination{StorageDestID: own, RetentionCount: 2}),
			in: Input{Draft: &Policy{Daily: 1}},
			points: []db.RestorePoint{
				point(1, "2026-05-01 03:00", primary, 0), point(2, "2026-05-02 03:00", primary, 0),
				point(3, "2026-05-01 03:00", second, 0), point(4, "2026-05-02 03:00", second, 0),
				point(5, "2026-05-01 03:00", own, 0), point(6, "2026-05-02 03:00", own, 0),
			},
			want: map[Outcome][]int64{KeptDirectly: {2, 4, 5, 6}, Expired: {1, 3}}},
		{name: "a Secondary whose own retention is empty keeps everything", job: jobWith(Policy{Count: 1},
			db.JobDestination{StorageDestID: own}),
			points: []db.RestorePoint{point(1, "2026-05-01 03:00", own, 0), point(2, "2026-05-02 03:00", own, 0)},
			want:   map[Outcome][]int64{KeptDirectly: {1, 2}}},

		{name: "imported history is exempt but still counts", job: jobWith(Policy{Count: 2}),
			points: []db.RestorePoint{legacy(point(1, "2026-05-01 03:00", primary, 0)), point(2, "2026-05-02 03:00", primary, 0), legacy(point(3, "2026-05-03 03:00", primary, 0)), point(4, "2026-05-04 03:00", primary, 0)},
			want:   map[Outcome][]int64{KeptDirectly: {3, 4}, Exempt: {1}, Expired: {2}}},
		{name: "an Imported History Job is exempt", job: func() db.Job {
			j := jobWith(Policy{Count: 1})
			j.JobKind = db.JobKindLegacyHistory
			return j
		}(),
			points: daily[4:],
			want:   map[Outcome][]int64{KeptDirectly: {2}, Exempt: {1}}},
		{name: "an untouched Destination is exempt", job: jobWith(Policy{Count: 1}),
			in:     Input{Untouched: map[int64]bool{former: true}},
			points: []db.RestorePoint{point(1, "2026-05-01 03:00", former, 0), point(2, "2026-05-02 03:00", former, 0), point(3, "2026-05-01 03:00", primary, 0), point(4, "2026-05-02 03:00", primary, 0)},
			want:   map[Outcome][]int64{KeptDirectly: {2, 4}, Exempt: {1}, Expired: {3}}},

		{name: "a former Destination by its own points", job: jobWith(Policy{Count: 1}),
			points: []db.RestorePoint{point(1, "2026-05-01 03:00", former, 0), point(2, "2026-05-02 03:00", former, 0), point(3, "2026-05-03 03:00", primary, 1)},
			want:   map[Outcome][]int64{KeptDirectly: {2, 3}, KeptAsAncestor: {1}}},
		{name: "a former Destination keeps the parent another Destination needs", job: jobWith(Policy{Count: 1}),
			in:     Input{ProtectNeededCopies: true},
			points: []db.RestorePoint{point(1, "2026-05-01 03:00", former, 0), point(2, "2026-05-02 03:00", former, 0), point(3, "2026-05-03 03:00", primary, 1)},
			want:   map[Outcome][]int64{KeptDirectly: {2, 3}, KeptAsAncestor: {1}}},
		{name: "a former Destination keeps the Job's newest point", job: jobWith(Policy{Days: 1}),
			in:     Input{ProtectNeededCopies: true},
			points: []db.RestorePoint{point(1, "2026-05-01 03:00", former, 0), point(2, "2026-05-02 03:00", former, 0), point(3, "2026-04-01 03:00", primary, 0)},
			want:   map[Outcome][]int64{KeptDirectly: {2}, Expired: {1, 3}}},
		{name: "the Job's newest point on a former Destination keeps its ancestors", job: jobWith(Policy{Days: 1}),
			in: Input{ProtectNeededCopies: true},
			points: []db.RestorePoint{
				point(1, "2026-04-01 03:00", former, 0), point(2, "2026-05-01 03:00", former, 0), point(3, "2026-05-02 03:00", former, 2),
				point(4, "2026-05-03 03:00", former, 3), point(5, "2026-04-01 03:00", primary, 0),
			},
			want: map[Outcome][]int64{KeptDirectly: {4}, KeptAsAncestor: {2, 3}, Expired: {1, 5}}},
		{name: "a current Destination keeps the ancestors a chain on another one needs", job: jobWith(Policy{Count: 1},
			db.JobDestination{StorageDestID: own, RetentionCount: 2}),
			points: []db.RestorePoint{
				point(1, "2026-05-01 03:00", primary, 0), point(2, "2026-05-02 03:00", primary, 0), point(3, "2026-05-03 03:00", primary, 2), point(4, "2026-05-09 03:00", primary, 0),
				point(5, "2026-05-01 04:00", own, 1), point(6, "2026-05-04 03:00", own, 3), point(7, "2026-05-05 03:00", own, 0),
			},
			want: map[Outcome][]int64{KeptDirectly: {4, 6, 7}, KeptAsAncestor: {2, 3}, Expired: {1, 5}}},
		{name: "an exempt point keeps its ancestors too", job: jobWith(Policy{Count: 1}),
			in: Input{Untouched: map[int64]bool{former: true}},
			points: []db.RestorePoint{
				point(1, "2026-05-01 03:00", primary, 0), point(2, "2026-05-09 03:00", primary, 0),
				point(3, "2026-05-02 03:00", former, 1), point(4, "2026-05-03 03:00", former, 0),
			},
			want: map[Outcome][]int64{KeptDirectly: {2, 4}, KeptAsAncestor: {1}, Exempt: {3}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in := tc.in
			in.Job, in.Points, in.Now = tc.job, tc.points, now
			if in.Location == nil {
				in.Location = time.UTC
			}
			given := slices.Clone(tc.points)
			assertOutcomes(t, Evaluate(in), tc.points, tc.want)
			if !slices.EqualFunc(given, tc.points, func(a, b db.RestorePoint) bool { return a.ID == b.ID }) {
				t.Error("Evaluate reordered the caller's points")
			}
		})
	}
}

func TestPlanReportsDestinationDependentsAndExpired(t *testing.T) {
	t.Parallel()
	points := []db.RestorePoint{
		point(1, "2026-05-01 03:00", primary, 0),
		point(2, "2026-05-02 03:00", primary, 0),
		point(3, "2026-05-03 03:00", primary, 2),
		point(4, "2026-05-04 03:00", primary, 3),
		point(5, "2026-05-05 03:00", primary, 2),
		point(6, "2026-04-01 03:00", primary, 0),
		point(7, "2026-05-01 03:00", former, 0),
		point(8, "2026-05-02 03:00", former, 0),
	}
	plan := Evaluate(Input{Job: jobWith(Policy{Latest: 2}), Points: points, Now: now}) // server time zone
	for id, want := range map[int64]Verdict{
		2:  {StorageDestID: primary, Outcome: KeptAsAncestor, Dependents: 2},
		3:  {StorageDestID: primary, Outcome: KeptAsAncestor, Dependents: 1},
		7:  {StorageDestID: former, Outcome: KeptDirectly},
		99: {},
	} {
		if got := plan.Of(id); got != want {
			t.Errorf("Of(%d) = %+v, want %+v", id, got, want)
		}
	}
	var ids []int64
	for _, rp := range plan.Expired(primary) {
		ids = append(ids, rp.ID)
	}
	if !slices.Equal(ids, []int64{1, 6}) {
		t.Errorf("Expired(primary) = %v, want 1 then 6, newest first", ids)
	}
	if got := plan.Expired(former); got != nil {
		t.Errorf("Expired(former) = %v, want none", got)
	}
}

// A sweep prunes former Destinations after current ones, so what a former
// Destination still has to keep depends on what went before.
func TestPreviewFollowsTheSweepOrder(t *testing.T) {
	t.Parallel()
	job := jobWith(Policy{Latest: 1}, db.JobDestination{StorageDestID: own, RetentionDays: 1})
	points := []db.RestorePoint{
		// The own Secondary's days policy expires the Job's newest points...
		point(9, "2026-05-10 03:00", own, 0),
		// ...so point 8 becomes the Job's latest, and its parent is needed.
		point(8, "2026-05-09 03:00", primary, 1),
		point(1, "2026-04-01 03:00", former, 0),
		point(2, "2026-04-02 03:00", former, 0),
		point(3, "2026-04-03 03:00", former, 0),
		point(4, "2026-04-01 03:00", former2, 0),
		point(5, "2026-04-02 03:00", former2, 0),
	}
	in := Input{Job: job, Points: points, Now: now, Location: time.UTC}
	assertOutcomes(t, Preview(in), points, map[Outcome][]int64{
		KeptDirectly: {3, 5, 8}, KeptAsAncestor: {1}, Expired: {2, 4, 9},
	})
	// A sweep that starts now decides the same (#1079).
	in.ProtectNeededCopies = true
	assertOutcomes(t, Evaluate(in), points, map[Outcome][]int64{
		KeptDirectly: {3, 5, 8}, KeptAsAncestor: {1}, Expired: {2, 4, 9},
	})
	assertOutcomes(t, Preview(Input{Job: job, Now: now}), nil, nil)
}

// A former Destination's points can come to be needed only once the sweep has
// pruned the current ones. The ancestors they need there must still exist.
func TestSweepKeepsAncestorsThatFormerDestinationsWillNeed(t *testing.T) {
	t.Parallel()
	points := []db.RestorePoint{
		point(1, "2026-04-01 03:00", primary, 0),
		point(2, "2026-04-02 03:00", former, 1), // the Job's newest once 3 has expired
		point(3, "2026-04-03 03:00", primary, 0),
	}
	in := Input{Job: jobWith(Policy{Days: 1}), Points: points, Now: now, Location: time.UTC, ProtectNeededCopies: true}
	want := map[Outcome][]int64{KeptDirectly: {2}, KeptAsAncestor: {1}, Expired: {3}}
	assertOutcomes(t, Preview(in), points, want)
	assertOutcomes(t, Evaluate(in), points, want)
	if got := Evaluate(in).Of(1).Dependents; got != 1 {
		t.Errorf("point 1 has %d dependents, want 1", got)
	}
	// The next step of the same sweep decides the same about what is left.
	in.Points = points[:2]
	assertOutcomes(t, Evaluate(in), in.Points, map[Outcome][]int64{KeptDirectly: {2}, KeptAsAncestor: {1}})
}

// A Destination that did not answer still holds points its policy expires. What
// they need on a former Destination stays until they are gone.
func TestFormerDestinationKeepsWhatADeferredOneStillNeeds(t *testing.T) {
	t.Parallel()
	points := []db.RestorePoint{
		point(1, "2026-04-01 03:00", former, 0),
		point(2, "2026-04-02 03:00", former, 0),
		point(3, "2026-04-03 03:00", own, 1), // expired there, not deleted yet
		point(4, "2026-05-18 03:00", primary, 0),
	}
	in := Input{
		Job:    jobWith(Policy{Latest: 1, Monthly: 2}, db.JobDestination{StorageDestID: own, RetentionDays: 1}),
		Points: points, Now: now, Location: time.UTC, ProtectNeededCopies: true,
	}
	if got := Evaluate(in).Of(1).Outcome; got != KeptAsAncestor {
		t.Errorf("point 1 is %v, want it kept as an ancestor", got)
	}
}
