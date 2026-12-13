package health

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/anomaly"
	"github.com/tinkerologie/vault/internal/db"
)

// checkInRunWindow is how many recent runs per Job the check-in reads to find
// the newest decisive one (success, partial or failure).
const checkInRunWindow = 20

// maxSummaryNames bounds how many names one reason lists.
const maxSummaryNames = 5

// CheckInOptions are the Global Dead Man's Switch health policy toggles.
type CheckInOptions struct {
	// TreatPartialUnhealthy counts an unacknowledged Partial Backup as
	// unhealthy. Off by default.
	TreatPartialUnhealthy bool
}

// CheckInPosture is the installation's backup posture as the Global Dead
// Man's Switch reports it (#788). Only enabled, scheduled, local Jobs count;
// disabled, manual-only, Imported History and replicated Jobs never make it
// unhealthy, and neither do warning Anomalies, server_key_at_risk or
// restore_drill_failed Anomalies.
type CheckInPosture struct {
	// JobsMonitored counts the Jobs the posture judged.
	JobsMonitored int `json:"jobs_monitored"`
	// StaleJobs are overdue by the Dashboard's staleness rule.
	StaleJobs []string `json:"stale_jobs"`
	// FailedJobs have an unacknowledged failed Backup Run that no later
	// success superseded and no retry is still pending for.
	FailedJobs []string `json:"failed_jobs"`
	// PartialJobs end in an unacknowledged Partial Backup; filled only when
	// Partial Backups count as unhealthy.
	PartialJobs []string `json:"partial_jobs"`
	// UnhealthyDestinations are used by a monitored Job and have an open
	// circuit breaker or a failed last health check.
	UnhealthyDestinations []string `json:"unhealthy_destinations"`
	// CriticalAnomalies counts open, unacknowledged critical Anomalies other
	// than restore_drill_failed.
	CriticalAnomalies int `json:"critical_anomalies"`
}

// Healthy reports whether nothing makes the posture unhealthy.
func (p CheckInPosture) Healthy() bool {
	return len(p.StaleJobs) == 0 && len(p.FailedJobs) == 0 && len(p.PartialJobs) == 0 &&
		len(p.UnhealthyDestinations) == 0 && p.CriticalAnomalies == 0
}

// Summary is the concise, path- and URL-free text sent to the monitor.
func (p CheckInPosture) Summary() string {
	if p.Healthy() {
		switch p.JobsMonitored {
		case 0:
			return "OK (no scheduled jobs)"
		case 1:
			return "OK (1 job healthy)"
		}
		return fmt.Sprintf("OK (%d jobs healthy)", p.JobsMonitored)
	}
	var reasons []string
	add := func(names []string, what string) {
		if len(names) > 0 {
			reasons = append(reasons, plural(len(names), what)+" ("+quoteNames(names)+")")
		}
	}
	add(p.StaleJobs, "overdue job")
	add(p.FailedJobs, "failed job")
	add(p.PartialJobs, "partial job")
	add(p.UnhealthyDestinations, "unhealthy destination")
	if p.CriticalAnomalies > 0 {
		reasons = append(reasons, pluralWord(p.CriticalAnomalies, "critical anomaly", "critical anomalies"))
	}
	return "UNHEALTHY: " + strings.Join(reasons, "; ")
}

func plural(n int, what string) string { return pluralWord(n, what, what+"s") }

func pluralWord(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

func quoteNames(names []string) string {
	shown := names
	if len(shown) > maxSummaryNames {
		shown = shown[:maxSummaryNames]
	}
	parts := make([]string, 0, len(shown)+1)
	for _, n := range shown {
		if r := []rune(n); len(r) > 40 {
			n = string(r[:39]) + "…"
		}
		parts = append(parts, fmt.Sprintf("%q", n))
	}
	if extra := len(names) - len(shown); extra > 0 {
		parts = append(parts, fmt.Sprintf("+%d more", extra))
	}
	return strings.Join(parts, ", ")
}

// EvaluateCheckIn judges the backup posture for the Global Dead Man's Switch.
// It reuses the Dashboard's staleness rule (jobIsStale), run
// acknowledgements, Destination circuit breakers and health checks, and
// Anomaly acknowledgements, so the monitor agrees with the Dashboard.
func EvaluateCheckIn(ctx context.Context, database *db.DB, now time.Time, opts CheckInOptions) (CheckInPosture, error) {
	p := CheckInPosture{StaleJobs: []string{}, FailedJobs: []string{}, PartialJobs: []string{}, UnhealthyDestinations: []string{}}
	jobs, err := database.ListJobsContext(ctx)
	if err != nil {
		return p, fmt.Errorf("listing jobs: %w", err)
	}
	usedDests := map[int64]bool{}
	for _, job := range jobs {
		if !job.Enabled || job.Schedule == "" || job.IsLegacyHistory() || job.SourceID != 0 {
			continue
		}
		if err := ctx.Err(); err != nil {
			return p, err
		}
		p.JobsMonitored++
		usedDests[job.StorageDestID] = true

		lastSuccess, err := database.GetLastSuccessfulBackupAt(job.ID)
		if err != nil {
			return p, fmt.Errorf("finding last success for job %d: %w", job.ID, err)
		}
		newest := lastSuccess
		if rps, err := database.ListRestorePointsContext(ctx, job.ID); err != nil {
			return p, fmt.Errorf("listing restore points for job %d: %w", job.ID, err)
		} else {
			for i := range rps {
				if newest == nil || rps[i].CreatedAt.After(*newest) {
					newest = &rps[i].CreatedAt
				}
			}
		}
		if newest != nil && jobIsStale(job, *newest, now) || newest == nil && neverSucceededIsOverdue(job, now) {
			p.StaleJobs = append(p.StaleJobs, job.Name)
		}

		runs, err := database.GetJobRuns(job.ID, checkInRunWindow)
		if err != nil {
			return p, fmt.Errorf("listing runs for job %d: %w", job.ID, err)
		}
		switch decisive := newestDecisiveRun(runs); {
		case decisive == nil || decisive.AcknowledgedAt != nil:
		case decisive.Status == "failed" || decisive.Status == "error":
			if decisive.RetryNextAt == nil || !decisive.RetryNextAt.After(now) {
				p.FailedJobs = append(p.FailedJobs, job.Name)
			}
		case decisive.Status == "partial" && opts.TreatPartialUnhealthy:
			p.PartialJobs = append(p.PartialJobs, job.Name)
		}
	}

	dests, err := database.ListStorageDestinations()
	if err != nil {
		return p, fmt.Errorf("listing destinations: %w", err)
	}
	for _, dest := range dests {
		if usedDests[dest.ID] && (dest.BreakerState == "open" || dest.LastHealthCheckStatus == "failed") {
			p.UnhealthyDestinations = append(p.UnhealthyDestinations, dest.Name)
		}
	}
	slices.Sort(p.UnhealthyDestinations)

	anomalies, err := database.ListAnomalies(db.AnomalyFilter{States: []string{"open"}, Severities: []string{"critical"}, Limit: 500})
	if err != nil {
		return p, fmt.Errorf("listing anomalies: %w", err)
	}
	for _, a := range anomalies {
		// A failed Restore Drill reports on drill posture, which the Restore
		// Drill alerts carry; it never takes the Global check-in down.
		if a.AcknowledgedAt == nil && a.Detector != anomaly.RestoreDrillFailedName {
			p.CriticalAnomalies++
		}
	}
	return p, nil
}

// newestDecisiveRun returns the newest backup run that settles the Job's
// state. A running run means a newer attempt is under way, so nothing is
// decided; skipped and cancelled runs decide nothing and are passed over.
func newestDecisiveRun(runs []db.JobRun) *db.JobRun {
	for i := range runs {
		if !isBackupRun(runs[i]) {
			continue
		}
		switch runs[i].Status {
		case "running":
			return nil
		case "success", "completed", "partial", "failed", "error":
			return &runs[i]
		}
	}
	return nil
}

// neverSucceededIsOverdue reports whether a scheduled Job with no success
// and no Restore Point has had its chance: its first scheduled run after
// creation has come and gone, plus the day of grace jobIsStale allows.
func neverSucceededIsOverdue(job db.Job, now time.Time) bool {
	if job.CreatedAt.IsZero() {
		return false
	}
	next, err := scheduleStepper(job.Schedule)
	if err != nil {
		return now.Sub(job.CreatedAt) > defaultStaleAfter
	}
	// Schedules run in the daemon's local time; the database returns UTC.
	first, ok := next(job.CreatedAt.In(now.Location()))
	return ok && now.After(first.Add(24*time.Hour))
}
