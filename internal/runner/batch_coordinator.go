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

// Batch container orchestration (#800, #851). One coordinator owns container
// probing, shared Snapshot-and-Resume planning and capture, per-member prepare
// and snapshot release, and cancellation-immune restart in start order for
// both Container Groups (one_by_one) and stop_all mode.
//
// Invariants (ADR 0017):
//   - Vault only starts containers it stopped, in start order, from a
//     cancellation-immune path.
//   - A shared snapshot is taken once per dataset or subvolume and released
//     exactly once, after every member that reads it has archived.

// containerProber inspects containers read-only before a batch stops them.
type containerProber interface {
	ProbeContainer(ctx context.Context, item engine.BackupItem) (engine.ContainerProbe, error)
	Close() error
}

func (r *Runner) newContainerProber() (containerProber, error) {
	if r.containerProbe != nil {
		return r.containerProbe()
	}
	return engine.NewContainerHandler()
}

// batchSnapshotter plans shared Snapshot-and-Resume snapshots across
// several containers; *snapresume.Manager satisfies it through
// snapresumeBatch.
type batchSnapshotter interface {
	Plan(sources []string) (batchSnapshotPlan, error)
}

type batchSnapshotPlan interface {
	Filesystem() snapresume.Filesystem
	Targets() []string
	Take(ctx context.Context) (batchSnapshotSession, error)
}

type batchSnapshotSession interface {
	engine.SnapshotView
	Release()
}

type snapresumeBatch struct{ m *snapresume.Manager }

func (s snapresumeBatch) Plan(sources []string) (batchSnapshotPlan, error) {
	p, err := s.m.Plan(sources)
	if err != nil {
		return nil, err
	}
	return snapresumePlan{p}, nil
}

type snapresumePlan struct{ p *snapresume.Plan }

func (p snapresumePlan) Filesystem() snapresume.Filesystem { return p.p.Filesystem() }
func (p snapresumePlan) Targets() []string                 { return p.p.Targets() }
func (p snapresumePlan) Take(ctx context.Context) (batchSnapshotSession, error) {
	s, err := p.p.Take(ctx)
	if err != nil {
		return nil, err
	}
	return s, nil
}

func (r *Runner) batchSnapshotter() batchSnapshotter {
	if r.batchSnapshots != nil {
		return r.batchSnapshots
	}
	return snapresumeBatch{snapresume.Default}
}

// memberOutcome is what the run records for one container a batch stopped.
type memberOutcome struct {
	group     string
	managed   bool // Vault stopped it as part of the batch
	mode      string
	reason    string
	stoppedAt time.Time
	startedAt time.Time
}

// batchMember is one container of a batch with its parsed settings.
type batchMember struct {
	item     db.JobItem
	settings map[string]any
	probe    engine.ContainerProbe
	probeErr error
}

func (m batchMember) name() string         { return m.item.ItemName }
func (m batchMember) coordinateOnly() bool { return db.CoordinateOnly(m.settings) }
func (m batchMember) keepRunning() bool    { return db.KeepRunning(m.settings) }

// stoppable: a member a batch stops. One that could not be inspected is
// still stopped (the stop inspects it again and a failure aborts the
// group), so it is never archived live by mistake.
func (m batchMember) stoppable() bool {
	return !m.keepRunning() && (m.probeErr != nil || m.probe.Running)
}

// containerID is the ID to stop and start: the probe's, else the item's.
func (m batchMember) containerID() string {
	if m.probeErr == nil && m.probe.ID != "" {
		return m.probe.ID
	}
	return m.item.ItemID
}

func (m batchMember) changedOrUnknown() bool { return m.probeErr != nil || m.probe.Changed }

// batchRestartPolicy decides when snapshot-covered stopped containers restart
// after a shared snapshot is taken.
type batchRestartPolicy int

const (
	// batchRestartWholeGroup restarts all stopped members immediately once the
	// group's shared snapshot succeeds, otherwise holds them until finish.
	batchRestartWholeGroup batchRestartPolicy = iota
	// batchRestartEarlyPrefix restarts the longest start-order prefix of
	// snapshot-covered stopped containers without splitting any Container
	// Group, holding the rest until archiving finishes.
	batchRestartEarlyPrefix
)

// batchUnit is one Container Group (or one ungrouped container) inside a
// batchCoordinator, with members in start order.
type batchUnit struct {
	group   string
	members []batchMember // start order

	wanted  bool // Snapshot-and-Resume is on for at least one stoppable backed-up member
	planned bool
	plan    batchSnapshotPlan
	fs      snapresume.Filesystem
	sources []string
	reason  string
	logged  bool // fallback already logged by takeSharedSnapshot
}

func (u *batchUnit) memberNames(filter func(batchMember) bool) []string {
	var out []string
	for _, m := range u.members {
		if filter == nil || filter(m) {
			out = append(out, m.name())
		}
	}
	return out
}

// trackedSnapshotSession enforces release-once independently of the
// underlying batchSnapshotSession implementation.
type trackedSnapshotSession struct {
	sess     batchSnapshotSession
	readers  []string
	released bool
}

func (s *trackedSnapshotSession) releaseOnce() {
	if s.released {
		return
	}
	s.released = true
	s.sess.Release()
}

type batchCoordinatorConfig struct {
	r               *Runner
	runID           int64
	jobID           int64
	job             db.Job
	plan            containerOrderPlan
	probeItem       func(db.JobItem) engine.BackupItem
	units           []containerUnit
	logPrefix       string
	logGroup        string
	restartPolicy   batchRestartPolicy
	probeChanged    bool
	outcomes        map[string]*memberOutcome
	restartFailures map[string]error
}

// batchCoordinator is the single coordinator shared by Container Groups
// (one_by_one) and stop_all mode.
type batchCoordinator struct {
	r         *Runner
	runID     int64
	jobID     int64
	job       db.Job
	plan      containerOrderPlan
	probeItem func(db.JobItem) engine.BackupItem

	logPrefix     string
	logGroup      string
	restartPolicy batchRestartPolicy
	probeChanged  bool

	units []batchUnit

	// down holds containers Vault actually stopped that have not yet been
	// restarted, in stop order (reverse start order).
	down []engine.ContainerStopTarget

	sessions []*trackedSnapshotSession
	views    map[string]batchSnapshotSession
	viewsAt  map[string]time.Time // just before the snapshot
	archived map[string]bool

	outcomes        map[string]*memberOutcome
	restartFailures map[string]error

	dumpCtx      context.Context
	cleanupDumps func()
	finished     bool
}

func newBatchCoordinator(cfg batchCoordinatorConfig) *batchCoordinator {
	outcomes := cfg.outcomes
	if outcomes == nil {
		outcomes = map[string]*memberOutcome{}
	}
	restartFailures := cfg.restartFailures
	if restartFailures == nil {
		restartFailures = map[string]error{}
	}
	c := &batchCoordinator{
		r:               cfg.r,
		runID:           cfg.runID,
		jobID:           cfg.jobID,
		job:             cfg.job,
		plan:            cfg.plan,
		probeItem:       cfg.probeItem,
		logPrefix:       cfg.logPrefix,
		logGroup:        cfg.logGroup,
		restartPolicy:   cfg.restartPolicy,
		probeChanged:    cfg.probeChanged,
		views:           map[string]batchSnapshotSession{},
		viewsAt:         map[string]time.Time{},
		archived:        map[string]bool{},
		outcomes:        outcomes,
		restartFailures: restartFailures,
	}
	for _, u := range cfg.units {
		unit := batchUnit{group: u.Group}
		for _, it := range u.Members {
			settings, _ := it.ParsedSettings()
			if settings == nil {
				settings = map[string]any{}
			}
			unit.members = append(unit.members, batchMember{item: it, settings: settings})
			if _, ok := c.outcomes[it.ItemName]; !ok {
				c.outcomes[it.ItemName] = &memberOutcome{group: u.Group}
			}
		}
		c.units = append(c.units, unit)
	}
	return c
}

func (c *batchCoordinator) log(level, msg string, fields map[string]any) {
	if c.logGroup != "" {
		if fields == nil {
			fields = map[string]any{}
		}
		fields["container_group"] = c.logGroup
	}
	c.r.runLog(c.runID, level, c.logPrefix+": "+msg, fields)
}

// probeUnits inspects containers read-only before stopping. Returns false if
// Docker could not be reached for probing.
func (c *batchCoordinator) probeUnits(ctx context.Context) bool {
	prober, err := c.r.newContainerProber()
	if err != nil {
		if c.probeChanged {
			for ui := range c.units {
				for mi := range c.units[ui].members {
					c.units[ui].members[mi].probeErr = err
				}
			}
			c.log(runLogLevelWarn, fmt.Sprintf("could not inspect the members: %v", err), nil)
		} else {
			c.log(runLogLevelWarn, fmt.Sprintf("Snapshot-and-Resume not used: could not inspect the containers: %v", err), nil)
		}
		return false
	}
	defer func() {
		if cerr := prober.Close(); cerr != nil {
			log.Printf("runner: closing Docker client: %v", cerr)
		}
	}()
	for ui := range c.units {
		u := &c.units[ui]
		for mi := range u.members {
			m := &u.members[mi]
			if !c.probeChanged && m.keepRunning() {
				continue
			}
			pi := c.probeItem(m.item)
			if !c.probeChanged {
				// stop_all never reads Changed: skip the change walk.
				delete(pi.Settings, "changed_since")
			}
			m.probe, m.probeErr = prober.ProbeContainer(ctx, pi)
			if c.probeChanged && m.probeErr != nil {
				c.log(runLogLevelWarn, fmt.Sprintf("could not inspect %s: %v", m.name(), m.probeErr), map[string]any{"item_name": m.name()})
			}
		}
	}
	return true
}

// planUnits plans one shared snapshot per unit across its stoppable backed-up
// members (all or nothing per unit).
func (c *batchCoordinator) planUnits() {
	for ui := range c.units {
		c.planUnit(&c.units[ui])
	}
}

func (c *batchCoordinator) planUnit(u *batchUnit) {
	var sources, off, unknown []string
	on := 0
	for _, m := range u.members {
		if m.coordinateOnly() || !m.stoppable() {
			continue
		}
		if !effectiveSnapshotResume(c.job, m.settings) {
			off = append(off, m.name())
			continue
		}
		on++
		if m.probeErr != nil {
			unknown = append(unknown, m.name())
		}
		sources = append(sources, m.probe.Sources...)
	}
	if on == 0 {
		return
	}
	u.wanted = true
	switch {
	case len(unknown) > 0:
		u.reason = "could not inspect " + strings.Join(unknown, ", ")
		return
	case len(off) > 0:
		u.reason = fmt.Sprintf("Snapshot-and-Resume is off for %s in this Container Group", strings.Join(off, ", "))
		return
	case len(sources) == 0:
		u.reason = "no volumes to snapshot"
		return
	}
	plan, err := c.r.batchSnapshotter().Plan(sources)
	if err != nil {
		u.reason = ineligibleReason(err)
		return
	}
	u.planned = true
	u.plan = plan
	u.fs = plan.Filesystem()
	u.sources = sources
}

// recordStopped appends containers Vault actually stopped to c.down and marks
// their outcomes managed with the stop timestamp.
func (c *batchCoordinator) recordStopped(stopped []engine.ContainerStopTarget, at time.Time) {
	for _, s := range stopped {
		c.down = append(c.down, s)
		if out := c.outcomes[s.Name]; out != nil {
			out.managed = true
			out.stoppedAt = at
		}
	}
}

// stopOneByOne stops the stoppable members of a single-unit Container Group in
// reverse start order, one at a time, aborting at the first failure or
// cancellation. Any container already stopped is recorded in c.down.
func (c *batchCoordinator) stopOneByOne(ctx context.Context) error {
	var targets []engine.ContainerStopTarget
	for ui := len(c.units) - 1; ui >= 0; ui-- {
		members := c.units[ui].members
		for i := len(members) - 1; i >= 0; i-- {
			m := members[i]
			if !m.stoppable() {
				continue
			}
			targets = append(targets, engine.ContainerStopTarget{
				ID: m.containerID(), Name: m.name(), TimeoutSeconds: effectiveStopTimeout(c.job, m.settings),
			})
		}
	}
	if len(targets) == 0 {
		return nil
	}
	names := make([]string, len(targets))
	for i, t := range targets {
		names[i] = t.Name
	}
	c.log(runLogLevelInfo, "stopping "+strings.Join(names, ", "), map[string]any{"stop_order": names})
	ctl, err := c.r.containerCtl()
	if err != nil {
		return fmt.Errorf("connecting to Docker: %w", err)
	}
	defer closeContainerCtl(ctl)
	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("cancelled before stopping %s: %w", t.Name, err)
		}
		at := time.Now()
		res := ctl.StopContainersInOrder(ctx, []engine.ContainerStopTarget{t})
		c.recordStopped(res.Stopped, at)
		if ferr := res.Failed[t.Name]; ferr != nil {
			return ferr
		}
	}
	return nil
}

// stopAll stops every container in stop_all mode via the #798 ordered stop
// and records every stopped container in c.down.
func (c *batchCoordinator) stopAll(ctx context.Context, resolvedIDs map[string]string) map[string]error {
	at := time.Now()
	stopped, failures := c.r.stopAllContainers(ctx, c.runID, c.job, c.plan, resolvedIDs)
	c.recordStopped(stopped, at)
	return failures
}

// afterStop verifies planned units against what actually stopped, takes shared
// snapshots per filesystem, records fallback/disabled modes, and restarts
// covered containers according to c.restartPolicy.
func (c *batchCoordinator) afterStop(ctx context.Context, stopFailures map[string]error) {
	downSet := map[string]bool{}
	for _, t := range c.down {
		downSet[t.Name] = true
	}

	byFS := map[snapresume.Filesystem][]int{}
	for ui := range c.units {
		u := &c.units[ui]
		if !u.planned {
			continue
		}
		// Coverage is decided from what the stop actually did: a member the
		// batch stopped that was not running when inspected (crash looping, or
		// started meanwhile) has no planned sources, so its unit is archived
		// while stopped, never live.
		for _, m := range u.members {
			if m.coordinateOnly() || m.keepRunning() {
				continue
			}
			if !m.probe.Running && m.probeErr == nil {
				if downSet[m.name()] || stopFailures[m.name()] != nil {
					u.planned = false
					u.reason = fmt.Sprintf("%s was not running when inspected", m.name())
					break
				}
				continue
			}
			if !downSet[m.name()] || stopFailures[m.name()] != nil {
				u.planned = false
				u.reason = fmt.Sprintf("%s did not stop", m.name())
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
		c.takeSharedSnapshot(ctx, idx, downSet, early)
	}

	c.recordUnsnapshottedModes(downSet)

	if len(early) == 0 || len(c.down) == 0 {
		return
	}

	switch c.restartPolicy {
	case batchRestartWholeGroup:
		// Everything this group archives now comes from the snapshot: restart
		// the group straight away.
		c.restartDown(ctx, "restarted", true)
	case batchRestartEarlyPrefix:
		restart, remaining := c.earlyPrefix(c.down, early)
		c.down = remaining
		if len(restart) > 0 {
			c.restartTargets(ctx, restart, "restarted from the shared snapshot", true)
		}
	}
}

func (c *batchCoordinator) takeSharedSnapshot(ctx context.Context, idx []int, downSet, early map[string]bool) {
	var plan batchSnapshotPlan
	if len(idx) == 1 && c.units[idx[0]].plan != nil {
		plan = c.units[idx[0]].plan
	} else {
		var sources []string
		for _, ui := range idx {
			sources = append(sources, c.units[ui].sources...)
		}
		var err error
		plan, err = c.r.batchSnapshotter().Plan(sources)
		if err != nil {
			reason := ineligibleReason(err)
			for _, ui := range idx {
				c.units[ui].planned, c.units[ui].reason = false, reason
			}
			return
		}
	}

	taken := time.Now()
	sess, err := plan.Take(ctx)
	if err != nil {
		var inel *snapresume.IneligibleError
		level, why := runLogLevelWarn, "creating the snapshot failed: "+err.Error()
		if errors.As(err, &inel) {
			level, why = runLogLevelInfo, inel.Reason
		}
		for _, ui := range idx {
			c.units[ui].planned, c.units[ui].reason = false, why
			if c.logGroup != "" {
				c.units[ui].logged = true
			}
		}
		if c.logGroup != "" || level == runLogLevelWarn {
			c.log(level, "Snapshot-and-Resume not used, archiving while stopped: "+why, map[string]any{"snapshot_fallback_reason": why})
		}
		return
	}

	tracked := &trackedSnapshotSession{sess: sess}
	c.sessions = append(c.sessions, tracked)
	var covered []string
	for _, ui := range idx {
		for _, m := range c.units[ui].members {
			if m.coordinateOnly() {
				if downSet[m.name()] {
					early[m.name()] = true
				}
				continue
			}
			if !downSet[m.name()] {
				continue
			}
			early[m.name()] = true
			c.views[m.name()], c.viewsAt[m.name()] = sess, taken
			tracked.readers = append(tracked.readers, m.name())
			c.outcomes[m.name()].mode = string(sess.Filesystem())
			covered = append(covered, m.name())
		}
	}
	slices.SortStableFunc(covered, func(a, b string) int { return c.startIndex(a) - c.startIndex(b) })
	kind := "dataset(s)"
	if sess.Filesystem() == snapresume.Btrfs {
		kind = "subvolume(s)"
	}
	fields := map[string]any{"snapshot_mode": string(sess.Filesystem()), "snapshot_targets": plan.Targets()}
	if c.logGroup == "" {
		fields["members"] = covered
	}
	c.log(runLogLevelInfo, fmt.Sprintf("%s snapshot of %d %s shared by %s", fsLabel(sess.Filesystem()), len(plan.Targets()), kind, strings.Join(covered, ", ")), fields)
}

func (c *batchCoordinator) recordUnsnapshottedModes(downSet map[string]bool) {
	for ui := range c.units {
		u := &c.units[ui]
		mode, reason := engine.SnapshotModeDisabled, ""
		if u.wanted && !u.planned {
			mode, reason = engine.SnapshotModeFallback, u.reason
		}
		for _, m := range u.members {
			if m.coordinateOnly() || !downSet[m.name()] {
				continue
			}
			out := c.outcomes[m.name()]
			if out == nil || out.mode != "" {
				continue
			}
			out.mode, out.reason = mode, reason
			if mode == engine.SnapshotModeFallback && !effectiveSnapshotResume(c.job, m.settings) {
				out.mode, out.reason = engine.SnapshotModeDisabled, ""
			}
		}
		if u.wanted && !u.planned && u.reason != "" && !u.logged {
			if c.logGroup != "" {
				c.log(runLogLevelInfo, "Snapshot-and-Resume not used, archiving while stopped: "+u.reason,
					map[string]any{"snapshot_fallback_reason": u.reason})
			} else {
				c.log(runLogLevelInfo, fmt.Sprintf("Snapshot-and-Resume not used for %s, archiving while stopped: %s",
					strings.Join(u.memberNames(nil), ", "), u.reason),
					map[string]any{"container_group": u.group, "snapshot_fallback_reason": u.reason})
			}
		}
	}
}

// earlyPrefix splits the stopped containers (stop order) into those that
// restart now and those that wait for the restart after archiving. Only the
// longest start-order prefix of covered containers restarts early, so no
// container starts while one before it in the start order (a dependency) is
// still down; a group is kept whole by cutting the prefix before any group
// that would straddle it. Both results are in stop order.
func (c *batchCoordinator) earlyPrefix(stopped []engine.ContainerStopTarget, early map[string]bool) (restart, remaining []engine.ContainerStopTarget) {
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
		for _, u := range c.units {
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
		c.log(runLogLevelInfo, fmt.Sprintf("%s stays stopped until after archiving, to keep the start order (%s is not covered by the snapshot)",
			strings.Join(held, ", "), start[cut].Name), map[string]any{"held": held, "blocked_by": start[cut].Name})
	}
	restart, remaining = slices.Clone(start[:cut]), slices.Clone(start[cut:])
	slices.Reverse(restart)
	slices.Reverse(remaining)
	return restart, remaining
}

func (c *batchCoordinator) startIndex(name string) int {
	for i, it := range c.plan.Start {
		if it.ItemName == name {
			return i
		}
	}
	return len(c.plan.Start)
}

// restartDown starts every container the coordinator still holds stopped, in
// start order with post-start waits. Starts ignore cancellation.
func (c *batchCoordinator) restartDown(ctx context.Context, logVerb string, asyncHealth bool) map[string]error {
	if len(c.down) == 0 {
		return nil
	}
	targets := c.down
	c.down = nil
	return c.restartTargets(ctx, targets, logVerb, asyncHealth)
}

// restartTargets starts targets (given in stop order) in start order with
// post-start waits, recording failures, restart times, logs, and optional
// background health checks.
func (c *batchCoordinator) restartTargets(ctx context.Context, stopOrder []engine.ContainerStopTarget, logVerb string, asyncHealth bool) map[string]error {
	if len(stopOrder) == 0 {
		return nil
	}
	var (
		startOrder []engine.ContainerStopTarget
		failures   map[string]error
	)
	if c.logGroup != "" {
		startOrder, failures, _ = c.r.startStoppedTargets(ctx, c.runID, stopOrder, c.plan)
	} else {
		startOrder = slices.Clone(stopOrder)
		slices.Reverse(startOrder)
		failures = c.r.restartStoppedContainers(ctx, c.runID, stopOrder, c.plan)
	}
	now := time.Now()
	var started, ids []string
	for _, t := range startOrder {
		if e, failed := failures[t.Name]; failed {
			c.restartFailures[t.Name] = e
			if c.logGroup != "" {
				c.log(runLogLevelError, fmt.Sprintf("restart failed: %s: %v", t.Name, e), map[string]any{"item_name": t.Name, "error": e.Error()})
			}
			continue
		}
		if out := c.outcomes[t.Name]; out != nil {
			out.startedAt = now
		}
		started = append(started, t.Name)
		ids = append(ids, t.ID)
	}
	if len(started) > 0 {
		if logVerb != "" {
			if c.logGroup != "" {
				c.log(runLogLevelInfo, logVerb+" "+strings.Join(started, ", "), map[string]any{"start_order": started})
			} else {
				c.log(runLogLevelInfo, logVerb+": "+strings.Join(started, ", "), map[string]any{"start_order": started})
			}
		}
		if asyncHealth {
			c.r.checkRestartedHealth(c.jobID, c.runID, ids, started)
		}
	}
	return failures
}

// prepare adjusts a container's engine settings and context: a container this
// coordinator stopped carries SettingRunningBeforeStop (and no_stop when
// setNoStop is true), any batch-owned pre-stop Database Dump, and — when
// covered by a shared snapshot — that snapshot view only.
func (c *batchCoordinator) prepare(ctx context.Context, name string, settings map[string]any, setNoStop bool) context.Context {
	// Only a container the batch took down skips its own stop or reads the
	// shared snapshot; anything else keeps the engine's normal decision.
	if out := c.outcomes[name]; out == nil || !out.managed {
		return ctx
	}
	if setNoStop {
		settings["no_stop"] = true
	}
	settings[engine.SettingRunningBeforeStop] = true
	if c.dumpCtx != nil {
		if d, ok := engine.PreStopDatabaseDumpFrom(c.dumpCtx, name); ok {
			ctx = engine.WithPreStopDatabaseDumps(ctx, map[string]*engine.LiveDatabaseDump{name: d})
		}
	}
	if v, ok := c.views[name]; ok {
		settings[engine.SettingSnapshotViewRequired] = true
		ctx = engine.WithSnapshotView(ctx, v, c.viewsAt[name])
	}
	return ctx
}

// step notifies the coordinator that the run loop has reached name: every item
// before name has finished archiving, so any shared snapshot whose readers are
// all behind is released immediately, once.
func (c *batchCoordinator) step(name string) {
	for _, s := range c.sessions {
		if s.released {
			continue
		}
		done := true
		for _, reader := range s.readers {
			if !c.archived[reader] {
				done = false
				break
			}
		}
		if done {
			s.releaseOnce()
		}
	}
	c.archived[name] = true
}

// releaseSnapshots releases every snapshot session still held, at most once.
func (c *batchCoordinator) releaseSnapshots() {
	for _, s := range c.sessions {
		s.releaseOnce()
	}
}

// finish releases any remaining snapshots once, restarts any containers still
// held stopped in start order, and cleans up staged dumps. Safe to call again.
func (c *batchCoordinator) finish(ctx context.Context, logVerb string, asyncHealth bool) map[string]error {
	if c.finished {
		return nil
	}
	c.finished = true
	c.releaseSnapshots()
	failures := c.restartDown(ctx, logVerb, asyncHealth)
	if c.cleanupDumps != nil {
		c.cleanupDumps()
		c.cleanupDumps = nil
	}
	return failures
}

// abandon is the deferred, cancellation-immune safety net for a panic or early
// return: every unreleased snapshot is released once and every container Vault
// still holds stopped is restarted in start order with context.Background().
func (c *batchCoordinator) abandon(logVerb string, asyncHealth bool) {
	c.finish(context.Background(), logVerb, asyncHealth)
}

func ineligibleReason(err error) string {
	var inel *snapresume.IneligibleError
	if errors.As(err, &inel) {
		return inel.Reason
	}
	return err.Error()
}

func fsLabel(fs snapresume.Filesystem) string {
	if fs == snapresume.ZFS {
		return "ZFS"
	}
	return string(fs)
}

// annotateBatchResults records on each result entry the container's Container
// Group and, for containers a batch stopped, the batch's Snapshot-and-Resume
// outcome and downtime (replacing the engine's, which cannot see the batch).
func annotateBatchResults(results []map[string]any, outcomes map[string]*memberOutcome) {
	for _, res := range results {
		name, _ := res["name"].(string)
		out, ok := outcomes[name]
		if !ok {
			continue
		}
		if out.group != "" {
			res["container_group"] = out.group
		}
		if !out.managed {
			continue
		}
		if out.mode != "" {
			res["snapshot_mode"] = out.mode
		}
		if out.reason != "" {
			res["snapshot_fallback_reason"] = out.reason
		} else {
			delete(res, "snapshot_fallback_reason")
		}
		if !out.stoppedAt.IsZero() && !out.startedAt.IsZero() {
			res["container_downtime_ms"] = out.startedAt.Sub(out.stoppedAt).Milliseconds()
		}
	}
}

// addUnreportedRestartFailures fails, as their own result entries, the
// containers Vault could not restart that have no item result (a
// skip_backup member): a container left down never yields a green run.
func addUnreportedRestartFailures(results []map[string]any, failures map[string]error) ([]map[string]any, []string) {
	have := map[string]bool{}
	for _, res := range results {
		if n, ok := res["name"].(string); ok {
			have[n] = true
		}
	}
	var added []string
	names := make([]string, 0, len(failures))
	for n := range failures {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		if have[n] {
			continue
		}
		results = append(results, map[string]any{
			"name": n, "type": "container", "status": "failed",
			"error": fmt.Errorf("restarting container after backup: %w", failures[n]).Error(),
		})
		added = append(added, n)
	}
	return results, added
}

// checkRestartedHealth verifies, in the background, containers a batch
// restarted: informational only, like the per-item check in one_by_one.
func (r *Runner) checkRestartedHealth(jobID, runID int64, ids, names []string) {
	healthChecks := r.healthGroup(runID)
	healthChecks.Add(1)
	go func() {
		defer healthChecks.Done()
		defer guardPanic("container health check")
		for i, id := range ids {
			res, err := r.verifyContainerHealth(id, names[i], 60*time.Second)
			if err != nil {
				log.Printf("runner: health check error for %s: %v", names[i], err)
				continue
			}
			res.Message = redactHealthMessage(res.Message)
			r.broadcast(map[string]any{
				"type": "container_health_check", "job_id": jobID, "name": res.ContainerName,
				"status": res.Status, "message": res.Message, "duration_ms": res.Duration.Milliseconds(),
			})
			level := "info"
			if res.Status == "unhealthy" || res.Status == "failed" {
				level = "warn"
			}
			r.logActivity(level, "health", fmt.Sprintf("Health check, container=%s, status=%s", res.ContainerName, res.Status),
				structuredDetails(map[string]any{
					"job_id": jobID, "run_id": runID, "container_name": res.ContainerName,
					"status": res.Status, "message": res.Message, "duration_ms": res.Duration.Milliseconds(),
				}))
		}
	}()
}
