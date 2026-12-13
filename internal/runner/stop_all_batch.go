package runner

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/snapresume"
)

// stopAllBatch adds shared Snapshot-and-Resume snapshots and batch
// accounting to stop_all mode (#800). The #798 ordered stop and restart stay
// in charge of Docker; this decides which stopped containers can restart
// early because one shared snapshot per dataset or subvolume holds their
// volumes, and keeps the rest stopped until they are archived.
//
// A Container Group restarts early only as a whole: if any member that is
// backed up cannot be snapshotted (or did not stop), the whole group stays
// stopped, so a group never runs half-started against stopped peers.
type stopAllBatch struct {
	r         *Runner
	runID     int64
	jobID     int64
	job       db.Job
	plan      containerOrderPlan
	probeItem func(db.JobItem) engine.BackupItem

	units     []stopAllUnit
	stoppedAt time.Time

	views    map[string]batchSnapshotSession // member name -> its snapshot
	sessions []batchSnapshotSession
	readers  map[batchSnapshotSession][]string // covered members of each session
	archived map[string]bool                   // items the run loop has moved past
	outcomes map[string]*memberOutcome

	restartFailures map[string]error
}

type stopAllUnit struct {
	group   string
	members []batchMember
	// planned: every stoppable, backed-up member can be snapshotted;
	// sources and fs describe the unit's plan. reason says why not.
	planned bool
	fs      snapresume.Filesystem
	sources []string
	reason  string
	wanted  bool // Snapshot-and-Resume is on for some member
}

func (r *Runner) newStopAllBatch(runID int64, job db.Job, plan containerOrderPlan, probeItem func(db.JobItem) engine.BackupItem) *stopAllBatch {
	b := &stopAllBatch{r: r, runID: runID, jobID: job.ID, job: job, plan: plan, probeItem: probeItem,
		views: map[string]batchSnapshotSession{}, readers: map[batchSnapshotSession][]string{}, archived: map[string]bool{}, outcomes: map[string]*memberOutcome{}, restartFailures: map[string]error{}}
	for _, u := range groupContainerUnits(plan.Start) {
		unit := stopAllUnit{group: u.Group}
		for _, it := range u.Members {
			settings, _ := it.ParsedSettings()
			if settings == nil {
				settings = map[string]any{}
			}
			unit.members = append(unit.members, batchMember{item: it, settings: settings})
			b.outcomes[it.ItemName] = &memberOutcome{group: u.Group}
		}
		b.units = append(b.units, unit)
	}
	return b
}

func (b *stopAllBatch) log(level, msg string, fields map[string]any) {
	b.r.runLog(b.runID, level, "Stop all containers: "+msg, fields)
}

// planSnapshots probes every container and plans each unit's snapshot,
// read-only, before anything stops.
func (b *stopAllBatch) planSnapshots(ctx context.Context) {
	if b == nil {
		return
	}
	prober, err := b.r.newContainerProber()
	if err != nil {
		b.log(runLogLevelWarn, fmt.Sprintf("Snapshot-and-Resume not used: could not inspect the containers: %v", err), nil)
		return
	}
	defer func() {
		if cerr := prober.Close(); cerr != nil {
			log.Printf("runner: closing Docker client: %v", cerr)
		}
	}()
	for ui := range b.units {
		u := &b.units[ui]
		for mi := range u.members {
			m := &u.members[mi]
			if m.keepRunning() {
				continue
			}
			// stop_all never reads Changed: skip the change walk.
			pi := b.probeItem(m.item)
			delete(pi.Settings, "changed_since")
			m.probe, m.probeErr = prober.ProbeContainer(ctx, pi)
		}
		b.planUnit(u)
	}
}

func (b *stopAllBatch) planUnit(u *stopAllUnit) {
	var off []string
	for _, m := range u.members {
		if m.coordinateOnly() || m.keepRunning() {
			continue
		}
		if m.probeErr != nil {
			u.reason = fmt.Sprintf("could not inspect %s: %v", m.name(), m.probeErr)
			u.wanted = u.wanted || effectiveSnapshotResume(b.job, m.settings)
			return
		}
		if !m.probe.Running {
			continue
		}
		if !effectiveSnapshotResume(b.job, m.settings) {
			off = append(off, m.name())
			continue
		}
		u.wanted = true
		u.sources = append(u.sources, m.probe.Sources...)
	}
	switch {
	case !u.wanted:
		return
	case len(off) > 0:
		u.reason = fmt.Sprintf("Snapshot-and-Resume is off for %s in this Container Group", strings.Join(off, ", "))
		return
	case len(u.sources) == 0:
		u.reason = "no volumes to snapshot"
		return
	}
	p, err := b.r.batchSnapshotter().Plan(u.sources)
	if err != nil {
		u.reason = ineligibleReason(err)
		return
	}
	u.planned, u.fs = true, p.Filesystem()
}

// afterStop takes the shared snapshots once the batch is stopped, restarts
// the containers they cover in start order, and returns the containers
// still stopped (in stop order) for the restart after archiving.
func (b *stopAllBatch) afterStop(ctx context.Context, stopped []engine.ContainerStopTarget, failures map[string]error) []engine.ContainerStopTarget {
	if b == nil {
		return stopped
	}
	down := map[string]bool{}
	for _, t := range stopped {
		down[t.Name] = true
		if out := b.outcomes[t.Name]; out != nil {
			out.managed, out.stoppedAt = true, b.stoppedAt
		}
	}
	// Units whose every stoppable backed-up member is down without error.
	byFS := map[snapresume.Filesystem][]int{}
	for ui := range b.units {
		u := &b.units[ui]
		if !u.planned {
			continue
		}
		// Coverage is decided from what the stop actually did: a member
		// the batch stopped that was not running when it was inspected
		// (crash looping, or started meanwhile) has no planned sources, so
		// its unit is archived while stopped, never live.
		for _, m := range u.members {
			if m.coordinateOnly() || m.keepRunning() {
				continue
			}
			if !m.probe.Running {
				if down[m.name()] || failures[m.name()] != nil {
					u.planned, u.reason = false, fmt.Sprintf("%s was not running when inspected", m.name())
					break
				}
				continue
			}
			if !down[m.name()] || failures[m.name()] != nil {
				u.planned, u.reason = false, fmt.Sprintf("%s did not stop", m.name())
				break
			}
		}
		if u.planned {
			byFS[u.fs] = append(byFS[u.fs], ui)
		}
	}
	early := map[string]bool{}
	for _, fs := range []snapresume.Filesystem{snapresume.ZFS, snapresume.Btrfs} {
		idx := byFS[fs]
		if len(idx) == 0 {
			continue
		}
		b.takeShared(ctx, idx, early)
	}
	for ui := range b.units {
		u := &b.units[ui]
		mode, reason := engine.SnapshotModeDisabled, ""
		if u.wanted && !u.planned {
			mode, reason = engine.SnapshotModeFallback, u.reason
		}
		for _, m := range u.members {
			out := b.outcomes[m.name()]
			if out.mode != "" || m.coordinateOnly() {
				continue
			}
			out.mode, out.reason = mode, reason
			if mode == engine.SnapshotModeFallback && !effectiveSnapshotResume(b.job, m.settings) {
				out.mode, out.reason = engine.SnapshotModeDisabled, ""
			}
		}
		if u.wanted && !u.planned && u.reason != "" {
			b.log(runLogLevelInfo, fmt.Sprintf("Snapshot-and-Resume not used for %s, archiving while stopped: %s",
				strings.Join(unitMemberNames(u), ", "), u.reason), map[string]any{"container_group": u.group, "snapshot_fallback_reason": u.reason})
		}
	}
	if len(early) == 0 {
		return stopped
	}
	restart, remaining := b.earlyPrefix(stopped, early)
	b.restart(ctx, restart, "restarted from the shared snapshot")
	return remaining
}

// earlyPrefix splits the stopped containers (stop order) into those that
// restart now and those that wait for the restart after archiving. Only the
// longest start-order prefix of covered containers restarts early, so no
// container starts while one before it in the start order (a dependency) is
// still down; a group is kept whole by cutting the prefix before any group
// that would straddle it. Both results are in stop order.
func (b *stopAllBatch) earlyPrefix(stopped []engine.ContainerStopTarget, early map[string]bool) (restart, remaining []engine.ContainerStopTarget) {
	start := slices.Clone(stopped)
	slices.Reverse(start)
	pos := map[string]int{}
	for i, t := range start {
		pos[t.Name] = i
	}
	cut := 0
	for cut < len(start) && early[start[cut].Name] {
		cut++
	}
	for changed := true; changed; {
		changed = false
		for _, u := range b.units {
			lo, hi := len(start), -1
			for _, m := range u.members {
				if i, ok := pos[m.name()]; ok {
					lo, hi = min(lo, i), max(hi, i)
				}
			}
			if lo < cut && hi >= cut {
				cut, changed = lo, true
			}
		}
	}
	var held []string
	for i, t := range start {
		if i >= cut && early[t.Name] {
			held = append(held, t.Name)
		}
	}
	if len(held) > 0 && cut < len(start) {
		b.log(runLogLevelInfo, fmt.Sprintf("%s stays stopped until after archiving, to keep the start order (%s is not covered by the snapshot)",
			strings.Join(held, ", "), start[cut].Name), map[string]any{"held": held, "blocked_by": start[cut].Name})
	}
	restart, remaining = slices.Clone(start[:cut]), slices.Clone(start[cut:])
	slices.Reverse(restart)
	slices.Reverse(remaining)
	return restart, remaining
}

func unitMemberNames(u *stopAllUnit) []string {
	out := make([]string, len(u.members))
	for i, m := range u.members {
		out[i] = m.name()
	}
	return out
}

// takeShared plans and takes one snapshot over the units of one
// filesystem; on success every member of those units restarts early.
func (b *stopAllBatch) takeShared(ctx context.Context, idx []int, early map[string]bool) {
	var sources, covered []string
	for _, ui := range idx {
		sources = append(sources, b.units[ui].sources...)
	}
	fail := func(level, reason string) {
		for _, ui := range idx {
			b.units[ui].planned, b.units[ui].reason = false, reason
		}
		if level == runLogLevelWarn {
			b.log(level, "Snapshot-and-Resume not used, archiving while stopped: "+reason, map[string]any{"snapshot_fallback_reason": reason})
		}
	}
	plan, err := b.r.batchSnapshotter().Plan(sources)
	if err != nil {
		fail(runLogLevelInfo, ineligibleReason(err))
		return
	}
	sess, err := plan.Take(ctx)
	if err != nil {
		var inel *snapresume.IneligibleError
		if errors.As(err, &inel) {
			fail(runLogLevelInfo, inel.Reason)
		} else {
			fail(runLogLevelWarn, "creating the snapshot failed: "+err.Error())
		}
		return
	}
	b.sessions = append(b.sessions, sess)
	for _, ui := range idx {
		for _, m := range b.units[ui].members {
			if m.coordinateOnly() {
				early[m.name()] = true
				continue
			}
			if m.keepRunning() || !m.probe.Running {
				continue
			}
			early[m.name()] = true
			b.views[m.name()] = sess
			b.readers[sess] = append(b.readers[sess], m.name())
			b.outcomes[m.name()].mode = string(sess.Filesystem())
			covered = append(covered, m.name())
		}
	}
	slices.SortStableFunc(covered, func(a, c string) int { return b.startIndex(a) - b.startIndex(c) })
	kind := "dataset(s)"
	if sess.Filesystem() == snapresume.Btrfs {
		kind = "subvolume(s)"
	}
	b.log(runLogLevelInfo, fmt.Sprintf("%s snapshot of %d %s shared by %s", fsLabel(sess.Filesystem()), len(plan.Targets()), kind, strings.Join(covered, ", ")),
		map[string]any{"snapshot_mode": string(sess.Filesystem()), "snapshot_targets": plan.Targets(), "members": covered})
}

func (b *stopAllBatch) startIndex(name string) int {
	for i, it := range b.plan.Start {
		if it.ItemName == name {
			return i
		}
	}
	return len(b.plan.Start)
}

// restart starts targets (given in stop order) in start order with
// post-start waits, recording failures and restart times.
func (b *stopAllBatch) restart(ctx context.Context, stopOrder []engine.ContainerStopTarget, what string) {
	if len(stopOrder) == 0 {
		return
	}
	startOrder := slices.Clone(stopOrder)
	slices.Reverse(startOrder)
	failures := map[string]error{}
	ctl, err := b.r.containerCtl()
	if err != nil {
		for _, t := range startOrder {
			failures[t.Name] = fmt.Errorf("connecting to Docker: %w", err)
		}
	} else {
		failures = b.r.startContainersInOrder(ctx, b.runID, ctl, startOrder, b.plan)
		closeContainerCtl(ctl)
	}
	now := time.Now()
	var names, ids []string
	for _, t := range startOrder {
		if e, failed := failures[t.Name]; failed {
			b.restartFailures[t.Name] = e
			b.r.runLog(b.runID, runLogLevelError, fmt.Sprintf("Restart failed: %s: %v", t.Name, e),
				map[string]any{"item_name": t.Name, "error": e.Error()})
			continue
		}
		if out := b.outcomes[t.Name]; out != nil {
			out.startedAt = now
		}
		names = append(names, t.Name)
		ids = append(ids, t.ID)
	}
	if len(names) > 0 {
		b.log(runLogLevelInfo, what+": "+strings.Join(names, ", "), map[string]any{"start_order": names})
		b.r.checkRestartedHealth(b.jobID, b.runID, ids, names)
	}
}

// markRestarted records the restart time of containers the #798 restart
// brought back after archiving.
func (b *stopAllBatch) markRestarted(stopped []engine.ContainerStopTarget, failures map[string]error) {
	if b == nil {
		return
	}
	now := time.Now()
	for _, t := range stopped {
		if _, failed := failures[t.Name]; failed {
			continue
		}
		if out := b.outcomes[t.Name]; out != nil {
			out.startedAt = now
		}
	}
}

// prepare makes a container that restarted from the shared snapshot
// archive from it, and only from it, and has a container the batch stopped
// saved as running.
func (b *stopAllBatch) prepare(ctx context.Context, name string, settings map[string]any) context.Context {
	if b == nil {
		return ctx
	}
	if out := b.outcomes[name]; out != nil && out.managed {
		settings[engine.SettingRunningBeforeStop] = true
	}
	v, ok := b.views[name]
	if !ok {
		return ctx
	}
	settings[engine.SettingSnapshotViewRequired] = true
	return engine.WithSnapshotView(ctx, v)
}

// step is called as the run loop reaches each item: every item before it
// has been archived (or staged), so a shared snapshot whose readers are all
// behind is destroyed now rather than after the run's uploads and health
// checks.
func (b *stopAllBatch) step(name string) {
	if b == nil {
		return
	}
	for _, sess := range b.sessions {
		done := true
		for _, n := range b.readers[sess] {
			if !b.archived[n] {
				done = false
				break
			}
		}
		if done {
			sess.Release()
		}
	}
	b.archived[name] = true
}

// release destroys the shared snapshots, once, after every container that
// reads them has been archived. Safe to call again.
func (b *stopAllBatch) release() {
	if b == nil {
		return
	}
	for _, s := range b.sessions {
		s.Release()
	}
	b.sessions = nil
}
