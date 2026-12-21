package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/docsmeta"
	"github.com/tinkerologie/vault/internal/engine"
)

// minAdaptiveRecheck is the shortest re-check interval for a postponed job.
// A variable only so tests can shorten it; production never reassigns it.
var minAdaptiveRecheck = 30 * time.Second

// Adaptive backups (issue #240): jobs with AdaptiveEnabled defer their runs
// while any of their workloads are actively in use, re-checking on a short
// interval until idle or until the max-postpone window elapses (then the
// backup runs anyway — a busy workload still deserves protection).

func (r *Runner) adaptiveSettingInt(key string) int {
	v, _ := r.db.GetSetting(key, docsmeta.DefaultFor(key))
	n, err := strconv.Atoi(v)
	if err != nil {
		n, _ = strconv.Atoi(docsmeta.DefaultFor(key))
	}
	return n
}

// adaptiveBusyReason probes every item of the job and returns a
// human-readable reason when one is actively in use, or "" when all are
// idle. Probe failures are fail-open (unknown = idle) so a stats hiccup
// never blocks backups.
func (r *Runner) adaptiveBusyReason(ctx context.Context, items []db.JobItem) string {
	th := engine.IdleThresholds{
		CPUPercent: float64(r.adaptiveSettingInt("adaptive_idle_cpu_percent")),
		NetKbps:    float64(r.adaptiveSettingInt("adaptive_idle_net_kbps")),
	}
	folderWindow := time.Duration(r.adaptiveSettingInt("adaptive_folder_idle_minutes")) * time.Minute
	// Read once, outside the loop: re-reading per item would let a concurrent
	// settings change give different items different policies within one probe.
	globalExcludes := r.globalExcludePaths()

	for _, item := range items {
		var sample engine.ActivitySample
		switch item.ItemType {
		case "container":
			ch, err := engine.NewContainerHandler()
			if err != nil {
				continue
			}
			sample = ch.ProbeActivity(ctx, item.ItemName)
		case "vm":
			vh, err := engine.NewVMHandler()
			if err != nil {
				continue
			}
			sample = vh.ProbeActivity(ctx, item.ItemName)
			_ = vh.Close()
		case "folder":
			var s map[string]any
			if json.Unmarshal([]byte(item.Settings), &s) != nil {
				continue
			}
			path, _ := s["path"].(string)
			if path == "" {
				continue
			}
			// Merged so a path excluded from the backup does not count as
			// activity — a globally-ignored cache directory should not
			// postpone the job that is not even backing it up.
			sample = engine.ProbeFolderActivity(ctx, path, mergeExclusions(s["exclude_paths"], globalExcludes), folderWindow)
		default:
			continue
		}
		if sample.Active(th) {
			if item.ItemType == "folder" {
				return fmt.Sprintf("%s %q has files changed within the last %d minutes",
					item.ItemType, item.ItemName, r.adaptiveSettingInt("adaptive_folder_idle_minutes"))
			}
			return fmt.Sprintf("%s %q is in use (cpu %.0f%%, network %.0f KB/s)",
				item.ItemType, item.ItemName, sample.CPUPercent, sample.NetBytesPerSec/1000)
		}
	}
	return ""
}

// postponeState tracks one job's open adaptive postpone window.
type postponeState struct {
	first          time.Time
	recorded       bool // one postponed run row per window, not per re-check
	recheckPending bool // at most one armed re-check timer per job
}

// adaptivePostpone records the deferral (once per window) and arms a single
// re-check timer. Returns true when the run should be deferred; false once
// the max-postpone window has elapsed (run anyway).
func (r *Runner) adaptivePostpone(jobID int64, jobName, reason string) bool {
	maxPostpone := time.Duration(r.adaptiveSettingInt("adaptive_max_postpone_minutes")) * time.Minute
	recheck := max(time.Duration(r.adaptiveSettingInt("adaptive_recheck_minutes"))*time.Minute, minAdaptiveRecheck)

	r.postponeMu.Lock()
	st := r.postponedSince[jobID]
	if st == nil {
		st = &postponeState{first: time.Now()}
		if r.postponedSince == nil {
			r.postponedSince = make(map[int64]*postponeState)
		}
		r.postponedSince[jobID] = st
	}
	elapsed := time.Since(st.first)
	if elapsed >= maxPostpone {
		delete(r.postponedSince, jobID)
		r.postponeMu.Unlock()
		log.Printf("runner: job %d (%s) still busy after %s of postponing — running anyway", jobID, jobName, elapsed.Round(time.Minute))
		return false
	}
	needRow := !st.recorded
	st.recorded = true
	needTimer := !st.recheckPending
	st.recheckPending = true
	r.postponeMu.Unlock()

	// One postponed row per window — repeated re-checks must not flood run
	// history or skew health/anomaly windows with zero-byte rows.
	if needRow {
		run := db.JobRun{JobID: jobID, Status: "postponed"}
		runID, err := r.db.CreateJobRun(run)
		if err != nil {
			log.Printf("runner: recording postponed run for job %d: %v", jobID, err)
		} else {
			run.ID = runID
			run.Log = reason
			if updErr := r.db.UpdateJobRun(run); updErr != nil {
				log.Printf("runner: updating postponed run %d: %v", runID, updErr)
			}
			r.broadcast(map[string]any{
				"type": "job_run_completed", "job_id": jobID, "run_id": runID, "status": "postponed",
			})
		}
		r.logActivity("info", "backup", fmt.Sprintf("Backup of %q postponed: %s", jobName, reason),
			structuredDetails(map[string]any{"job_id": jobID, "reason": reason}))
	} else {
		// A re-check records no new row, but the attempt was announced as
		// started, so announce its end (#961).
		r.broadcast(map[string]any{
			"type": "job_run_completed", "job_id": jobID, "run_type": "backup", "status": "postponed",
		})
	}
	log.Printf("runner: job %d (%s) postponed — %s (re-check in %s)", jobID, jobName, reason, recheck)
	r.broadcast(map[string]any{
		"type": "job_postponed", "job_id": jobID, "job_name": jobName, "reason": reason,
	})

	if needTimer {
		r.backgroundWork.Go(func() {
			defer guardPanic("adaptive re-check")
			timer := time.NewTimer(recheck)
			defer timer.Stop()
			select {
			case <-r.drainStarted:
				return
			case <-timer.C:
			}
			if !r.tryMarkStart() {
				return
			}
			defer r.markFinish()
			r.postponeMu.Lock()
			current := r.postponedSince[jobID] == st
			if current {
				st.recheckPending = false
			}
			r.postponeMu.Unlock()
			if !current {
				return
			}
			// The job may have been disabled or had adaptive turned off
			// while postponed — never resurrect a run the operator stopped.
			job, err := r.db.GetJob(jobID)
			if err != nil || !job.Enabled || !job.AdaptiveEnabled {
				r.adaptiveClearPostpone(jobID)
				return
			}
			r.RunJob(jobID)
		})
	}
	return true
}

// adaptiveGate applies the adaptive backups gate (#240) to a run that has
// not been recorded yet. It reports whether the run must stop, and whether
// its end was announced. The probe follows the run's ctx, and a run
// cancelled meanwhile stops without being postponed, so it leaves no
// postponed run or re-check timer behind (#961).
func (r *Runner) adaptiveGate(ctx context.Context, job db.Job, items []db.JobItem, opts runOptions) (stop, announced bool) {
	if job.AdaptiveEnabled && !opts.manual {
		probeCtx, probeCancel := context.WithTimeout(ctx, 30*time.Second)
		reason := r.adaptiveBusyReason(probeCtx, items)
		probeCancel()
		if ctx.Err() != nil {
			return true, false
		}
		if reason != "" {
			if !r.withdrawRunStartCancel(ctx) {
				return true, false
			}
			if r.adaptivePostpone(job.ID, job.Name, reason) {
				return true, true
			}
		}
	}
	r.adaptiveClearPostpone(job.ID)
	return false, false
}

// adaptiveClearPostpone forgets a job's postpone window once it actually runs.
func (r *Runner) adaptiveClearPostpone(jobID int64) {
	r.postponeMu.Lock()
	delete(r.postponedSince, jobID)
	r.postponeMu.Unlock()
}
