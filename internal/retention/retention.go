// Package retention decides which of a Job's Restore Points its Retention
// Policy keeps. It is the only owner of that rule: the sweep after a Backup
// Run, the Job editor's preview and the Restore Point list all ask here.
//
// The package is pure. It reads no database and deletes nothing; the Runner
// takes the Destination's lock and deletes what a Plan calls Expired.
package retention

import (
	"slices"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// Policy is one Retention Policy. Long-term buckets, when any is set, apply
// instead of Count and Days. The zero Policy keeps everything.
type Policy struct {
	Count, Days                            int
	Latest, Daily, Weekly, Monthly, Yearly int
}

// ForJob returns the Job's own policy, which applies to its Primary, to
// Secondaries that inherit and to former Destinations.
func ForJob(job db.Job) Policy {
	return Policy{
		Count: job.RetentionCount, Days: job.RetentionDays,
		Latest: job.KeepLatest, Daily: job.KeepDaily, Weekly: job.KeepWeekly,
		Monthly: job.KeepMonthly, Yearly: job.KeepYearly,
	}
}

// ForDestination returns the policy that applies to the Job on destID: a
// Secondary's own retention, or else the Job's.
func ForDestination(job db.Job, destID int64) Policy {
	for _, sd := range job.SecondaryDestinations {
		if sd.StorageDestID == destID && !sd.InheritRetention {
			return Policy{
				Count: sd.RetentionCount, Days: sd.RetentionDays,
				Latest: sd.KeepLatest, Daily: sd.KeepDaily, Weekly: sd.KeepWeekly,
				Monthly: sd.KeepMonthly, Yearly: sd.KeepYearly,
			}
		}
	}
	return ForJob(job)
}

// LongTerm reports whether any long-term bucket is set.
func (p Policy) LongTerm() bool {
	return p.Latest > 0 || p.Daily > 0 || p.Weekly > 0 || p.Monthly > 0 || p.Yearly > 0
}

// Active reports whether the policy can expire anything.
func (p Policy) Active() bool { return p.LongTerm() || p.Count > 0 || p.Days > 0 }

// Input is what a Plan is worked out from.
type Input struct {
	Job db.Job
	// Points are the Job's Restore Points, in any order.
	Points []db.RestorePoint
	// Draft, when set, stands in for the Job's own policy. A Secondary with
	// its own retention keeps it.
	Draft *Policy
	// ProtectNeededCopies also keeps, on a former Destination, the Job's
	// newest Restore Point and those the policy keeps across all of the Job's
	// Restore Points. Without it a former Destination's policy is applied only
	// to the Restore Points it holds. Ancestors of kept points are protected
	// either way.
	ProtectNeededCopies bool
	// Untouched are Destinations no sweep deletes from, such as read-only
	// ones. What the policy would expire there is Exempt.
	Untouched map[int64]bool
	Now       time.Time
	// Location sets where days, weeks, months and years begin; nil means the
	// server's own time zone.
	Location *time.Location
}

// Outcome is what retention does with one Restore Point.
type Outcome int

const (
	// Unknown is the outcome of a Restore Point that was not in the Input.
	Unknown Outcome = iota
	// KeptDirectly means the policy itself keeps it.
	KeptDirectly
	// KeptAsAncestor means a kept incremental or differential needs it, on any
	// Destination.
	KeptAsAncestor
	// Exempt means the policy does not keep it, but retention never deletes
	// it: imported history, or a Destination that is Untouched.
	Exempt
	// Expired means a sweep deletes it.
	Expired
)

// Verdict is the decision on one Restore Point.
type Verdict struct {
	StorageDestID int64
	Outcome       Outcome
	// Dependents counts the directly kept Restore Points on the same
	// Destination whose Backup Chain includes this one. When only chains on
	// other Destinations need it, it counts the kept points there.
	Dependents int
}

// Plan holds the Verdict on every Restore Point of an Input.
type Plan struct {
	points   []db.RestorePoint // newest first
	verdicts map[int64]Verdict
}

// Of returns the Verdict on a Restore Point.
func (p Plan) Of(restorePointID int64) Verdict { return p.verdicts[restorePointID] }

// Expired returns the Restore Points a sweep of destID deletes, newest first.
func (p Plan) Expired(destID int64) []db.RestorePoint {
	var out []db.RestorePoint
	for _, rp := range p.points {
		if v := p.verdicts[rp.ID]; v.Outcome == Expired && v.StorageDestID == destID {
			out = append(out, rp)
		}
	}
	return out
}

// Evaluate decides what a sweep that starts now deletes on each Destination.
// It decides the same after some Destinations were swept as before, so a sweep
// can ask again at every step. A former Destination also keeps what the policy
// needs across the Restore Points as they are, because a Destination that was
// not swept still holds points it would have expired.
func Evaluate(in Input) Plan {
	plan := foretell(in)
	if !in.ProtectNeededCopies {
		return plan
	}
	for _, destID := range destinations(in.Job, plan.points) {
		if !isFormer(in.Job, destID) {
			continue
		}
		asTheyAre := make(map[int64]Verdict)
		judge(in, destID, plan.points, asTheyAre)
		for id, v := range asTheyAre {
			if v.Outcome != Expired && plan.verdicts[id].Outcome == Expired {
				plan.verdicts[id] = v
			}
		}
	}
	return plan
}

// Preview foretells a whole sweep in which every Destination answers. Copies
// still needed on former Destinations are always protected.
func Preview(in Input) Plan {
	in.ProtectNeededCopies = true
	return foretell(in)
}

// foretell judges current Destinations first, then former ones, each by its own
// policy (ADR 0014) and by what the ones before it left. Then it keeps the
// ancestors that kept points need on other Destinations. Those come last, so
// that they do not count as points the policy chose from.
func foretell(in Input) Plan {
	plan := newPlan(in)
	left := plan.points
	for _, destID := range destinations(in.Job, plan.points) {
		judge(in, destID, left, plan.verdicts)
		left = slices.DeleteFunc(slices.Clone(left), func(rp db.RestorePoint) bool {
			return plan.verdicts[rp.ID].Outcome == Expired
		})
	}
	plan.keepAncestorsOf(left)
	return plan
}

// keepAncestorsOf keeps every expired point that the Backup Chain of a kept one
// needs, wherever it is stored (#1079).
func (p Plan) keepAncestorsOf(kept []db.RestorePoint) {
	parentOf := make(map[int64]int64, len(p.points))
	for _, rp := range p.points {
		parentOf[rp.ID] = rp.ParentRestorePointID
	}
	rescued := make(map[int64]bool)
	for _, rp := range kept {
		seen := map[int64]bool{rp.ID: true} // a damaged chain can loop
		for id := rp.ParentRestorePointID; id > 0 && !seen[id]; id = parentOf[id] {
			seen[id] = true
			v, held := p.verdicts[id]
			if !held {
				break
			}
			if v.Outcome == Expired {
				rescued[id] = true
				v.Outcome = KeptAsAncestor
			}
			if rescued[id] && p.verdicts[rp.ID].Outcome != KeptAsAncestor {
				v.Dependents++
			}
			p.verdicts[id] = v
		}
	}
}

func newPlan(in Input) Plan {
	points := slices.Clone(in.Points)
	slices.SortFunc(points, func(a, b db.RestorePoint) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		if a.ID > b.ID {
			return -1
		}
		return 1
	})
	return Plan{points: points, verdicts: make(map[int64]Verdict, len(points))}
}

// destinations lists the Destinations that hold points in the order a sweep
// visits them: current before former, each by ascending ID.
func destinations(job db.Job, points []db.RestorePoint) []int64 {
	var current, former []int64
	seen := make(map[int64]bool)
	for _, rp := range points {
		destID := db.EffectiveStorageDestID(rp, job)
		if seen[destID] {
			continue
		}
		seen[destID] = true
		if isFormer(job, destID) {
			former = append(former, destID)
		} else {
			current = append(current, destID)
		}
	}
	slices.Sort(current)
	slices.Sort(former)
	return append(current, former...)
}

func isFormer(job db.Job, destID int64) bool {
	return destID != job.StorageDestID && !job.UsesStorageDestination(destID)
}

// judge records the Verdict on every point of destID. points are all of the
// Job's Restore Points, newest first.
func judge(in Input, destID int64, points []db.RestorePoint, verdicts map[int64]Verdict) {
	job := in.Job
	if in.Draft != nil {
		job = withPolicy(job, *in.Draft)
	}
	policy := ForDestination(job, destID)

	var here []db.RestorePoint
	for _, rp := range points {
		if db.EffectiveStorageDestID(rp, in.Job) == destID {
			here = append(here, rp)
		}
	}
	direct := policy.selects(here, in.Now, in.Location)
	kept, dependents := withAncestors(here, direct)
	if in.ProtectNeededCopies && isFormer(in.Job, destID) {
		needed, _ := withAncestors(points, policy.selects(points, in.Now, in.Location))
		for id := range needed {
			kept[id] = true
		}
		direct[points[0].ID], kept[points[0].ID] = true, true
	}

	for _, rp := range here {
		v := Verdict{StorageDestID: destID, Dependents: dependents[rp.ID]}
		switch {
		case direct[rp.ID]:
			v.Outcome = KeptDirectly
		case kept[rp.ID]:
			v.Outcome = KeptAsAncestor
		case rp.IsLegacy() || in.Job.IsLegacyHistory() || in.Untouched[destID]:
			v.Outcome = Exempt
		default:
			v.Outcome = Expired
		}
		verdicts[rp.ID] = v
	}
}

// withPolicy returns the Job with p as its own policy.
func withPolicy(job db.Job, p Policy) db.Job {
	job.RetentionCount, job.RetentionDays = p.Count, p.Days
	job.KeepLatest, job.KeepDaily, job.KeepWeekly = p.Latest, p.Daily, p.Weekly
	job.KeepMonthly, job.KeepYearly = p.Monthly, p.Yearly
	return job
}

// selects returns the IDs the policy itself keeps from points, newest first.
func (p Policy) selects(points []db.RestorePoint, now time.Time, loc *time.Location) map[int64]bool {
	kept := make(map[int64]bool, len(points))
	if !p.LongTerm() {
		if p.Count > 0 && p.Count < len(points) {
			points = points[:p.Count]
		}
		cutoff := now.AddDate(0, 0, -p.Days)
		for _, rp := range points {
			if p.Days <= 0 || !rp.CreatedAt.Before(cutoff) {
				kept[rp.ID] = true
			}
		}
		return kept
	}

	// Each bucket keeps the newest point of each of its latest periods. One
	// point can fill several buckets.
	if loc == nil {
		loc = time.Local
	}
	buckets := []struct {
		keep   int
		period func(time.Time) [2]int
	}{
		{p.Daily, func(t time.Time) [2]int { return [2]int{t.Year(), t.YearDay()} }},
		{p.Weekly, func(t time.Time) [2]int { y, w := t.ISOWeek(); return [2]int{y, w} }},
		{p.Monthly, func(t time.Time) [2]int { return [2]int{t.Year(), int(t.Month())} }},
		{p.Yearly, func(t time.Time) [2]int { return [2]int{t.Year()} }},
	}
	for _, rp := range points[:min(max(p.Latest, 0), len(points))] {
		kept[rp.ID] = true
	}
	for _, b := range buckets {
		seen := make(map[[2]int]bool)
		for _, rp := range points {
			if len(seen) >= b.keep {
				break
			}
			if period := b.period(rp.CreatedAt.In(loc)); !seen[period] {
				seen[period] = true
				kept[rp.ID] = true
			}
		}
	}
	return kept
}

// withAncestors returns direct plus every ancestor among points that a direct
// point's Backup Chain needs, and how many direct points need each ancestor.
func withAncestors(points []db.RestorePoint, direct map[int64]bool) (kept map[int64]bool, dependents map[int64]int) {
	parentOf := make(map[int64]int64, len(points))
	for _, rp := range points {
		parentOf[rp.ID] = rp.ParentRestorePointID
	}
	kept = make(map[int64]bool, len(points))
	dependents = make(map[int64]int)
	for id := range direct {
		kept[id] = true
		seen := map[int64]bool{id: true} // a damaged chain can loop
		for parent := parentOf[id]; parent > 0 && !seen[parent]; parent = parentOf[parent] {
			if _, held := parentOf[parent]; !held {
				break
			}
			seen[parent] = true
			kept[parent] = true
			dependents[parent]++
		}
	}
	return kept, dependents
}
