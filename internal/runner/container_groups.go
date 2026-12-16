package runner

import (
	"context"
	"fmt"
	"strings"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// Container Groups (#800). A Container Group is a per-Job set of container
// items that stop, back up and start together. In one_by_one mode each group
// runs as one unit at its first member's position in the resolved container
// order; in stop_all mode every container is one batch and a group only
// decides which members may restart early from a shared snapshot.
//
// All stop, shared snapshot, release-once and cancellation-immune restart
// logic lives in batchCoordinator (batch_coordinator.go).

// containerUnit is one stop/start unit of a run: a Container Group, or a
// single ungrouped container (Group ""). Members are in start order.
// Post-backup auto-update (#801) reuses this layout to update a group's
// members together.
type containerUnit struct {
	Group   string
	Members []db.JobItem
}

// groupContainerUnits collapses a start order into units. A group's members
// keep their relative start order and the unit takes the first member's
// position; group names are compared after trimming.
func groupContainerUnits(start []db.JobItem) []containerUnit {
	var units []containerUnit
	byGroup := map[string]int{}
	for _, it := range start {
		g := it.ContainerGroup()
		if g == "" {
			units = append(units, containerUnit{Members: []db.JobItem{it}})
			continue
		}
		if idx, ok := byGroup[g]; ok {
			units[idx].Members = append(units[idx].Members, it)
			continue
		}
		byGroup[g] = len(units)
		units = append(units, containerUnit{Group: g, Members: []db.JobItem{it}})
	}
	return units
}

// layoutContainerUnits fills the container slots of items with the units'
// members, each unit's members back to back starting at the first free
// slot, so nothing else runs while a group is stopped. Other items keep
// their places. Without groups this is applyContainerOrder.
func layoutContainerUnits(items []db.JobItem, units []containerUnit) []db.JobItem {
	out := make([]db.JobItem, 0, len(items))
	slot, emitted, next := 0, 0, 0
	for _, it := range items {
		if it.ItemType != "container" {
			out = append(out, it)
			continue
		}
		if emitted <= slot && next < len(units) {
			out = append(out, units[next].Members...)
			emitted += len(units[next].Members)
			next++
		}
		slot++
	}
	return out
}

// countCoordinateOnly counts container items that are only stopped and
// started with their group (skip_backup); they are never backed up, so
// they are not part of a run's item total.
func countCoordinateOnly(items []db.JobItem) int {
	n := 0
	for _, it := range items {
		if it.IsCoordinateOnly() {
			n++
		}
	}
	return n
}

// containerOrchestration runs the Container Groups of one Backup Run and
// collects what they did for the run's accounting.
type containerOrchestration struct {
	r         *Runner
	runID     int64
	jobID     int64
	job       db.Job
	plan      containerOrderPlan
	dest      db.StorageDestination
	probeItem func(db.JobItem) engine.BackupItem

	groups map[string]*groupRun // by member name
	active *groupRun

	restartFailures map[string]error
	outcomes        map[string]*memberOutcome
}

// newContainerOrchestration returns nil when the run has no Container Group
// (stop_all batches are handled by the stop_all path).
func (r *Runner) newContainerOrchestration(runID int64, job db.Job, plan containerOrderPlan, dest db.StorageDestination, probeItem func(db.JobItem) engine.BackupItem) *containerOrchestration {
	o := &containerOrchestration{
		r: r, runID: runID, jobID: job.ID, job: job, plan: plan, dest: dest, probeItem: probeItem,
		groups: map[string]*groupRun{}, restartFailures: map[string]error{}, outcomes: map[string]*memberOutcome{},
	}
	for _, u := range groupContainerUnits(plan.Start) {
		if u.Group == "" {
			continue
		}
		coord := newBatchCoordinator(batchCoordinatorConfig{
			r:               r,
			runID:           runID,
			jobID:           job.ID,
			job:             job,
			plan:            plan,
			probeItem:       probeItem,
			units:           []containerUnit{u},
			logPrefix:       fmt.Sprintf("Container Group %q", u.Group),
			logGroup:        u.Group,
			restartPolicy:   batchRestartWholeGroup,
			probeChanged:    true,
			outcomes:        o.outcomes,
			restartFailures: o.restartFailures,
		})
		g := &groupRun{o: o, name: u.Group, c: coord}
		for _, it := range u.Members {
			o.groups[it.ItemName] = g
		}
	}
	if len(o.groups) == 0 {
		return nil
	}
	return o
}

// step is called for every item of the run's loop, in order. It finishes
// the active group once the loop has moved past it and begins the item's
// group at its first member. Stop failures that abort a group are written
// to stopFailures for every member that would have been backed up.
func (o *containerOrchestration) step(ctx context.Context, item db.JobItem, stopFailures map[string]error) {
	if o == nil {
		return
	}
	g := o.groups[item.ItemName]
	if item.ItemType != "container" {
		g = nil
	}
	if o.active != nil && o.active != g {
		o.active.finish(ctx)
		o.active = nil
	}
	if g == nil || g.begun {
		return
	}
	o.active = g
	g.begin(ctx, stopFailures)
}

// finishActive restarts and releases the group the loop ended in (also
// after a cancelled loop).
func (o *containerOrchestration) finishActive(ctx context.Context) {
	if o == nil || o.active == nil {
		return
	}
	o.active.finish(ctx)
	o.active = nil
}

// abandon is the deferred safety net for a panic or early return: every
// group still holding stopped containers or a snapshot is finished.
func (o *containerOrchestration) abandon() {
	if o == nil {
		return
	}
	for _, g := range o.groups {
		if g.begun && !g.c.finished {
			g.c.abandon("restarted", true)
		}
	}
}

// prepare adjusts a member's engine settings and context: a container the
// group stopped is backed up without a stop of its own (no_stop), with the
// group's pre-stop Database Dumps, and — when it restarted after the shared
// snapshot — from that snapshot only.
func (o *containerOrchestration) prepare(ctx context.Context, name string, settings map[string]any) context.Context {
	if o == nil {
		return ctx
	}
	g := o.groups[name]
	if g == nil || !g.stopped {
		return ctx
	}
	return g.c.prepare(ctx, name, settings, true)
}

// manages reports whether the group restarts this container (so the loop
// must not health-check it straight after its own backup).
func (o *containerOrchestration) manages(name string) bool {
	if o == nil {
		return false
	}
	g := o.groups[name]
	return g != nil && g.stopped
}

// groupRun is a thin adapter over batchCoordinator for one Container Group in
// one_by_one mode.
type groupRun struct {
	o       *containerOrchestration
	name    string
	c       *batchCoordinator
	begun   bool
	stopped bool
}

func (g *groupRun) unit() *batchUnit { return &g.c.units[0] }

// begin runs the group's pre-archive half: decide whether to stop, take live
// Database Dumps, plan the shared snapshot, stop in reverse start order
// (aborting the group on a stop failure), take the shared snapshot and
// restart the group from it.
func (g *groupRun) begin(ctx context.Context, stopFailures map[string]error) {
	g.begun = true
	o := g.o
	u := g.unit()
	coordinate := u.memberNames(batchMember.coordinateOnly)
	g.c.log(runLogLevelInfo, strings.Join(u.memberNames(nil), ", "), map[string]any{
		"members":     u.memberNames(nil),
		"skip_backup": coordinate,
	})

	g.c.probeUnits(ctx)
	if !g.needsStop() {
		g.c.log(runLogLevelInfo, "unchanged since the last backup and no Database Dump; not stopped", nil)
		return
	}
	g.stopped = true

	// Database Dumps need the servers running.
	var backed []db.JobItem
	ids := map[string]string{}
	for _, m := range u.members {
		ids[m.name()] = m.containerID()
		if !m.coordinateOnly() {
			backed = append(backed, m.item)
		}
	}
	g.c.dumpCtx, g.c.cleanupDumps = o.r.preStopDatabaseDumps(ctx, o.runID, backed, ids, o.dest)

	g.c.planUnits()

	if err := g.c.stopOneByOne(ctx); err != nil {
		g.c.log(runLogLevelError, fmt.Sprintf("aborted: %v; restarting the members already stopped", err),
			map[string]any{"error": err.Error()})
		g.c.restartDown(ctx, "restarted", true)
		for _, m := range u.members {
			if !m.coordinateOnly() {
				stopFailures[m.name()] = fmt.Errorf("%s aborted: %w", g.c.logPrefix, err)
			}
		}
		return
	}
	g.c.afterStop(ctx, nil)
}

// needsStop applies the group skip rule: the group is left running only
// when every member that is backed up is unchanged and none makes a live
// copy before its stop (a Database Dump or SQLite Online Backup, #791) —
// the engine's own rule, so it never stops such a member alone. A Keep
// running member is never stopped, so only its changes count.
func (g *groupRun) needsStop() bool {
	for _, m := range g.unit().members {
		if m.coordinateOnly() {
			continue
		}
		if m.changedOrUnknown() || (!m.keepRunning() && engine.LiveCopyBeforeStop(m.settings)) {
			return true
		}
	}
	return false
}

// finish ends the group after its last member: release the shared snapshot
// once, restart whatever is still stopped, and clean up staged dumps.
func (g *groupRun) finish(ctx context.Context) {
	g.c.finish(ctx, "restarted", true)
}
