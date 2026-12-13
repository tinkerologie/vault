package runner

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/unraid"
)

// Post-backup container auto-update (#801). After every container of the
// run has been backed up and restarted, and the Restore Point recorded, the
// containers opted in are pulled and, when the pull brings a newer image,
// replaced (engine.PendingContainerUpdate). The phase only touches a
// container that:
//
//   - was backed up successfully in this run, so the Restore Point just
//     written is a rollback target for its data;
//   - Vault itself stopped and started again in this run (never one that was
//     not running, Keep running, or left running as unchanged);
//   - is not Coordinate stop/start only.
//
// Members of one Container Group that need an update stop together in
// reverse start order and are replaced in start order with the autostart
// waits. Update problems are warnings: they never change the run's status.

// containerUpdater is the engine's auto-update; a seam for tests.
type containerUpdater interface {
	PrepareContainerUpdate(ctx context.Context, t engine.ContainerUpdateTarget) (pendingContainerUpdate, engine.ContainerUpdateOutcome)
	Close() error
}

// pendingContainerUpdate is a container whose tag names a newer image.
type pendingContainerUpdate interface {
	Stop(ctx context.Context) error
	Replace(ctx context.Context) engine.ContainerUpdateOutcome
	Abandon(ctx context.Context, reason string) engine.ContainerUpdateOutcome
	Failed(err error) engine.ContainerUpdateOutcome
}

type engineUpdater struct{ h *engine.ContainerHandler }

func (u engineUpdater) PrepareContainerUpdate(ctx context.Context, t engine.ContainerUpdateTarget) (pendingContainerUpdate, engine.ContainerUpdateOutcome) {
	p, out := u.h.PrepareContainerUpdate(ctx, t)
	if p == nil {
		return nil, out
	}
	return p, out
}

func (u engineUpdater) Close() error { return u.h.Close() }

func (r *Runner) newContainerUpdater() (containerUpdater, error) {
	if r.containerUpdate != nil {
		return r.containerUpdate()
	}
	h, err := engine.NewContainerHandler()
	if err != nil {
		return nil, err
	}
	return engineUpdater{h}, nil
}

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

// updateCandidate is a container the phase may update.
type updateCandidate struct {
	item    db.JobItem
	pending pendingContainerUpdate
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

	changed := false
	record := func(name string, out engine.ContainerUpdateOutcome) {
		r.logUpdateOutcome(in.runID, name, out)
		if res := byName[name]; res != nil {
			res["auto_update"] = updateEntry(out)
			changed = true
		}
	}

	updater, err := r.newContainerUpdater()
	if err != nil {
		for _, u := range units {
			for _, m := range u.Members {
				if s, _ := m.ParsedSettings(); effectiveAutoUpdate(in.job, s) && !m.IsCoordinateOnly() {
					record(m.ItemName, engine.ContainerUpdateOutcome{Status: engine.UpdateSkipped, Warning: true,
						Reason: fmt.Sprintf("cannot connect to Docker: %v", err)})
				}
			}
		}
		return changed
	}
	defer func() { _ = updater.Close() }()

	for _, u := range units {
		var pending []updateCandidate
		for _, m := range u.Members {
			settings, _ := m.ParsedSettings()
			if !effectiveAutoUpdate(in.job, settings) {
				continue
			}
			if reason := in.skipReason(m, settings, byName[m.ItemName]); reason != "" {
				if m.IsCoordinateOnly() {
					r.runLog(in.runID, runLogLevelInfo, fmt.Sprintf("Not updating %s: %s", m.ItemName, reason),
						map[string]any{"item_name": m.ItemName})
					continue
				}
				record(m.ItemName, engine.ContainerUpdateOutcome{Status: engine.UpdateSkipped, Reason: reason})
				continue
			}
			if ctx.Err() != nil {
				record(m.ItemName, engine.ContainerUpdateOutcome{Status: engine.UpdateSkipped, Reason: "the Backup Run was cancelled"})
				continue
			}
			target := engine.ContainerUpdateTarget{ID: in.containerID(m), Name: m.ItemName,
				StopTimeoutSeconds: effectiveStopTimeout(in.job, settings)}
			p, out := updater.PrepareContainerUpdate(ctx, target)
			if p == nil {
				record(m.ItemName, out)
				continue
			}
			pending = append(pending, updateCandidate{item: m, pending: p})
		}
		for name, out := range r.updateUnit(ctx, in, u.Group, pending) {
			record(name, out)
		}
	}
	return changed
}

// updateUnit stops a unit's pending updates in reverse start order, then
// replaces them in start order with the autostart waits between them. When
// one cannot be stopped none of the unit is updated and the ones already
// stopped are started again. Any update left open (a panic) is abandoned,
// which restarts the original container.
func (r *Runner) updateUnit(ctx context.Context, in autoUpdatePhase, group string, pending []updateCandidate) (outcomes map[string]engine.ContainerUpdateOutcome) {
	outcomes = map[string]engine.ContainerUpdateOutcome{}
	if len(pending) == 0 {
		return outcomes
	}
	defer func() {
		for _, c := range pending {
			if _, done := outcomes[c.item.ItemName]; !done {
				outcomes[c.item.ItemName] = c.pending.Abandon(ctx, "the update was interrupted")
			}
		}
	}()
	if group != "" && len(pending) > 1 {
		names := make([]string, len(pending))
		for i, c := range pending {
			names[i] = c.item.ItemName
		}
		r.runLog(in.runID, runLogLevelInfo,
			fmt.Sprintf("Auto-update: updating Container Group %q together: %s", group, strings.Join(names, ", ")),
			map[string]any{"container_group": group, "members": names})
	}

	var stopFailed string
	for i := len(pending) - 1; i >= 0; i-- {
		c := pending[i]
		if err := c.pending.Stop(ctx); err != nil {
			outcomes[c.item.ItemName] = c.pending.Failed(err)
			stopFailed = c.item.ItemName
			break
		}
	}
	if stopFailed != "" {
		for _, c := range pending {
			if _, done := outcomes[c.item.ItemName]; !done {
				outcomes[c.item.ItemName] = c.pending.Abandon(ctx,
					fmt.Sprintf("%s in Container Group %q could not be stopped for its update", stopFailed, group))
			}
		}
		return outcomes
	}

	for i, c := range pending {
		out := c.pending.Replace(ctx)
		outcomes[c.item.ItemName] = out
		wait := in.plan.PostStartWait(c.item.ItemName)
		if i == len(pending)-1 || wait <= 0 || ctx.Err() != nil ||
			(out.Status != engine.UpdateUpdated && out.Status != engine.UpdateRolledBack) {
			continue
		}
		wait = min(wait, unraid.MaxAutostartWaitSeconds)
		r.runLog(in.runID, runLogLevelInfo,
			fmt.Sprintf("Waiting %ds after starting %s (Unraid autostart delay)", wait, c.item.ItemName),
			map[string]any{"item_name": c.item.ItemName, "post_start_wait_seconds": wait})
		_ = unraid.SleepPostStart(ctx, wait, r.sleep)
	}
	return outcomes
}

// skipReason says why the runner itself will not update a container, or "".
func (in autoUpdatePhase) skipReason(m db.JobItem, settings map[string]any, res map[string]any) string {
	if m.IsCoordinateOnly() {
		return "Coordinate stop/start only (not backed up)"
	}
	if res == nil || res["status"] != "ok" {
		return "its backup did not succeed in this run"
	}
	if keep, _ := settings["no_stop"].(bool); keep {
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
	if out.ImageRemoved {
		e["old_image_removed"] = true
	}
	return e
}

func (r *Runner) logUpdateOutcome(runID int64, name string, out engine.ContainerUpdateOutcome) {
	fields := map[string]any{"item_name": name, "auto_update": out.Status}
	level, msg := runLogLevelInfo, ""
	switch out.Status {
	case engine.UpdateUpdated:
		msg = fmt.Sprintf("Updated %s: %s → %s", name, out.OldDigest, out.NewDigest)
	case engine.UpdateUpToDate:
		msg = fmt.Sprintf("Auto-update: %s is up to date", name)
	case engine.UpdateRolledBack:
		level = runLogLevelWarn
		msg = fmt.Sprintf("Auto-update ROLLED BACK for %s: the new image failed (%s); %s runs its previous image again", name, out.Error, name)
		fields["error"] = out.Error
	case engine.UpdateFailed:
		level = runLogLevelWarn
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

// healthWaitBound bounds how long the update phase waits for the
// background health checks of the containers it may replace (each check is
// itself bounded at 60 s). A var so tests can shorten it.
var healthWaitBound = 90 * time.Second

// waitForHealthChecks lets the run's background post-backup health checks
// finish before a container is replaced under them, so a check does not
// report a container the update removed as failed.
func (r *Runner) waitForHealthChecks(runID int64) {
	done := make(chan struct{})
	go func() {
		r.healthChecks.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(healthWaitBound):
		r.runLog(runID, runLogLevelWarn, "Auto-update: post-backup health checks still running; continuing", nil)
	}
}
