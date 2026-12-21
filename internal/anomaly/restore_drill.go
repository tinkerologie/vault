package anomaly

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/notify"
)

// RestoreDrillFailedName is the detector name of the Anomaly a failed
// Restore Drill raises (#795).
const RestoreDrillFailedName = "restore_drill_failed"

// RestoreDrillFailedFingerprint identifies the restore_drill_failed Anomaly
// of one Backup Item of one Job.
func RestoreDrillFailedFingerprint(jobID int64, itemName string) string {
	return Fingerprint(RestoreDrillFailedName, ScopeJob, jobID, "drill:"+itemName)
}

// drillItemVerdict is one Backup Item's outcome in one drill.
type drillItemVerdict struct {
	failed    []db.RestoreDrillItem
	allPassed bool
}

// ObserveRestoreDrill applies a finished Restore Drill to the
// restore_drill_failed Anomalies, per (job_id, item_name):
//
//   - an item with any failed result (a corrupt replay, an out-of-memory
//     kill, a missing database) raises a critical Anomaly, notified once
//     while it stays open;
//   - an item whose every result passed resolves its open Anomaly;
//   - anything else (skipped, skipped_image_missing, incomplete, cancelled)
//     neither raises nor resolves: nothing was proven either way, and a
//     pruned local image is not a damaged backup.
//
// It runs on the drill's goroutine, never on the Evaluator's worker, and
// touches only its own fingerprints. A nil Evaluator (Anomaly detection
// disabled) does nothing.
func (e *Evaluator) ObserveRestoreDrill(run db.RestoreDrillRun) {
	if e == nil {
		return
	}
	cancelled := run.Status == db.DrillStatusCancelled
	verdicts := map[string]*drillItemVerdict{}
	var order []string
	for _, it := range run.Items {
		// A cancelled drill proved nothing, except a Drill Target it did
		// not put back (#856): that needs the operator either way.
		if cancelled && !it.TargetCleanupFailed {
			continue
		}
		v := verdicts[it.ItemName]
		if v == nil {
			v = &drillItemVerdict{allPassed: true}
			verdicts[it.ItemName] = v
			order = append(order, it.ItemName)
		}
		if it.Status != db.DrillItemPassed {
			v.allPassed = false
		}
		if it.Status == db.DrillItemFailed {
			v.failed = append(v.failed, it)
		}
	}
	jobName := ""
	if job, err := e.db.GetJob(run.JobID); err == nil {
		jobName = job.Name
	}
	for _, name := range order {
		v := verdicts[name]
		switch {
		case len(v.failed) > 0:
			e.persist(restoreDrillFailed(run, jobName, name, v.failed))
		case v.allPassed:
			e.resolveRestoreDrill(run.JobID, name)
		}
	}
}

func restoreDrillFailed(run db.RestoreDrillRun, jobName, item string, failed []db.RestoreDrillItem) Anomaly {
	type failure struct {
		Engine    string `json:"db_engine"`
		OOMKilled bool   `json:"oom_killed"`
		Reason    string `json:"reason"`
	}
	var (
		engines  []string
		failures []failure
		oom      bool
	)
	for _, f := range failed {
		engines = append(engines, f.DBEngine)
		failures = append(failures, failure{f.DBEngine, f.OOMKilled, notify.DrillFailureReason(f)})
		oom = oom || f.OOMKilled
	}
	reason := "could not be restored and loaded"
	if oom {
		reason = "ran out of memory while it was restored"
	}
	summary := fmt.Sprintf("Restore Drill of %q: the %s Database Dump of %s %s.", jobName, strings.Join(engines, " and "), item, reason)
	// Scalar fields only: Marshal cannot fail.
	details, _ := json.Marshal(struct {
		ItemName       string    `json:"item_name"`
		DrillRunID     int64     `json:"drill_run_id"`
		RestorePointID *int64    `json:"restore_point_id"`
		Failures       []failure `json:"failures"`
	}{item, run.ID, run.RestorePointID, failures})
	return Anomaly{
		Fingerprint: RestoreDrillFailedFingerprint(run.JobID, item),
		Detector:    RestoreDrillFailedName,
		Severity:    SeverityCritical,
		ScopeKind:   ScopeJob,
		ScopeID:     run.JobID,
		Metric:      "restore_drill",
		Observed:    float64(len(failed)),
		Summary:     summary,
		Details:     string(details),
	}
}

// resolveRestoreDrill resolves an item's open restore_drill_failed Anomaly.
func (e *Evaluator) resolveRestoreDrill(jobID int64, item string) {
	e.resolveDrillFingerprint(RestoreDrillFailedFingerprint(jobID, item), item)
}

func (e *Evaluator) resolveDrillFingerprint(fp, item string) {
	open, err := e.db.GetOpenAnomalyByFingerprint(fp)
	if errors.Is(err, db.ErrNotFound) {
		return
	}
	if err != nil {
		log.Printf("WARN anomaly: reading restore_drill_failed for %q: %v", item, err)
		return
	}
	if ok, err := e.db.ResolveOpenAnomalyByFingerprint(fp, e.clock.Now()); err != nil || !ok {
		if err != nil {
			log.Printf("WARN anomaly: resolving restore_drill_failed for %q: %v", item, err)
		}
		return
	}
	resolved := FromDB(open)
	if row, err := e.db.GetAnomaly(open.ID); err == nil {
		resolved = FromDB(row)
	}
	e.broadcastAnomaly("anomaly.updated", resolved)
	e.logActivity(resolved, "resolved")
}

// ReconcileRestoreDrills resolves each open restore_drill_failed Anomaly
// whose Backup Item is no longer in its Job, or whose Job was deleted: no
// later drill can resolve it. The daemon's Anomaly trend ticker calls it.
func (e *Evaluator) ReconcileRestoreDrills() {
	if e == nil {
		return
	}
	orphans, err := e.db.ListOrphanedDrillAnomalies(RestoreDrillFailedName)
	if err != nil {
		log.Printf("WARN anomaly: listing orphaned restore_drill_failed: %v", err)
		return
	}
	for _, o := range orphans {
		e.resolveDrillFingerprint(o.Fingerprint, o.ItemName)
	}
}
