package runner

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/notify"
	"github.com/tinkerologie/vault/internal/unraid"
)

// Post-backup container auto-update (#801). After every container of the
// run has been backed up and restarted, and the Restore Point recorded, the
// containers opted in are checked against their registry and, when the tag
// names a new image, replaced (engine.PendingContainerUpdate). The phase only
// touches a container that:
//
//   - was backed up fully in this run (no skipped files, no failed Database
//     Dump), so the Restore Point just written holds its data;
//   - Vault itself stopped and started again in this run (never one that was
//     not running, Keep running, or left running as unchanged);
//   - is not Coordinate stop/start only.
//
// Every step is journalled in the database before it is taken, and the
// journal is reconciled at daemon start and before each Backup Run, so a
// crash never leaves a container renamed or stopped. When any member of a
// Container Group is updated, the whole group stops in reverse start order
// and starts in start order; after a rollback the rest of the group keeps
// its image. Update problems are warnings and never change the run's
// status; a container left not running raises container.update_failed.

// containerUpdater is the engine's auto-update; a seam for tests.
type containerUpdater interface {
	Prepare(ctx context.Context, t engine.ContainerUpdateTarget) (pendingContainerUpdate, engine.ContainerUpdateOutcome)
	Hold(ctx context.Context, t engine.ContainerUpdateTarget) (pendingContainerUpdate, error)
	Reconcile(ctx context.Context, e engine.UpdateJournalEntry) engine.ReconcileResult
	Close() error
}

// pendingContainerUpdate is a container whose tag names a newer image, or a
// group member held down while another is replaced.
type pendingContainerUpdate interface {
	Stop(ctx, abort context.Context) error
	Replace(abort context.Context) engine.ContainerUpdateOutcome
	Abandon(ctx context.Context, reason string) engine.ContainerUpdateOutcome
	Failed(err error) engine.ContainerUpdateOutcome
}

type engineUpdater struct {
	h *engine.ContainerHandler
	u *engine.ContainerUpdater
}

func (e engineUpdater) Prepare(ctx context.Context, t engine.ContainerUpdateTarget) (pendingContainerUpdate, engine.ContainerUpdateOutcome) {
	p, out := e.u.Prepare(ctx, t)
	if p == nil {
		return nil, out
	}
	return p, out
}

func (e engineUpdater) Hold(ctx context.Context, t engine.ContainerUpdateTarget) (pendingContainerUpdate, error) {
	p, err := e.u.Hold(ctx, t)
	if p == nil {
		return nil, err
	}
	return p, err
}

func (e engineUpdater) Reconcile(ctx context.Context, j engine.UpdateJournalEntry) engine.ReconcileResult {
	return e.h.ReconcileContainerUpdate(ctx, j)
}

func (e engineUpdater) Close() error { return e.h.Close() }

func (r *Runner) newContainerUpdater() (containerUpdater, error) {
	if r.containerUpdate != nil {
		return r.containerUpdate()
	}
	h, err := engine.NewContainerHandler()
	if err != nil {
		return nil, err
	}
	return engineUpdater{h: h, u: h.NewUpdater(nil)}, nil
}

// autoUpdateNow is the auto-update's clock; tests replace it.
var autoUpdateNow = time.Now

// privateWarnInterval is how often a private image is reported at warning
// level; in between it is logged as information.
const privateWarnInterval = 24 * time.Hour

// effectiveAutoUpdate resolves auto-update for one container item: the
// item's "on"/"off" override wins, "inherit" or no override follows the Job.
func effectiveAutoUpdate(job db.Job, settings map[string]any) bool {
	switch v, _ := settings["auto_update"].(string); v {
	case "on":
		return true
	case "off":
		return false
	default:
		return job.AutoUpdateContainersEnabled()
	}
}

// markVaultRestarted records a container whose own backup stopped and
// restarted it (one_by_one, outside a Container Group).
func markVaultRestarted(restarted map[string]bool, name string, result *engine.BackupResult) {
	if rep, ok := engine.SnapshotResumeReportFrom(result); ok && rep.Restarted {
		restarted[name] = true
	}
}

// markBatchRestarted records the containers a Container Group or stop_all
// batch stopped and brought back.
func markBatchRestarted(restarted map[string]bool, outcomes map[string]*memberOutcome, failures map[string]error) {
	for name, out := range outcomes {
		if out == nil || !out.managed || out.stoppedAt.IsZero() || out.startedAt.IsZero() {
			continue
		}
		if _, failed := failures[name]; failed {
			continue
		}
		restarted[name] = true
	}
}

// autoUpdatePhase is the input of one run's update phase.
type autoUpdatePhase struct {
	runID       int64
	jobID       int64
	job         db.Job
	plan        containerOrderPlan
	results     []map[string]any
	restarted   map[string]bool
	resolvedIDs map[string]string
}

// updateCandidate is a container the phase stops: a pending update, or a
// group member held down (hold) while another member is replaced.
type updateCandidate struct {
	item    db.JobItem
	pending pendingContainerUpdate
	hold    bool
	journal *journalRow
}

// journalRow is one container's open journal row.
type journalRow struct {
	mu    sync.Mutex
	id    int64
	entry engine.UpdateJournalEntry
}

// autoUpdateRun is the state of one run's update phase.
type autoUpdateRun struct {
	r       *Runner
	in      autoUpdatePhase
	updater containerUpdater
	abort   context.Context
	byName  map[string]map[string]any
	changed bool
	// open lists journal rows of updates that did not end cleanly.
	open []*journalRow
}

// autoUpdateContainers runs the update phase and records each opted-in
// container's outcome on its result entry ("auto_update"). It reports
// whether any entry changed.
func (r *Runner) autoUpdateContainers(ctx context.Context, in autoUpdatePhase) bool {
	byName := map[string]map[string]any{}
	for _, res := range in.results {
		if n, _ := res["name"].(string); n != "" && res["type"] == "container" {
			byName[n] = res
		}
	}
	units := groupContainerUnits(in.plan.Start)
	opted := 0
	for _, u := range units {
		for _, m := range u.Members {
			if s, _ := m.ParsedSettings(); effectiveAutoUpdate(in.job, s) {
				opted++
			}
		}
	}
	if opted == 0 {
		return false
	}
	r.broadcast(map[string]any{"type": "phase_message", "job_id": in.jobID,
		"message": fmt.Sprintf("Checking %d container(s) for image updates...", opted)})
	r.runLog(in.runID, runLogLevelInfo, fmt.Sprintf("Auto-update: checking %d container(s) for newer images", opted),
		map[string]any{"containers": opted})

	abort, stopAbort := r.drainContext()
	defer stopAbort()
	run := &autoUpdateRun{r: r, in: in, abort: abort, byName: byName}

	updater, err := r.newContainerUpdater()
	if err != nil {
		for _, u := range units {
			for _, m := range u.Members {
				if s, _ := m.ParsedSettings(); effectiveAutoUpdate(in.job, s) && !m.IsCoordinateOnly() {
					run.record(m.ItemName, engine.ContainerUpdateOutcome{Status: engine.UpdateSkipped, Warning: true,
						Reason: fmt.Sprintf("cannot connect to Docker: %v", err)})
				}
			}
		}
		return run.changed
	}
	defer func() { _ = updater.Close() }()
	run.updater = updater

	for _, u := range units {
		run.unit(ctx, u)
	}
	run.repairOpen(ctx)
	return run.changed
}

// record logs an outcome and stores it on the item's result entry.
func (a *autoUpdateRun) record(name string, out engine.ContainerUpdateOutcome) {
	a.r.logUpdateOutcome(a.in.runID, name, out)
	if res := a.byName[name]; res != nil {
		res["auto_update"] = updateEntry(out)
		a.changed = true
	}
	if out.ContainerDown {
		a.r.reportContainerDown(a.in.job, a.in.runID, name, out.Error)
	}
}

// stopping reports why no further container may be stopped, or "".
func (a *autoUpdateRun) stopping(ctx context.Context) string {
	switch {
	case a.abort.Err() != nil:
		return "Vault is shutting down"
	case ctx.Err() != nil:
		return "the Backup Run was cancelled"
	}
	return ""
}

// unit checks one unit's opted-in members and updates the ones that need it.
func (a *autoUpdateRun) unit(ctx context.Context, u containerUnit) {
	var pending []updateCandidate
	for _, m := range u.Members {
		settings, _ := m.ParsedSettings()
		if !effectiveAutoUpdate(a.in.job, settings) {
			continue
		}
		if reason := a.in.skipReason(m, settings, a.byName[m.ItemName]); reason != "" {
			if m.IsCoordinateOnly() {
				a.r.runLog(a.in.runID, runLogLevelInfo, fmt.Sprintf("Not updating %s: %s", m.ItemName, reason),
					map[string]any{"item_name": m.ItemName})
				continue
			}
			a.record(m.ItemName, engine.ContainerUpdateOutcome{Status: engine.UpdateSkipped, Reason: reason})
			continue
		}
		if reason := a.stopping(ctx); reason != "" {
			a.record(m.ItemName, engine.ContainerUpdateOutcome{Status: engine.UpdateSkipped, Reason: reason})
			continue
		}
		state, err := a.r.db.GetContainerUpdateState(m.ItemName)
		if err != nil {
			log.Printf("runner: auto-update: %v", err)
		}
		row := &journalRow{}
		target := a.target(m, settings, row)
		target.FailedDigest, target.RetainedImageID = state.FailedDigest, state.RetainedImageID
		p, out := a.updater.Prepare(ctx, target)
		if p == nil {
			out = a.r.notePrepared(m.ItemName, state, out)
			if out.LeftRenamed && a.r.hasOpenRepair(m.ItemName) {
				out.Reason = fmt.Sprintf("an interrupted update left it renamed; Vault has not finished repairing it and tries again before each Backup Run (%s)", out.Reason)
			}
			a.record(m.ItemName, out)
			continue
		}
		pending = append(pending, updateCandidate{item: m, pending: p, journal: row})
	}
	if len(pending) == 0 {
		return
	}
	if u.Group != "" {
		var ok bool
		if pending, ok = a.holdGroup(ctx, u, pending); !ok {
			return
		}
	}
	a.update(ctx, u.Group, pending)
}

// target builds the engine target of one member, journalling into row.
func (a *autoUpdateRun) target(m db.JobItem, settings map[string]any, row *journalRow) engine.ContainerUpdateTarget {
	return engine.ContainerUpdateTarget{
		ID: a.in.containerID(m), Name: m.ItemName,
		StopTimeoutSeconds: effectiveStopTimeout(a.in.job, settings),
		HealthObserve:      time.Duration(a.in.job.EffectiveAutoUpdateObserve()) * time.Second,
		Journal:            a.r.journalInto(a.in.jobID, a.in.runID, row),
	}
}

// holdGroup adds every other running member of the group (Keep running
// excepted) as a hold, so the whole group is down while a member is
// replaced, and returns the candidates in start order. When a member's state
// cannot be checked it might be running, so the group's update is abandoned
// (every candidate is closed as skipped) and ok is false.
func (a *autoUpdateRun) holdGroup(ctx context.Context, u containerUnit, pending []updateCandidate) (cands []updateCandidate, ok bool) {
	byItem := map[string]updateCandidate{}
	for _, c := range pending {
		byItem[c.item.ItemName] = c
	}
	var all []updateCandidate
	for _, m := range u.Members {
		if c, ok := byItem[m.ItemName]; ok {
			all = append(all, c)
			continue
		}
		settings, _ := m.ParsedSettings()
		if db.KeepRunning(settings) {
			continue
		}
		row := &journalRow{}
		p, err := a.updater.Hold(ctx, a.target(m, settings, row))
		if err != nil {
			a.r.runLog(a.in.runID, runLogLevelWarn, fmt.Sprintf("Auto-update: cannot check %s in Container Group %q: %v", m.ItemName, u.Group, err),
				map[string]any{"item_name": m.ItemName, "container_group": u.Group})
			why := fmt.Sprintf("%s in Container Group %q could not be checked, so the group was not updated this run", m.ItemName, u.Group)
			for _, c := range all {
				if c.hold {
					a.close(c, c.pending.Abandon(context.WithoutCancel(ctx), why))
				}
			}
			for _, c := range pending {
				a.close(c, c.pending.Abandon(context.WithoutCancel(ctx), why))
			}
			return nil, false
		}
		if p != nil {
			all = append(all, updateCandidate{item: m, pending: p, hold: true, journal: row})
		}
	}
	return all, true
}

// update stops the candidates in reverse start order, then replaces the
// updates (and starts the holds) in start order with the autostart waits.
// When one cannot be stopped none is updated and the ones stopped are
// started again. After a rollback, a cancellation or the daemon shutting
// down, the rest are started again on their current image. Anything left
// open (a panic) is abandoned.
func (a *autoUpdateRun) update(ctx context.Context, group string, cands []updateCandidate) {
	finished := map[string]bool{}
	finish := func(c updateCandidate, out engine.ContainerUpdateOutcome) {
		finished[c.item.ItemName] = true
		a.close(c, out)
	}
	defer func() {
		for _, c := range cands {
			if !finished[c.item.ItemName] {
				finish(c, c.pending.Abandon(context.WithoutCancel(ctx), "the update was interrupted"))
			}
		}
	}()
	if group != "" {
		names := make([]string, len(cands))
		for i, c := range cands {
			names[i] = c.item.ItemName
		}
		a.r.runLog(a.in.runID, runLogLevelInfo,
			fmt.Sprintf("Auto-update: stopping Container Group %q for its update: %s", group, strings.Join(names, ", ")),
			map[string]any{"container_group": group, "members": names})
	}

	stopFailed := ""
	for i := len(cands) - 1; i >= 0; i-- {
		c := cands[i]
		reason := a.stopping(ctx)
		if reason == "" {
			if err := c.pending.Stop(ctx, a.abort); err != nil {
				finish(c, c.pending.Failed(err))
				stopFailed = fmt.Sprintf("%s could not be stopped", c.item.ItemName)
			}
		} else {
			stopFailed = reason
		}
		if stopFailed != "" {
			break
		}
	}
	if stopFailed != "" {
		for _, c := range cands {
			if !finished[c.item.ItemName] {
				why := stopFailed
				if group != "" {
					why = fmt.Sprintf("%s (Container Group %q)", stopFailed, group)
				}
				finish(c, c.pending.Abandon(context.WithoutCancel(ctx), why))
			}
		}
		return
	}

	halt := ""
	for i, c := range cands {
		if halt == "" {
			halt = a.stopping(ctx)
		}
		var out engine.ContainerUpdateOutcome
		switch {
		case c.hold:
			out = c.pending.Replace(a.abort)
		case halt != "":
			out = c.pending.Abandon(context.WithoutCancel(ctx), halt)
		default:
			out = c.pending.Replace(a.abort)
			if group != "" && (out.Status == engine.UpdateRolledBack || out.Status == engine.UpdateFailed) {
				halt = fmt.Sprintf("%s in Container Group %q was not updated, so the rest of the group keeps its current image this run", c.item.ItemName, group)
			}
		}
		finish(c, out)
		wait := a.in.plan.PostStartWait(c.item.ItemName)
		if i == len(cands)-1 || wait <= 0 || out.ContainerDown || a.stopping(ctx) != "" {
			continue
		}
		wait = min(wait, unraid.MaxAutostartWaitSeconds)
		a.r.runLog(a.in.runID, runLogLevelInfo,
			fmt.Sprintf("Waiting %ds after starting %s (Unraid autostart delay)", wait, c.item.ItemName),
			map[string]any{"item_name": c.item.ItemName, "post_start_wait_seconds": wait})
		_ = unraid.SleepPostStart(a.abort, wait, a.r.sleep)
	}
}

// close records a candidate's outcome and settles its journal row and
// remembered state.
func (a *autoUpdateRun) close(c updateCandidate, out engine.ContainerUpdateOutcome) {
	name := c.item.ItemName
	if c.hold {
		if out.ContainerDown {
			out.Status = engine.UpdateFailed
			out.Error = "stopped while its Container Group was updated and could not be started again: " + out.Error
			a.record(name, out)
		}
	} else {
		a.record(name, out)
		a.r.rememberOutcome(name, out)
	}
	if out.Status == engine.UpdateFailed || out.ContainerDown {
		a.open = append(a.open, c.journal)
		return
	}
	a.r.closeJournal(c.journal)
}

// repairOpen reconciles, once, each update that did not end cleanly, so a
// container left renamed or stopped is put back now rather than at the next
// start. A repair that cannot finish keeps its row for the next try.
func (a *autoUpdateRun) repairOpen(ctx context.Context) {
	for _, row := range a.open {
		row.mu.Lock()
		id, entry := row.id, row.entry
		row.mu.Unlock()
		if id == 0 {
			continue
		}
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reconcileTimeout)
		res := a.updater.Reconcile(rctx, entry)
		cancel()
		a.r.settleRepair(a.in.job.Name, a.in.jobID, a.in.runID, db.ContainerUpdateJournal{ID: id}, entry, res, false)
	}
}

// skipReason says why the runner itself will not update a container, or "".
func (in autoUpdatePhase) skipReason(m db.JobItem, settings map[string]any, res map[string]any) string {
	if m.IsCoordinateOnly() {
		return "Coordinate stop/start only (not backed up)"
	}
	if res == nil || res["status"] != "ok" {
		return "its backup did not succeed in this run"
	}
	if files, _ := res["skipped_files"].([]string); len(files) > 0 {
		return "its backup skipped files, so this run's Restore Point does not hold all its data"
	}
	if dump, _ := res["database_dump"].(map[string]any); dump != nil && dump["error"] != nil && dump["error"] != "" {
		return "its Database Dump failed, so this run's Restore Point does not hold a clean copy of its data"
	}
	if db.KeepRunning(settings) {
		return "Keep running is on, so Vault never stops it"
	}
	if !in.restarted[m.ItemName] {
		return "Vault did not stop and restart it in this run (not running, or unchanged since the last backup)"
	}
	return ""
}

func (in autoUpdatePhase) containerID(m db.JobItem) string {
	if id := in.resolvedIDs[m.ItemName]; id != "" {
		return id
	}
	if m.ItemID != "" {
		return m.ItemID
	}
	return m.ItemName
}

// notePrepared adjusts a prepare-time outcome with what Vault remembers: a
// private image is reported at warning level once a day.
func (r *Runner) notePrepared(name string, state db.ContainerUpdateState, out engine.ContainerUpdateOutcome) engine.ContainerUpdateOutcome {
	if !out.Private {
		return out
	}
	now := autoUpdateNow()
	if !state.PrivateWarnedAt.IsZero() && now.Sub(state.PrivateWarnedAt) < privateWarnInterval {
		out.Warning = false
		out.Reason += " (reported once a day)"
		return out
	}
	state.ContainerName, state.PrivateWarnedAt = name, now
	if err := r.db.SaveContainerUpdateState(state); err != nil {
		log.Printf("runner: auto-update: %v", err)
	}
	return out
}

// rememberOutcome keeps a rolled-back digest (not tried again until the
// registry offers another) and the image an update replaced (kept until the
// next update, so this run's Restore Point restores without the registry). An
// update cut short by a shutdown is tried again.
func (r *Runner) rememberOutcome(name string, out engine.ContainerUpdateOutcome) {
	var save bool
	state, err := r.db.GetContainerUpdateState(name)
	if err != nil {
		log.Printf("runner: auto-update: %v", err)
		return
	}
	switch out.Status {
	case engine.UpdateUpdated:
		state.FailedDigest, state.FailedError, state.FailedAt = "", "", time.Time{}
		state.RetainedImageID = out.RetainedImageID
		save = true
	case engine.UpdateRolledBack:
		if out.RemoteDigest != "" && !out.Interrupted {
			state.FailedDigest, state.FailedError, state.FailedAt = out.RemoteDigest, out.Error, autoUpdateNow()
			save = true
		}
	}
	if !save {
		return
	}
	state.ContainerName = name
	if err := r.db.SaveContainerUpdateState(state); err != nil {
		log.Printf("runner: auto-update: %v", err)
	}
}

// journalInto returns the engine's journal hook for one container: each
// entry is written to its row before the step it names.
func (r *Runner) journalInto(jobID, runID int64, row *journalRow) func(engine.UpdateJournalEntry) error {
	return func(e engine.UpdateJournalEntry) error {
		row.mu.Lock()
		defer row.mu.Unlock()
		id, err := r.db.SaveContainerUpdateJournal(db.ContainerUpdateJournal{
			ID: row.id, JobID: jobID, RunID: runID, ContainerName: e.Name, OriginalID: e.OriginalID,
			RollbackName: e.RollbackName, NewID: e.NewID, ImageRef: e.ImageRef, OldImageID: e.OldImageID,
			NewImageID: e.NewImageID, OldDigest: e.OldDigest, NewDigest: e.NewDigest, Hold: e.Hold, Phase: e.Phase,
		})
		if err != nil {
			return err
		}
		row.id, row.entry = id, e
		// The row must survive a power loss before Vault stops anything or
		// creates the replacement (a repair removes only a replacement its
		// row says may exist), and a verified update must not look
		// unverified after one: in hybrid mode the working database is in
		// RAM, so save it to disk now (R2-2). Updates are rare, so these
		// writes are few.
		required := e.Phase == engine.JournalStopping || e.Phase == engine.JournalCreating
		if required || e.Phase == engine.JournalVerified {
			if err := r.persistJournal(); err != nil {
				if required {
					return fmt.Errorf("saving the update journal to disk: %w", err)
				}
				log.Printf("runner: auto-update: saving the journal of %s to disk: %v", e.Name, err)
			}
		}
		return nil
	}
}

// journalPersistTimeout bounds one write-through of the journal.
const journalPersistTimeout = 30 * time.Second

// persistJournal saves the working database to disk in hybrid mode (a
// no-op otherwise: the database is on disk already).
func (r *Runner) persistJournal() error {
	sm := r.snapshotManager.Load()
	if sm == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), journalPersistTimeout)
	defer cancel()
	return sm.SaveSnapshotContext(ctx)
}

// hasOpenRepair reports whether a journal row for name is waiting for a
// repair.
func (r *Runner) hasOpenRepair(name string) bool {
	rows, err := r.db.ListContainerUpdateJournal()
	if err != nil {
		return false
	}
	for _, row := range rows {
		if row.ContainerName == name {
			return true
		}
	}
	return false
}

func (r *Runner) closeJournal(row *journalRow) {
	row.mu.Lock()
	id := row.id
	row.mu.Unlock()
	if id == 0 {
		return
	}
	r.deleteJournal(id)
}

// deleteJournal closes a journal row and saves that to disk in hybrid mode,
// so a stale row cannot come back after a power loss.
func (r *Runner) deleteJournal(id int64) {
	if err := r.db.DeleteContainerUpdateJournal(id); err != nil {
		log.Printf("runner: auto-update: %v", err)
		return
	}
	if err := r.persistJournal(); err != nil {
		log.Printf("runner: auto-update: saving the journal to disk: %v", err)
	}
}

// staleJournalAge is how old a journal row may be before its repair stops
// starting containers: the operator may have stopped them on purpose since
// (R2-5). Names are still put back.
const staleJournalAge = 6 * time.Hour

// maxRepairAttempts bounds the repairs Docker refuses before Vault stops
// and asks the operator (R2-3). Attempts where Docker did not answer at all
// do not count.
const maxRepairAttempts = 5

// reconcileTimeout bounds the repair of interrupted updates at daemon start
// and before a Backup Run.
const reconcileTimeout = 2 * time.Minute

// ReconcileContainerUpdates repairs containers left by auto-updates the
// daemon did not finish (#801): it puts each original container back under
// its name and starts it, removes an unverified replacement, starts Container
// Group members Vault held down, and finishes a verified update. It runs at
// daemon start, before the scheduler, and before each Backup Run with
// containers, bounded by reconcileTimeout in all. It only touches containers
// the update created; a repair Docker cannot do now is tried again next
// time (at most maxRepairAttempts refusals), and a row older than
// staleJournalAge starts nothing.
func (r *Runner) ReconcileContainerUpdates(ctx context.Context) {
	r.reconcileContainerUpdates(ctx, 0)
}

func (r *Runner) reconcileContainerUpdates(ctx context.Context, runID int64) {
	rows, err := r.db.ListContainerUpdateJournal()
	if err != nil {
		log.Printf("runner: auto-update journal: %v", err)
		return
	}
	if len(rows) == 0 {
		return
	}
	updater, err := r.newContainerUpdater()
	if err != nil {
		msg := fmt.Sprintf("Cannot repair %d interrupted container auto-update(s) yet: cannot connect to Docker: %v", len(rows), err)
		log.Printf("runner: %s", msg)
		r.runLog(runID, runLogLevelWarn, msg, nil)
		return
	}
	defer func() { _ = updater.Close() }()
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reconcileTimeout)
	defer cancel()
	for _, row := range rows {
		entry := engine.UpdateJournalEntry{Phase: row.Phase, Name: row.ContainerName, OriginalID: row.OriginalID,
			RollbackName: row.RollbackName, NewID: row.NewID, ImageRef: row.ImageRef, OldImageID: row.OldImageID,
			NewImageID: row.NewImageID, OldDigest: row.OldDigest, NewDigest: row.NewDigest, Hold: row.Hold,
			LeaveStopped: !row.UpdatedAt.IsZero() && autoUpdateNow().Sub(row.UpdatedAt) > staleJournalAge}
		res := updater.Reconcile(rctx, entry)
		jobName := ""
		if job, err := r.db.GetJob(row.JobID); err == nil {
			jobName = job.Name
		}
		r.settleRepair(jobName, row.JobID, runID, row, entry, res, true)
	}
}

// settleRepair logs a repair and closes its row unless it should be tried
// again. A repair Docker could not do is kept for the next try, at most
// maxRepairAttempts times when Docker answered; then, or when the repair
// stopped short (Attention), the operator is told and the row closed:
// Vault cannot finish it by itself.
func (r *Runner) settleRepair(jobName string, jobID, runID int64, row db.ContainerUpdateJournal, e engine.UpdateJournalEntry, res engine.ReconcileResult, interrupted bool) {
	what := "a failed auto-update"
	if interrupted {
		what = "an interrupted auto-update"
	}
	jobID = cmp.Or(jobID, row.JobID)
	details := map[string]any{"job_id": jobID, "container": e.Name, "phase": e.Phase, "actions": res.Actions}
	if res.Err != nil {
		attempts := 0
		if !res.Unreachable {
			n, err := r.db.NoteContainerUpdateRepairFailure(row.ID)
			if err != nil {
				log.Printf("runner: auto-update: %v", err)
			}
			attempts = n
		}
		if attempts < maxRepairAttempts {
			msg := fmt.Sprintf("Could not finish repairing %s of %s yet: %v; Vault tries again before the next Backup Run", what, e.Name, res.Err)
			log.Printf("runner: %s", msg)
			r.runLog(runID, runLogLevelWarn, msg, map[string]any{"item_name": e.Name})
			r.logActivity("warn", "backup", msg, terminalDetails(details))
			return
		}
		res.Attention = fmt.Sprintf("Docker refused the repair %d times (last: %v); Vault has stopped trying", attempts, res.Err)
		if e.RollbackName != "" && !e.Hold {
			res.Attention += fmt.Sprintf(". If %s exists, rename it back to %s and start it", e.RollbackName, e.Name)
		}
	}
	switch {
	case res.Attention != "":
		r.reportRepairAttention(jobName, jobID, runID, e.Name, fmt.Sprintf("repairing %s: %s", what, res.Attention), res.Actions)
	case res.Down:
		r.reportContainerDownFor(jobName, jobID, runID, e.Name, fmt.Sprintf("repairing %s", what))
	case len(res.Actions) > 0:
		msg := fmt.Sprintf("Repaired %s of %s: %s", what, e.Name, strings.Join(res.Actions, "; "))
		log.Printf("runner: %s", msg)
		r.runLog(runID, runLogLevelInfo, msg, map[string]any{"item_name": e.Name})
		r.logActivity("info", "backup", msg, terminalDetails(details))
	}
	r.deleteJournal(row.ID)
}

// reportRepairAttention raises a repair Vault stopped short of: a run-log
// error, an Activity Log error and container.update_failed on the Job's
// Notification Channels.
func (r *Runner) reportRepairAttention(jobName string, jobID, runID int64, name, detail string, actions []string) {
	msg := fmt.Sprintf("Auto-update repair of %s NEEDS ATTENTION: %s", name, detail)
	if len(actions) > 0 {
		msg += " (done: " + strings.Join(actions, "; ") + ")"
	}
	log.Printf("runner: %s", msg)
	r.runLog(runID, runLogLevelError, msg, map[string]any{"item_name": name, "error": detail})
	details, _ := json.Marshal(map[string]any{"job_id": jobID, "run_id": runID, "container": name, "error": detail, "actions": actions})
	r.logActivity("error", "backup", msg, string(details))
	if r.notifier != nil {
		r.notifier.Dispatch(notify.ContainerUpdateAttentionMessage(jobName, name, detail), notify.Route{JobID: jobID})
	}
}

// reportContainerDown raises a container the update phase left not running:
// a run-log error, an Activity Log error and container.update_failed on the
// Job's Notification Channels.
func (r *Runner) reportContainerDown(job db.Job, runID int64, name, detail string) {
	r.reportContainerDownFor(job.Name, job.ID, runID, name, detail)
}

func (r *Runner) reportContainerDownFor(jobName string, jobID, runID int64, name, detail string) {
	msg := fmt.Sprintf("Auto-update left %s NOT RUNNING: %s", name, detail)
	r.runLog(runID, runLogLevelError, msg, map[string]any{"item_name": name, "error": detail})
	details, _ := json.Marshal(map[string]any{"job_id": jobID, "run_id": runID, "container": name, "error": detail})
	r.logActivity("error", "backup", msg, string(details))
	if r.notifier != nil {
		r.notifier.Dispatch(notify.ContainerUpdateFailedMessage(jobName, name, detail), notify.Route{JobID: jobID})
	}
}

// updateEntry is the "auto_update" field of an item result.
func updateEntry(out engine.ContainerUpdateOutcome) map[string]any {
	e := map[string]any{"status": out.Status}
	if out.Reason != "" {
		e["reason"] = out.Reason
	}
	if out.Error != "" {
		e["error"] = out.Error
	}
	if out.OldDigest != "" {
		e["old_digest"] = out.OldDigest
	}
	if out.NewDigest != "" {
		e["new_digest"] = out.NewDigest
	}
	if out.RetainedImageID != "" {
		e["retained_image"] = engine.ShortID(strings.TrimPrefix(out.RetainedImageID, "sha256:"))
	}
	if out.ContainerDown {
		e["container_down"] = true
	}
	return e
}

func (r *Runner) logUpdateOutcome(runID int64, name string, out engine.ContainerUpdateOutcome) {
	fields := map[string]any{"item_name": name, "auto_update": out.Status}
	level, msg := runLogLevelInfo, ""
	switch out.Status {
	case engine.UpdateUpdated:
		msg = fmt.Sprintf("Updated %s: %s → %s (the previous image is kept until its next update)", name, out.OldDigest, out.NewDigest)
	case engine.UpdateUpToDate:
		msg = fmt.Sprintf("Auto-update: %s is up to date", name)
	case engine.UpdateRolledBack:
		level = runLogLevelWarn
		msg = fmt.Sprintf("Auto-update ROLLED BACK for %s: the new image failed (%s); %s runs its previous image again. "+
			"Rollback restores the image, not the appdata: if the new version changed its data, restore it from this run's Restore Point. "+
			"Vault will not try %s again", name, out.Error, name, out.NewDigest)
		fields["error"] = out.Error
	case engine.UpdateFailed:
		level = runLogLevelWarn
		if out.ContainerDown {
			level = runLogLevelError
		}
		msg = fmt.Sprintf("Auto-update failed for %s: %s", name, out.Error)
		fields["error"] = out.Error
	default:
		if out.Warning {
			level = runLogLevelWarn
		}
		msg = fmt.Sprintf("Auto-update skipped %s: %s", name, out.Reason)
		fields["reason"] = out.Reason
	}
	r.runLog(runID, level, msg, fields)
}

// drainContext is cancelled when the daemon starts shutting down.
func (r *Runner) drainContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	if r.drainStarted == nil {
		return ctx, cancel
	}
	go func() {
		select {
		case <-r.drainStarted:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// healthWaitBound bounds how long the update phase waits for the
// background health checks of the containers it may replace (each check is
// itself bounded at 60 s). A var so tests can shorten it.
var healthWaitBound = 90 * time.Second

// runHealthChecks counts each run's background post-backup health checks.
// A WaitGroup per run is never reused, so a wait that timed out cannot race
// a later run's Add.
type runHealthChecks struct {
	mu   sync.Mutex
	runs map[int64]*sync.WaitGroup
}

// healthGroup returns runID's health-check WaitGroup.
func (r *Runner) healthGroup(runID int64) *sync.WaitGroup {
	r.healthChecks.mu.Lock()
	defer r.healthChecks.mu.Unlock()
	if r.healthChecks.runs == nil {
		r.healthChecks.runs = map[int64]*sync.WaitGroup{}
	}
	wg := r.healthChecks.runs[runID]
	if wg == nil {
		wg = &sync.WaitGroup{}
		r.healthChecks.runs[runID] = wg
	}
	return wg
}

// forgetHealthGroup drops runID's WaitGroup once the run is over.
func (r *Runner) forgetHealthGroup(runID int64) {
	r.healthChecks.mu.Lock()
	defer r.healthChecks.mu.Unlock()
	delete(r.healthChecks.runs, runID)
}

// waitForHealthChecks lets the run's background post-backup health checks
// finish before a container is replaced under them, so a check does not
// report a container the update removed as failed.
func (r *Runner) waitForHealthChecks(runID int64) {
	wg := r.healthGroup(runID)
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-r.drainStarted: // nil (never ready) for a Runner built without New
	case <-time.After(healthWaitBound):
		r.runLog(runID, runLogLevelWarn, "Auto-update: post-backup health checks still running; continuing", nil)
	}
}
