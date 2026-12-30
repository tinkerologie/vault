package retention

import (
	"context"
	"errors"
	"math/rand/v2"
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

// setting is what a test varies besides the Job and its points.
type setting struct {
	draft     *Policy
	untouched map[int64]bool
	loc       *time.Location // nil means UTC
}

func evaluation(job db.Job, points []db.RestorePoint, in setting) Evaluation {
	if in.loc == nil {
		in.loc = time.UTC
	}
	e := newEvaluation(job, points, in.untouched, now, in.loc)
	if in.draft != nil {
		e = e.WithDraft(*in.draft)
	}
	return e
}

func ids(points []db.RestorePoint) []int64 {
	var out []int64
	for _, rp := range points {
		out = append(out, rp.ID)
	}
	return out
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

func TestPreviewPolicies(t *testing.T) {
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
		in     setting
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
			in:   setting{loc: time.FixedZone("AEST", 10*60*60)}, // point 5 is on the 18th there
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
			in: setting{draft: &Policy{Daily: 1}},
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
			in:     setting{untouched: map[int64]bool{former: true}},
			points: []db.RestorePoint{point(1, "2026-05-01 03:00", former, 0), point(2, "2026-05-02 03:00", former, 0), point(3, "2026-05-01 03:00", primary, 0), point(4, "2026-05-02 03:00", primary, 0)},
			want:   map[Outcome][]int64{KeptDirectly: {2, 4}, Exempt: {1}, Expired: {3}}},

		{name: "a former Destination by its own points", job: jobWith(Policy{Count: 1}),
			points: []db.RestorePoint{point(1, "2026-05-01 03:00", former, 0), point(2, "2026-05-02 03:00", former, 0), point(3, "2026-05-03 03:00", primary, 1)},
			want:   map[Outcome][]int64{KeptDirectly: {2, 3}, KeptAsAncestor: {1}}},
		{name: "a former Destination keeps the parent another Destination needs", job: jobWith(Policy{Count: 1}),
			points: []db.RestorePoint{point(1, "2026-05-01 03:00", former, 0), point(2, "2026-05-02 03:00", former, 0), point(3, "2026-05-03 03:00", primary, 1)},
			want:   map[Outcome][]int64{KeptDirectly: {2, 3}, KeptAsAncestor: {1}}},
		{name: "a former Destination keeps the Job's newest point", job: jobWith(Policy{Days: 1}),
			points: []db.RestorePoint{point(1, "2026-05-01 03:00", former, 0), point(2, "2026-05-02 03:00", former, 0), point(3, "2026-04-01 03:00", primary, 0)},
			want:   map[Outcome][]int64{KeptDirectly: {2}, Expired: {1, 3}}},
		{name: "the Job's newest point on a former Destination keeps its ancestors", job: jobWith(Policy{Days: 1}),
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
			// Point 5 is still there when the Primary is swept, so point 1 waits.
			want: map[Outcome][]int64{KeptDirectly: {4, 6, 7}, KeptAsAncestor: {1, 2, 3}, Expired: {5}}},
		{name: "an exempt point keeps its ancestors too", job: jobWith(Policy{Count: 1}),
			in: setting{untouched: map[int64]bool{former: true}},
			points: []db.RestorePoint{
				point(1, "2026-05-01 03:00", primary, 0), point(2, "2026-05-09 03:00", primary, 0),
				point(3, "2026-05-02 03:00", former, 1), point(4, "2026-05-03 03:00", former, 0),
			},
			want: map[Outcome][]int64{KeptDirectly: {2, 4}, KeptAsAncestor: {1}, Exempt: {3}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			given := slices.Clone(tc.points)
			assertOutcomes(t, evaluation(tc.job, tc.points, tc.in).Preview(), tc.points, tc.want)
			if !slices.EqualFunc(given, tc.points, func(a, b db.RestorePoint) bool { return a.ID == b.ID }) {
				t.Error("the evaluation reordered the caller's points")
			}
		})
	}
}

func TestVerdictsAndSweep(t *testing.T) {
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
	e := evaluation(jobWith(Policy{Latest: 2}), points, setting{})
	plan := e.Preview()
	for id, want := range map[int64]Verdict{
		2:  {Outcome: KeptAsAncestor, Dependents: 2},
		3:  {Outcome: KeptAsAncestor, Dependents: 1},
		7:  {Outcome: KeptDirectly},
		99: {},
	} {
		if got := plan.Of(id); got != want {
			t.Errorf("Of(%d) = %+v, want %+v", id, got, want)
		}
	}
	if expired, held := e.Sweep(primary); held != 6 || !slices.Equal(ids(expired), []int64{1, 6}) {
		t.Errorf("Sweep(primary) = %v of %d, want 1 then 6, newest first, of 6", ids(expired), held)
	}
	if expired, held := e.Sweep(former); held != 2 || expired != nil {
		t.Errorf("Sweep(former) = %v of %d, want none of 2", ids(expired), held)
	}
	assertOutcomes(t, evaluation(db.Job{}, nil, setting{}).Preview(), nil, nil)
}

// Dependents is what the UI shows as the number of points that need this one,
// so a point kept only until another Destination's sweep still has some.
func TestDependents(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		points []db.RestorePoint
		of     int64
		want   int
	}{
		{"kept points elsewhere", []db.RestorePoint{
			point(1, "2026-05-01 03:00", primary, 0), point(2, "2026-05-09 03:00", primary, 0),
			point(3, "2026-05-02 03:00", own, 1), point(4, "2026-05-03 03:00", own, 3),
		}, 1, 1},
		{"only points that expire later in the sweep", []db.RestorePoint{
			point(1, "2026-05-01 03:00", primary, 0), point(2, "2026-05-09 03:00", primary, 0),
			point(3, "2026-05-02 03:00", own, 1), point(4, "2026-05-03 03:00", own, 0),
		}, 1, 1},
		{"a loop counts everything on it or hanging from it", []db.RestorePoint{
			point(1, "2026-05-01 03:00", own, 2), point(2, "2026-05-02 03:00", primary, 1), point(3, "2026-05-03 03:00", primary, 2),
			point(4, "2026-05-09 03:00", own, 0),
		}, 1, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			job := jobWith(Policy{Count: 1}, db.JobDestination{StorageDestID: own, RetentionCount: 1})
			if got := evaluation(job, tt.points, setting{}).Preview().Of(tt.of); got != (Verdict{KeptAsAncestor, tt.want}) {
				t.Errorf("Of(%d) = %+v, want an ancestor with %d dependents", tt.of, got, tt.want)
			}
		})
	}
}

// A sweep that misses a Destination leaves points there that need an ancestor
// elsewhere, whether or not the policy keeps them.
func TestSweepWaitsForPointsOnOtherDestinations(t *testing.T) {
	t.Parallel()
	job := jobWith(Policy{Latest: 1})
	points := []db.RestorePoint{
		point(1, "2026-05-01 03:00", primary, 0),
		point(2, "2026-05-02 03:00", former, 1),
		point(3, "2026-05-03 03:00", former, 0),
		point(4, "2026-05-04 03:00", primary, 0),
	}
	assertOutcomes(t, evaluation(job, points, setting{}).Preview(), points, map[Outcome][]int64{
		KeptDirectly: {3, 4}, KeptAsAncestor: {1}, Expired: {2},
	})
	for _, step := range []struct {
		dest int64
		want []int64
	}{{primary, nil}, {former, []int64{2}}, {primary, []int64{1}}, {former, nil}} {
		expired, _ := evaluation(job, points, setting{}).Sweep(step.dest)
		if !slices.Equal(ids(expired), step.want) {
			t.Fatalf("sweep of %d deletes %v, want %v", step.dest, ids(expired), step.want)
		}
		points = slices.DeleteFunc(points, func(rp db.RestorePoint) bool { return slices.Contains(step.want, rp.ID) })
	}
}

// Whatever Destinations a sweep reaches, and in whatever order, no point is left
// without a parent it had, and when it reaches all of them in order the preview
// foretold it.
func TestSweepNeverOrphansAPoint(t *testing.T) {
	t.Parallel()
	dests := []int64{primary, own, former}
	for n := range uint64(3000) {
		rng := rand.New(rand.NewPCG(1071, n))
		policy := func() Policy {
			switch rng.IntN(4) {
			case 0:
				return Policy{Count: 1 + rng.IntN(3)}
			case 1:
				return Policy{Days: 1 + rng.IntN(20)}
			case 2:
				return Policy{Latest: rng.IntN(3), Daily: rng.IntN(3), Weekly: rng.IntN(3), Monthly: rng.IntN(2)}
			}
			return Policy{}
		}
		sec := policy()
		job := jobWith(policy(), db.JobDestination{
			StorageDestID: own, RetentionCount: sec.Count, RetentionDays: sec.Days,
			KeepLatest: sec.Latest, KeepDaily: sec.Daily, KeepWeekly: sec.Weekly, KeepMonthly: sec.Monthly,
		})
		var points []db.RestorePoint
		for id := range int64(4 + rng.IntN(14)) {
			rp := db.RestorePoint{ID: id + 1, StorageDestID: dests[rng.IntN(3)], CreatedAt: now.Add(-time.Duration(rng.IntN(60*24)) * time.Hour)}
			if id > 0 && rng.IntN(3) > 0 {
				rp.ParentRestorePointID = 1 + rng.Int64N(id)
			}
			if rng.IntN(12) == 0 {
				rp = legacy(rp)
			}
			points = append(points, rp)
		}
		in := setting{untouched: map[int64]bool{dests[rng.IntN(3)]: rng.IntN(5) == 0}}
		preview := evaluation(job, points, in).Preview()

		sweep := func(order []int64) []db.RestorePoint {
			left := slices.Clone(points)
			for _, dest := range order {
				expired, _ := evaluation(job, left, in).Sweep(dest)
				left = slices.DeleteFunc(left, func(rp db.RestorePoint) bool { return slices.Contains(ids(expired), rp.ID) })
				for _, rp := range left {
					if rp.ParentRestorePointID != 0 && !slices.Contains(ids(left), rp.ParentRestorePointID) {
						t.Fatalf("case %d, order %v: the sweep of %d left point %d without its parent %d", n, order, dest, rp.ID, rp.ParentRestorePointID)
					}
				}
			}
			return left
		}
		left := ids(sweep(dests))
		for _, rp := range points {
			v := preview.Of(rp.ID)
			if (v.Outcome == Expired) == slices.Contains(left, rp.ID) {
				t.Fatalf("case %d: the preview says %v for point %d, and the sweep left %v", n, v.Outcome, rp.ID, left)
			}
			if v.Outcome == KeptAsAncestor && v.Dependents == 0 {
				t.Fatalf("case %d: point %d is kept for others, but for how many is not known", n, rp.ID)
			}
			if parent := rp.ParentRestorePointID; parent != 0 && v.Outcome != Expired && preview.Of(parent).Outcome == Expired {
				t.Fatalf("case %d: the preview keeps point %d and not its parent %d", n, rp.ID, parent)
			}
		}
		some := slices.Clone(dests)
		rng.Shuffle(len(some), func(a, b int) { some[a], some[b] = some[b], some[a] })
		sweep(some[:1+rng.IntN(2)])
	}
}

// Points on a former Destination can come to be needed only once the sweep has
// pruned the current ones. The ancestors they need there must still exist.
func TestSweepKeepsAncestorsThatFormerDestinationsWillNeed(t *testing.T) {
	t.Parallel()
	points := []db.RestorePoint{
		point(1, "2026-04-01 03:00", primary, 0),
		point(2, "2026-04-02 03:00", former, 1), // the Job's newest once 3 has expired
		point(3, "2026-04-03 03:00", primary, 0),
	}
	job := jobWith(Policy{Days: 1})
	assertOutcomes(t, evaluation(job, points, setting{}).Preview(), points, map[Outcome][]int64{KeptDirectly: {2}, KeptAsAncestor: {1}, Expired: {3}})
	assertOutcomes(t, evaluation(job, points[:2], setting{}).Preview(), points[:2], map[Outcome][]int64{KeptDirectly: {2}, KeptAsAncestor: {1}})
}

// New asks which Destinations no sweep deletes from.
func TestNewExemptsReadOnlyAndMissingDestinations(t *testing.T) {
	t.Parallel()
	const onPBS = 90 // the server does the retention there
	points := []db.RestorePoint{
		point(7, "2020-04-01 03:00", onPBS, 0), point(8, "2020-04-02 03:00", onPBS, 0),
		point(1, "2020-05-01 03:00", primary, 0), point(2, "2020-05-02 03:00", primary, 0),
		point(3, "2020-05-01 03:00", former, 0), point(4, "2020-05-02 03:00", former, 0),
		point(5, "2020-05-01 03:00", former2, 0), point(6, "2020-05-02 03:00", former2, 0),
	}
	dests := lookup{primary: {ID: primary, Type: "local"}, onPBS: {ID: onPBS, Type: "pbs"}, former: {ID: former, ReadOnly: true, MigrationSource: "appdata.backup"}}
	e, err := New(t.Context(), dests, jobWith(Policy{Count: 1}), points)
	if err != nil {
		t.Fatal(err)
	}
	assertOutcomes(t, e.Preview(), points, map[Outcome][]int64{KeptDirectly: {2, 4, 6, 8}, Exempt: {3, 5, 7}, Expired: {1}})

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := New(cancelled, dests, jobWith(Policy{Count: 1}), points); !errors.Is(err, context.Canceled) {
		t.Errorf("New with an unreadable Destination = %v, want the read failure", err)
	}
}

// Where Vault manages the retention on PBS, a backup that was not found takes no
// place in the policy and is never expired.
func TestVaultManagedPBSAndMissingBackups(t *testing.T) {
	t.Parallel()
	points := []db.RestorePoint{
		point(1, "2020-05-01 03:00", primary, 0), point(2, "2020-05-02 03:00", primary, 0),
		point(3, "2020-05-03 03:00", primary, 0), point(4, "2020-05-04 03:00", primary, 0),
	}
	points[0].UnavailableReason, points[3].UnavailableReason = "not found", "not found"
	for mode, want := range map[string]map[Outcome][]int64{
		"vault": {KeptDirectly: {3}, Expired: {2}, Exempt: {1, 4}},
		"pbs":   {KeptDirectly: {3}, Exempt: {1, 2, 4}},
	} {
		dests := lookup{primary: {ID: primary, Type: "pbs", Config: `{"retention_mode":"` + mode + `"}`}}
		e, err := New(t.Context(), dests, jobWith(Policy{Count: 1}), points)
		if err != nil {
			t.Fatal(err)
		}
		assertOutcomes(t, e.Preview(), points, want)
	}
}

type lookup map[int64]db.StorageDestination

func (l lookup) GetStorageDestinationContext(ctx context.Context, id int64) (db.StorageDestination, error) {
	if ctx.Err() != nil {
		return db.StorageDestination{}, ctx.Err()
	}
	dest, ok := l[id]
	if !ok {
		return db.StorageDestination{}, db.ErrNotFound
	}
	return dest, nil
}
