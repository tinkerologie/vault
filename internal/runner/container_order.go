package runner

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/unraid"
)

// Container orchestration helpers (#798). The ordering, post-start wait and
// stop-timeout rules live here so stop_all, Container Groups (#800),
// Snapshot-and-Resume (#799) and post-backup auto-update (#801) share one
// implementation instead of each re-deriving Unraid's semantics.

// containerController is the Docker surface batch stop/start needs. The
// engine's *ContainerHandler satisfies it; tests supply a fake.
type containerController interface {
	StopContainersInOrder(ctx context.Context, targets []engine.ContainerStopTarget) engine.BatchStopResult
	StartContainer(ctx context.Context, id string) error
	// Close releases the Docker client.
	Close() error
}

// containerOrderPlan is the resolved container order for one Backup Run.
type containerOrderPlan struct {
	// Source is the order actually used: db.ContainerOrderUnraid or
	// db.ContainerOrderCustom.
	Source string
	// FallbackReason is set when the Job asked for the Unraid order but the
	// run fell back to custom.
	FallbackReason string
	// Start lists the Job's container items in start order.
	Start []db.JobItem
	// Waits maps a container name to its Unraid post-start wait in seconds
	// (already capped). Nil when the Job does not respect autostart delays
	// or the autostart list could not be read.
	Waits map[string]int
	// AutostartReason is set when the Job respects autostart delays but the
	// autostart list could not be read, so no waits apply this run.
	AutostartReason string
}

// StopOrder returns the container items in stop order: the reverse of the
// start order, as Unraid's Docker Manager stops (SORT_DESC).
func (p containerOrderPlan) StopOrder() []db.JobItem {
	out := slices.Clone(p.Start)
	slices.Reverse(out)
	return out
}

// PostStartWait returns the seconds to wait after starting name, or 0.
// Callers skip the wait after the final container they start in a batch.
func (p containerOrderPlan) PostStartWait(name string) int {
	return p.Waits[name]
}

func (r *Runner) userPrefsPath() string {
	if r.dockerUserPrefsPath != "" {
		return r.dockerUserPrefsPath
	}
	return unraid.UserPrefsPath
}

func (r *Runner) autostartPath() string {
	if r.dockerAutostartPath != "" {
		return r.dockerAutostartPath
	}
	return unraid.AutostartPath
}

// resolveContainerOrder works out the start order of job's container items.
// The Unraid order (Docker-tab index ascending, unlisted containers after
// them alphabetically) applies when the Job asks for it and userprefs.cfg is
// readable; otherwise the custom order (sort_order) applies. Waits are loaded
// from unraid-autostart only when the Job respects autostart delays.
func (r *Runner) resolveContainerOrder(job db.Job, items []db.JobItem) containerOrderPlan {
	var containers []db.JobItem
	for _, it := range items {
		if it.ItemType == "container" {
			containers = append(containers, it)
		}
	}
	slices.SortStableFunc(containers, func(a, b db.JobItem) int { return a.SortOrder - b.SortOrder })
	plan := containerOrderPlan{Source: db.ContainerOrderCustom, Start: containers}

	if job.ContainerOrder == db.ContainerOrderUnraid {
		prefs, ok, err := unraid.LoadUserPrefs(r.userPrefsPath())
		switch {
		case err != nil:
			plan.FallbackReason = "the Unraid Docker-tab order could not be read: " + err.Error()
		case !ok:
			plan.FallbackReason = "no Unraid Docker-tab order found (userprefs.cfg is absent)"
		default:
			plan.Source = db.ContainerOrderUnraid
			// Sort the items themselves (not names) so two items sharing a
			// name both survive, in sort_order, at that name's position.
			ordered := slices.Clone(containers)
			slices.SortStableFunc(ordered, func(a, b db.JobItem) int {
				return unraid.CompareDockerOrder(a.ItemName, b.ItemName, prefs)
			})
			plan.Start = ordered
		}
	}

	if job.AutostartDelaysEnabled() {
		waits, err := unraid.LoadAutostart(r.autostartPath())
		if err != nil {
			plan.AutostartReason = "the Unraid autostart list could not be read: " + err.Error()
		} else {
			plan.Waits = waits
		}
	}
	return plan
}

// applyContainerOrder rewrites the container slots of items so containers
// appear in start order, leaving every other item where it was.
func applyContainerOrder(items, start []db.JobItem) []db.JobItem {
	out := slices.Clone(items)
	next := 0
	for i := range out {
		if out[i].ItemType == "container" && next < len(start) {
			out[i] = start[next]
			next++
		}
	}
	return out
}

// logContainerOrder records the order source (and any fallback) in the run log.
func (r *Runner) logContainerOrder(runID int64, plan containerOrderPlan) {
	names := make([]string, len(plan.Start))
	for i, it := range plan.Start {
		names[i] = it.ItemName
	}
	msg := fmt.Sprintf("Container order: %s, start order: %s", plan.Source, strings.Join(names, ", "))
	level := runLogLevelInfo
	if plan.FallbackReason != "" {
		msg += " (Unraid order requested; " + plan.FallbackReason + ")"
		level = runLogLevelWarn
	}
	if plan.AutostartReason != "" {
		msg += "; autostart delays skipped (" + plan.AutostartReason + ")"
		level = runLogLevelWarn
	}
	r.runLog(runID, level, msg, map[string]any{
		"container_order":          plan.Source,
		"container_order_fallback": plan.FallbackReason,
		"autostart_delays":         plan.Waits != nil,
	})
}

// effectiveStopTimeout resolves a container's graceful stop timeout: its own
// stop_timeout_seconds, else the Job default, else 0 (Docker's default).
// Values are capped at engine.MaxStopTimeoutSeconds.
func effectiveStopTimeout(job db.Job, settings map[string]any) int {
	seconds := db.ItemStopTimeoutSeconds(settings)
	if seconds == 0 {
		seconds = job.DefaultStopTimeout()
	}
	return min(max(seconds, 0), engine.MaxStopTimeoutSeconds)
}

// dockerContainerHealth asks Docker. TestMain replaces it, because without Docker
// it polls until its timeout.
var dockerContainerHealth = engine.VerifyContainerHealthContext

// verifyContainerHealth checks a restarted container; tests replace it.
func (r *Runner) verifyContainerHealth(id, name string, timeout time.Duration) (*engine.HealthCheckResult, error) {
	return r.verifyContainerHealthContext(context.Background(), id, name, timeout)
}

// verifyContainerHealthContext is verifyContainerHealth that gives up, with
// ctx's error, once ctx is cancelled.
func (r *Runner) verifyContainerHealthContext(ctx context.Context, id, name string, timeout time.Duration) (*engine.HealthCheckResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.containerHealth != nil {
		return r.containerHealth(id, name, timeout)
	}
	return dockerContainerHealth(ctx, id, name, timeout)
}

func (r *Runner) newContainerBackupHandler() (engine.Handler, error) {
	if r.containerBackupHandler != nil {
		return r.containerBackupHandler()
	}
	return engine.NewContainerHandler()
}

func (r *Runner) containerCtl() (containerController, error) {
	if r.containerControl != nil {
		return r.containerControl()
	}
	return engine.NewContainerHandler()
}

// startContainersInOrder starts targets in the order given, applying the
// plan's post-start wait after each successful start except the last.
// Cancellation cuts the waits short but never skips a start: a container
// Vault stopped is always brought back. It returns the start errors keyed by
// container name.
func (r *Runner) startContainersInOrder(ctx context.Context, runID int64, ctl containerController, targets []engine.ContainerStopTarget, plan containerOrderPlan) map[string]error {
	errs := map[string]error{}
	for i, t := range targets {
		if err := ctl.StartContainer(ctx, t.ID); err != nil {
			errs[t.Name] = err
			continue
		}
		wait := plan.PostStartWait(t.Name)
		if i == len(targets)-1 || wait <= 0 || ctx.Err() != nil {
			continue
		}
		wait = min(wait, unraid.MaxAutostartWaitSeconds)
		r.runLog(runID, runLogLevelInfo,
			fmt.Sprintf("Waiting %ds after starting %s (Unraid autostart delay)", wait, t.Name),
			map[string]any{"item_name": t.Name, "post_start_wait_seconds": wait})
		if err := unraid.SleepPostStart(ctx, wait, r.sleep); err != nil {
			r.runLog(runID, runLogLevelWarn,
				fmt.Sprintf("Autostart delay after %s cut short: %v; starting the remaining containers without waiting", t.Name, err),
				map[string]any{"item_name": t.Name})
		}
	}
	return errs
}

// applyRestartFailures marks each item whose container could not be
// restarted as failed in results, so a container left down can never be
// reported as a clean Backup Run. It returns the names whose status changed
// from ok to failed; the caller moves those from done to failed counts.
func applyRestartFailures(results []map[string]any, failures map[string]error) []string {
	var flipped []string
	for _, res := range results {
		name, _ := res["name"].(string)
		err, ok := failures[name]
		if !ok {
			continue
		}
		restartErr := fmt.Errorf("restarting container after backup: %w", err)
		if prev, _ := res["error"].(string); prev != "" {
			restartErr = errors.Join(errors.New(prev), restartErr)
		}
		res["error"] = restartErr.Error()
		if res["status"] != "failed" {
			res["status"] = "failed"
			flipped = append(flipped, name)
		}
	}
	return flipped
}

// stopAllContainers stops every container item of a stop_all Backup Run in
// stop order (reverse start order), each with its effective stop timeout. It
// returns the containers it stopped, in stop order, and the per-name stop
// failures. A container whose stop failed but which went down anyway is in
// both. Items with no_stop are skipped. A Docker connection failure fails
// every container item.
func (r *Runner) stopAllContainers(ctx context.Context, runID int64, job db.Job, plan containerOrderPlan, resolvedIDs map[string]string) ([]engine.ContainerStopTarget, map[string]error) {
	failures := map[string]error{}
	stopOrder := plan.StopOrder()
	if len(stopOrder) == 0 {
		return nil, failures
	}
	targets := make([]engine.ContainerStopTarget, 0, len(stopOrder))
	for _, item := range stopOrder {
		settings, _ := item.ParsedSettings()
		// Keep running is authoritative in every mode: the container is
		// backed up live and is neither stopped nor restarted.
		if db.KeepRunning(settings) {
			continue
		}
		id := item.ItemID
		if resolved, ok := resolvedIDs[item.ItemName]; ok {
			id = resolved
		}
		targets = append(targets, engine.ContainerStopTarget{
			ID: id, Name: item.ItemName, TimeoutSeconds: effectiveStopTimeout(job, settings),
		})
	}
	if len(targets) == 0 {
		return nil, failures
	}
	// Which containers are running is known only once each is inspected,
	// so the count follows the stop, as in the run log.
	r.broadcast(map[string]any{
		"type":   "containers_stopping_all",
		"job_id": job.ID,
	})
	r.runLog(runID, runLogLevelInfo,
		fmt.Sprintf("Stopping the running containers among the %d in this Stop Unit (stop_all mode)", len(targets)), nil)
	ctl, err := r.containerCtl()
	if err != nil {
		for _, t := range targets {
			failures[t.Name] = fmt.Errorf("connecting to Docker to stop %s: %w", t.Name, err)
		}
		return nil, failures
	}
	defer closeContainerCtl(ctl)
	res := ctl.StopContainersInOrder(ctx, targets)
	maps.Copy(failures, res.Failed)
	r.broadcast(map[string]any{
		"type":   "containers_stopped_all",
		"job_id": job.ID,
		"count":  len(res.Stopped),
	})
	r.runLog(runID, runLogLevelInfo, stopAllStoppedMessage(targets, res, ctx.Err() != nil), nil)
	return res.Stopped, failures
}

// stopAllStoppedMessage says how many containers a stop_all stop took down,
// and how many it found not running. A container whose stop failed is
// reported on its own item. After a cancel the batch stops early, so the
// containers it never reached are not counted as not running.
func stopAllStoppedMessage(targets []engine.ContainerStopTarget, res engine.BatchStopResult, cancelled bool) string {
	msg := fmt.Sprintf("Stopped %d of %d container(s) in this Stop Unit (stop_all mode)", len(res.Stopped), len(targets))
	if cancelled {
		return msg
	}
	down := make(map[string]bool, len(res.Stopped))
	for _, t := range res.Stopped {
		down[t.Name] = true
	}
	notRunning := 0
	for _, t := range targets {
		if !down[t.Name] && res.Failed[t.Name] == nil {
			notRunning++
		}
	}
	switch notRunning {
	case 0:
		return msg
	case 1:
		return msg + "; 1 was not running"
	default:
		return fmt.Sprintf("%s; %d were not running", msg, notRunning)
	}
}

// startStoppedTargets restarts targets (given in stop order) in start order,
// applying post-start waits. Returns the start-order slice, per-name errors,
// and any Docker connection error.
func (r *Runner) startStoppedTargets(ctx context.Context, runID int64, stopOrder []engine.ContainerStopTarget, plan containerOrderPlan) ([]engine.ContainerStopTarget, map[string]error, error) {
	startOrder := slices.Clone(stopOrder)
	slices.Reverse(startOrder)
	ctl, err := r.containerCtl()
	if err != nil {
		failures := make(map[string]error, len(startOrder))
		for _, t := range startOrder {
			failures[t.Name] = fmt.Errorf("connecting to Docker: %w", err)
		}
		return startOrder, failures, err
	}
	defer closeContainerCtl(ctl)
	return startOrder, r.startContainersInOrder(ctx, runID, ctl, startOrder, plan), nil
}

// restartStoppedContainers restarts, in start order, the containers a
// stop_all batch stopped, applying post-start waits. stopped is in stop
// order. Failures are logged and returned by container name.
func (r *Runner) restartStoppedContainers(ctx context.Context, runID int64, stopped []engine.ContainerStopTarget, plan containerOrderPlan) map[string]error {
	startOrder, failures, connErr := r.startStoppedTargets(ctx, runID, stopped, plan)
	if connErr != nil {
		r.runLog(runID, runLogLevelError, fmt.Sprintf("Could not restart %d container(s): %v", len(startOrder), connErr), nil)
		return failures
	}
	for name, e := range failures {
		r.runLog(runID, runLogLevelError, fmt.Sprintf("Restart failed: %s: %v", name, e),
			map[string]any{"item_name": name, "error": e.Error()})
	}
	return failures
}

func closeContainerCtl(ctl containerController) {
	if err := ctl.Close(); err != nil {
		log.Printf("runner: closing Docker client: %v", err)
	}
}

// containerItemSettings is the engine settings of a container item that
// come from the Job and the item itself: stop timeout, Snapshot-and-Resume,
// Keep running, mounts and exclusions, and the Database Dump. Batch
// orchestration (#800) builds its read-only probes from the same settings,
// so a probe sees exactly the volumes the backup will read.
func containerItemSettings(job db.Job, settings map[string]any, globalExcludes []string, appdataPath string, labelExclusions bool) map[string]any {
	out := map[string]any{"container_mode": job.ContainerMode}
	if t := effectiveStopTimeout(job, settings); t > 0 {
		out["stop_timeout_seconds"] = t
	}
	if effectiveSnapshotResume(job, settings) {
		out["snapshot_resume"] = true
	}
	if db.KeepRunning(settings) {
		out["no_stop"] = true
	}
	if job.ContainerImageDigestOnly {
		out[engine.SettingContainerImageDigestOnly] = true
	}
	// Merge here rather than in the engine: this is the only layer with
	// both the settings table and the per-item blob, and every engine
	// consumer already reads exclude_paths, so they all pick the global
	// list up without change.
	if merged := mergeExclusions(settings["exclude_paths"], globalExcludes); len(merged) > 0 {
		out["exclude_paths"] = merged
	}
	for _, k := range []string{"excluded_mounts", "included_mounts", "appdata_only"} {
		if v, ok := settings[k]; ok {
			out[k] = v
		}
	}
	out["appdata_path"] = appdataPath
	out["label_exclusions_enabled"] = labelExclusions
	// Opt-in per item: a dump runs commands inside a live container and
	// costs extra space, so it is never assumed.
	if dd, ok := settings["database_dump"]; ok {
		out["database_dump"] = dd
	}
	return out
}

// noteContainerImageCapture records a classic container capture's effective
// image format, digest, and any archive-fallback warning on resEntry and in
// the run log (#665, ADR 0018). A fallback to image.tar is a warning only and
// never downgrades the Backup Run to a Partial Backup.
func (r *Runner) noteContainerImageCapture(runID int64, itemName string, resEntry map[string]any, result *engine.BackupResult) {
	if result == nil {
		return
	}
	if fmtStr, ok := result.Meta[engine.MetaContainerImageFormat].(string); ok && fmtStr != "" {
		if resEntry != nil {
			resEntry["container_image_format"] = fmtStr
		}
	}
	if digestStr, ok := result.Meta[engine.MetaContainerImageDigest].(string); ok && digestStr != "" {
		if resEntry != nil {
			resEntry["container_image_digest"] = digestStr
		}
	}
	if warn, ok := result.Meta[engine.MetaContainerImageFallback].(string); ok && warn != "" {
		if resEntry != nil {
			resEntry["image_fallback_warning"] = warn
		}
		r.runLog(runID, runLogLevelWarn,
			fmt.Sprintf("Container %s fell back to saving image archive: %s", itemName, warn),
			map[string]any{"item_name": itemName, "image_fallback_warning": warn})
	}
}
