package runner

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// Post-backup container health checks, shared by the single-Destination and
// fan-out Backup Run paths (#950). Health results are informational and never
// change a run's status.

// containerHealthID is the ID to health-check for a container item: the ID
// re-resolved by name for this run when the container was recreated since
// the Job saved it, otherwise the saved ID.
func containerHealthID(item db.JobItem, resolvedIDs map[string]string) string {
	if id := resolvedIDs[item.ItemName]; id != "" {
		return id
	}
	return item.ItemID
}

// startContainerHealthCheck verifies the health of one per-item container in
// the background once the engine handler has restarted it. The run's health
// group tracks it so the auto-update phase can wait for it. It is not bound
// to the run's context: the run may finish, and cancel that context, before
// the check does.
func (r *Runner) startContainerHealthCheck(runID, jobID int64, itemID, itemName string) {
	healthChecks := r.healthGroup(runID)
	healthChecks.Add(1)
	go func() {
		defer healthChecks.Done()
		defer guardPanic("container health check")
		result, err := r.verifyContainerHealth(itemID, itemName, 60*time.Second)
		if err != nil {
			log.Printf("runner: health check error for %s: %v", itemName, err)
			return
		}
		result.Message = redactHealthMessage(result.Message)
		r.broadcast(map[string]any{
			"type":        "container_health_check",
			"job_id":      jobID,
			"name":        result.ContainerName,
			"status":      result.Status,
			"message":     result.Message,
			"duration_ms": result.Duration.Milliseconds(),
		})
		// "running" means the container has no Docker HEALTHCHECK
		// defined and is up — that is a passing check, not a warning.
		hcLevel := "info"
		if result.Status == "unhealthy" || result.Status == "failed" {
			hcLevel = "warn"
		}
		hcMsg := fmt.Sprintf("Health check, container=%s, status=%s", result.ContainerName, result.Status)
		if hcLevel == "warn" && result.Message != "" {
			hcMsg = fmt.Sprintf("Health check, container=%s, status=%s, error=%s", result.ContainerName, result.Status, result.Message)
		}
		r.logActivity(hcLevel, "health", hcMsg,
			structuredDetails(map[string]any{
				"job_id":         jobID,
				"run_id":         runID,
				"container_name": result.ContainerName,
				"status":         result.Status,
				"message":        result.Message,
				"duration_ms":    result.Duration.Milliseconds(),
			}))
	}()
}

// verifyRestartedContainers synchronously verifies the health of the
// containers a stop_all batch just restarted and records a summary.
// A cancelled run stops checking: the remaining containers are skipped
// rather than each waiting out its timeout.
func (r *Runner) verifyRestartedContainers(ctx context.Context, runID int64, job db.Job, items []db.JobItem, resolvedIDs map[string]string, stoppedContainerIDs []string) {
	jobID := job.ID
	r.broadcast(map[string]any{
		"type":    "phase_message",
		"job_id":  jobID,
		"message": fmt.Sprintf("Verifying health of %d containers...", len(stoppedContainerIDs)),
	})

	// Resolve names via both stored and re-resolved IDs: after a container
	// recreate, stoppedContainerIDs holds the RE-RESOLVED ID, which never
	// matches item.ItemID — exactly the case the resolution machinery
	// exists for (issue #178). Raw ID remains the last-resort fallback.
	nameByID := make(map[string]string, len(items))
	for _, item := range items {
		if item.ItemType == "container" && item.ItemID != "" {
			nameByID[item.ItemID] = item.ItemName
		}
	}
	for itemName, rid := range resolvedIDs {
		nameByID[rid] = itemName
	}

	var healthResults []map[string]any
	for _, id := range stoppedContainerIDs {
		name := id
		if n, ok := nameByID[id]; ok {
			name = n
		}
		result, err := r.verifyContainerHealthContext(ctx, id, name, 60*time.Second)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			r.runLog(runID, runLogLevelInfo, "Run cancelled: skipped the remaining container health checks", nil)
			break
		}
		if err != nil {
			log.Printf("runner: health check error for %s: %v", name, err)
			continue
		}
		result.Message = redactHealthMessage(result.Message)
		healthResults = append(healthResults, map[string]any{
			"name":        result.ContainerName,
			"status":      result.Status,
			"message":     result.Message,
			"duration_ms": result.Duration.Milliseconds(),
		})
		r.broadcast(map[string]any{
			"type":        "container_health_check",
			"job_id":      jobID,
			"name":        result.ContainerName,
			"status":      result.Status,
			"message":     result.Message,
			"duration_ms": result.Duration.Milliseconds(),
		})
	}
	if len(healthResults) == 0 {
		return
	}
	healthy := 0
	for _, hr := range healthResults {
		if hr["status"] == "healthy" {
			healthy++
		}
	}
	r.logActivity("info", "health",
		fmt.Sprintf("Health check, job=%s", job.Name),
		structuredDetails(map[string]any{
			"summary": map[string]any{
				"job_id":               jobID,
				"run_id":               runID,
				"containers_checked":   len(healthResults),
				"containers_healthy":   healthy,
				"containers_unhealthy": len(healthResults) - healthy,
			},
			"results": healthResults,
		}))
}
