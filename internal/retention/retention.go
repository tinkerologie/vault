// Package retention decides which of a Job's Restore Points its Retention
// Policy keeps. It is the only owner of that rule: the sweep after a Backup
// Run, the Job editor's preview and the Restore Point list all ask here.
//
// The package deletes nothing: the Runner takes the Destination's lock and
// deletes what Sweep returns. All it reads itself is which Destinations no sweep
// deletes from, so that no caller can leave that out.
package retention

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/deststore"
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

// Destinations looks up a Destination. *db.DB implements it.
type Destinations interface {
	GetStorageDestinationContext(ctx context.Context, id int64) (db.StorageDestination, error)
}

// Evaluation applies a Job's Retention Policies to its Restore Points. The
// sweep, the preview and the Restore Point list all start from New, so they
// cannot follow different rules.
//
// Each Destination is judged by its own policy (ADR 0014). Besides what the
// policy keeps, these stay:
//   - on a former Destination, the Job's newest Restore Point;
//   - imported history, a point imported from Proxmox Backup Server, a point whose
//     backup was not found, and everything on a Destination no sweep deletes from;
//   - every ancestor of a point that stays, and of any point still recorded on
//     another Destination, even one that is about to expire there. That
//     Destination may be skipped, so the ancestor waits for a later sweep
//     (#1079).
//
// So a sweep never leaves a Restore Point without its parent, whichever
// Destinations it reaches.
type Evaluation struct {
	job       db.Job
	points    []db.RestorePoint // newest first
	destOf    []int64           // by position in points
	parentOf  []int             // position of the parent, or -1
	untouched map[int64]bool    // Destinations no sweep deletes from
	apart     []bool            // by position in points: imported from PBS
	now       time.Time
	loc       *time.Location // where days, weeks, months and years begin
}

// New prepares the evaluation of points, which are all of the Job's Restore
// Points in any order. Only their identity, time, parent, Destination, import
// fields and metadata matter.
func New(ctx context.Context, dests Destinations, job db.Job, points []db.RestorePoint) (Evaluation, error) {
	untouched := make(map[int64]bool)
	for _, rp := range points {
		destID := db.EffectiveStorageDestID(rp, job)
		if _, checked := untouched[destID]; checked {
			continue
		}
		dest, err := dests.GetStorageDestinationContext(ctx, destID)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return Evaluation{}, fmt.Errorf("read storage destination %d: %w", destID, err)
		}
		untouched[destID] = err != nil || dest.IsReadOnlyLegacy() || !deststore.AppliesRetention(dest)
	}
	return newEvaluation(job, points, untouched, time.Now(), time.Local), nil
}

func newEvaluation(job db.Job, points []db.RestorePoint, untouched map[int64]bool, now time.Time, loc *time.Location) Evaluation {
	points = slices.Clone(points)
	slices.SortFunc(points, func(a, b db.RestorePoint) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(b.ID, a.ID)
	})
	e := Evaluation{
		job: job, points: points, untouched: untouched, now: now, loc: loc,
		destOf: make([]int64, len(points)), parentOf: make([]int, len(points)), apart: make([]bool, len(points)),
	}
	at := make(map[int64]int, len(points))
	for i, rp := range points {
		at[rp.ID] = i
		e.destOf[i] = db.EffectiveStorageDestID(rp, job)
		e.apart[i] = rp.ImportedFromPBS()
	}
	for i, rp := range points {
		e.parentOf[i] = -1
		if parent, held := at[rp.ParentRestorePointID]; held && parent != i {
			e.parentOf[i] = parent
		}
	}
	return e
}

// WithDraft returns the evaluation with draft as the Job's own policy. A
// Secondary with its own retention keeps it.
func (e Evaluation) WithDraft(draft Policy) Evaluation {
	e.job = withPolicy(e.job, draft)
	return e
}

// Sweep returns what a sweep of destID that starts now deletes, newest first,
// and how many Restore Points it holds. It judges the points as they are.
func (e Evaluation) Sweep(destID int64) (expired []db.RestorePoint, held int) {
	verdicts := make([]Verdict, len(e.points))
	e.judge(destID, make([]bool, len(e.points)), verdicts)
	for i, v := range verdicts {
		if e.destOf[i] == destID {
			held++
		}
		if v.Outcome == Expired {
			expired = append(expired, e.points[i])
		}
	}
	return expired, held
}

// Preview foretells the next sweep of every Destination, in the order a Backup
// Run makes them and with each one reachable.
func (e Evaluation) Preview() Plan {
	verdicts := make([]Verdict, len(e.points))
	gone := make([]bool, len(e.points))
	for _, destID := range e.sweepOrder() {
		direct := e.judge(destID, gone, verdicts)
		dependents := e.dependents(true, func(i int) bool { return direct[i] })
		for i := range e.points {
			if e.destOf[i] == destID {
				verdicts[i].Dependents = dependents[i]
				gone[i] = verdicts[i].Outcome == Expired
			}
		}
	}
	e.countDependentsElsewhere(verdicts)

	plan := Plan{verdicts: make(map[int64]Verdict, len(e.points))}
	for i, rp := range e.points {
		plan.verdicts[rp.ID] = verdicts[i]
	}
	return plan
}

// judge records the verdict on every point of destID and returns which ones its
// policy keeps. Points that are gone were deleted by an earlier sweep.
func (e Evaluation) judge(destID int64, gone []bool, verdicts []Verdict) (direct []bool) {
	var here []int
	newest := -1
	for i := range e.points {
		// A backup that was not found must not take the place of one that exists,
		// nor an imported one, which stays anyway, that of one made here.
		if gone[i] || e.apart[i] || e.points[i].UnavailableReason != "" {
			continue
		}
		if newest < 0 {
			newest = i
		}
		if e.destOf[i] == destID {
			here = append(here, i)
		}
	}
	direct = make([]bool, len(e.points))
	e.selectDirect(ForDestination(e.job, destID), here, direct)
	if newest >= 0 && e.destOf[newest] == destID && isFormer(e.job, destID) {
		direct[newest] = true
	}

	exempt := func(i int) bool {
		return e.untouched[destID] || e.apart[i] || e.job.IsLegacyHistory() || e.points[i].IsLegacy() || e.points[i].UnavailableReason != ""
	}
	needed := make([]bool, len(e.points))
	for i := range e.points {
		if gone[i] || (e.destOf[i] == destID && !direct[i] && !exempt(i)) {
			continue
		}
		// A parent that is already marked has its own ancestors marked too.
		for p := e.parentOf[i]; p >= 0 && !needed[p]; p = e.parentOf[p] {
			needed[p] = true
		}
	}
	for i := range e.points {
		switch {
		case gone[i] || e.destOf[i] != destID:
		case direct[i]:
			verdicts[i].Outcome = KeptDirectly
		case needed[i]:
			verdicts[i].Outcome = KeptAsAncestor
		case exempt(i):
			verdicts[i].Outcome = Exempt
		default:
			verdicts[i].Outcome = Expired
		}
	}
	return direct
}

// countDependentsElsewhere fills in Dependents for ancestors that nothing kept
// on their own Destination needs.
func (e Evaluation) countDependentsElsewhere(verdicts []Verdict) {
	for _, counts := range []func(i int) bool{
		func(i int) bool { return verdicts[i].Outcome == KeptDirectly || verdicts[i].Outcome == Exempt },
		func(int) bool { return true }, // only points that expire later need it
	} {
		missing := func(v Verdict) bool { return v.Outcome == KeptAsAncestor && v.Dependents == 0 }
		if !slices.ContainsFunc(verdicts, missing) {
			return
		}
		dependents := e.dependents(false, counts)
		for i, v := range verdicts {
			if missing(v) {
				verdicts[i].Dependents = dependents[i]
			}
		}
	}
}

// dependents counts, for each point, the counted points whose Backup Chain
// needs it, or with sameDest only through links on one Destination. It adds up
// from the newest links towards the full backups, so a long chain costs no more
// than many short ones.
func (e Evaluation) dependents(sameDest bool, counted func(i int) bool) []int {
	parentOf := e.parentOf
	if sameDest {
		parentOf = slices.Clone(parentOf)
		for i, p := range parentOf {
			if p >= 0 && e.destOf[p] != e.destOf[i] {
				parentOf[i] = -1
			}
		}
	}
	below := make([]int, len(e.points)) // counted points that need this one
	children := make([]int, len(e.points))
	own := func(i int) int {
		if counted(i) {
			return 1
		}
		return 0
	}
	for _, p := range parentOf {
		if p >= 0 {
			children[p]++
		}
	}
	done := make([]bool, len(e.points))
	for i := range e.points {
		for j := i; j >= 0 && !done[j] && children[j] == 0; j = parentOf[j] {
			done[j] = true
			if p := parentOf[j]; p >= 0 {
				below[p] += below[j] + own(j)
				children[p]--
			}
		}
	}
	// Only damaged chains that loop are left. Each point of a loop is needed by
	// everything on it or hanging from it, except itself.
	for i := range e.points {
		if done[i] {
			continue
		}
		total := 0
		for j := i; !done[j]; j = parentOf[j] {
			done[j] = true
			total += below[j] + own(j)
		}
		for j, first := i, true; first || j != i; j, first = parentOf[j], false {
			below[j] = total - own(j)
		}
	}
	return below
}

// sweepOrder lists the Destinations that hold points in the order a Backup Run
// sweeps them: current before former, each by ascending ID.
func (e Evaluation) sweepOrder() []int64 {
	dests := slices.Clone(e.destOf)
	slices.Sort(dests)
	dests = slices.Compact(dests)
	slices.SortStableFunc(dests, func(a, b int64) int {
		switch formerA, formerB := isFormer(e.job, a), isFormer(e.job, b); {
		case formerA == formerB:
			return 0
		case formerB:
			return -1
		}
		return 1
	})
	return dests
}

func isFormer(job db.Job, destID int64) bool {
	return destID != job.StorageDestID && !job.UsesStorageDestination(destID)
}

// Outcome is what retention does with one Restore Point.
type Outcome int

const (
	// Unknown is the outcome of a Restore Point that was not in the Input.
	Unknown Outcome = iota
	// KeptDirectly means the policy itself keeps it.
	KeptDirectly
	// KeptAsAncestor means the Backup Chain of another Restore Point needs it,
	// on any Destination.
	KeptAsAncestor
	// Exempt means the policy does not keep it, but retention never deletes
	// it: imported history, a point imported from Proxmox Backup Server, a
	// backup that was not found, or a Destination that no sweep deletes from.
	Exempt
	// Expired means a sweep deletes it.
	Expired
)

// Verdict is the decision on one Restore Point.
type Verdict struct {
	Outcome Outcome
	// Dependents counts the Restore Points whose Backup Chain needs this one:
	// those the policy keeps on the same Destination. When there are none, it
	// counts the ones kept elsewhere, or else all that still need it. It is
	// never 0 for KeptAsAncestor.
	Dependents int
}

// Plan holds the Verdict on every Restore Point of an Evaluation.
type Plan struct {
	verdicts map[int64]Verdict
}

// Of returns the Verdict on a Restore Point.
func (p Plan) Of(restorePointID int64) Verdict { return p.verdicts[restorePointID] }

// withPolicy returns the Job with p as its own policy.
func withPolicy(job db.Job, p Policy) db.Job {
	job.RetentionCount, job.RetentionDays = p.Count, p.Days
	job.KeepLatest, job.KeepDaily, job.KeepWeekly = p.Latest, p.Daily, p.Weekly
	job.KeepMonthly, job.KeepYearly = p.Monthly, p.Yearly
	return job
}

// selectDirect marks in direct what the policy itself keeps of the points at the
// positions here, newest first.
func (e Evaluation) selectDirect(p Policy, here []int, direct []bool) {
	if !p.LongTerm() {
		if p.Count > 0 && p.Count < len(here) {
			here = here[:p.Count]
		}
		cutoff := e.now.AddDate(0, 0, -p.Days)
		for _, i := range here {
			if p.Days <= 0 || !e.points[i].CreatedAt.Before(cutoff) {
				direct[i] = true
			}
		}
		return
	}

	// Each bucket keeps the newest point of each of its latest periods. One
	// point can fill several buckets.
	buckets := []struct {
		keep   int
		period func(time.Time) [2]int
	}{
		{p.Daily, func(t time.Time) [2]int { return [2]int{t.Year(), t.YearDay()} }},
		{p.Weekly, func(t time.Time) [2]int { y, w := t.ISOWeek(); return [2]int{y, w} }},
		{p.Monthly, func(t time.Time) [2]int { return [2]int{t.Year(), int(t.Month())} }},
		{p.Yearly, func(t time.Time) [2]int { return [2]int{t.Year()} }},
	}
	for _, i := range here[:min(max(p.Latest, 0), len(here))] {
		direct[i] = true
	}
	for _, b := range buckets {
		seen := make(map[[2]int]bool)
		for _, i := range here {
			if len(seen) >= b.keep {
				break
			}
			if period := b.period(e.points[i].CreatedAt.In(e.loc)); !seen[period] {
				seen[period] = true
				direct[i] = true
			}
		}
	}
}
