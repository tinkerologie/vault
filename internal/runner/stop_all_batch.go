package runner

import (
	"context"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// stopAllBatch is a thin adapter over batchCoordinator for stop_all mode
// (#800, #851). All shared Snapshot-and-Resume planning, snapshot capture,
// early-prefix restart, release-once and cancellation-immune restart logic
// lives in batchCoordinator (batch_coordinator.go).
type stopAllBatch struct {
	c               *batchCoordinator
	outcomes        map[string]*memberOutcome
	restartFailures map[string]error
}

func (r *Runner) newStopAllBatch(runID int64, job db.Job, plan containerOrderPlan, probeItem func(db.JobItem) engine.BackupItem) *stopAllBatch {
	coord := newBatchCoordinator(batchCoordinatorConfig{
		r:             r,
		runID:         runID,
		jobID:         job.ID,
		job:           job,
		plan:          plan,
		probeItem:     probeItem,
		units:         groupContainerUnits(plan.Start),
		logPrefix:     "Stop all containers",
		restartPolicy: batchRestartEarlyPrefix,
		probeChanged:  false,
	})
	return &stopAllBatch{
		c:               coord,
		outcomes:        coord.outcomes,
		restartFailures: coord.restartFailures,
	}
}

// begin probes and plans shared snapshots (when Snapshot-and-Resume is enabled
// for any container), stops all stoppable containers in reverse start order,
// takes shared snapshots, and restarts the covered start-order prefix early.
func (b *stopAllBatch) begin(ctx context.Context, items []db.JobItem, resolvedIDs map[string]string) map[string]error {
	if b == nil {
		return map[string]error{}
	}
	if anySnapshotResume(b.c.job, items) && b.c.probeUnits(ctx) {
		b.c.planUnits()
	}
	stopFailures := b.c.stopAll(ctx, resolvedIDs)
	b.c.afterStop(ctx, stopFailures)
	return stopFailures
}

// prepare makes a container that restarted from the shared snapshot archive
// from it, and only from it, and has a container the batch stopped saved as
// running.
func (b *stopAllBatch) prepare(ctx context.Context, name string, settings map[string]any) context.Context {
	if b == nil {
		return ctx
	}
	return b.c.prepare(ctx, name, settings, false)
}

// step is called as the run loop reaches each item: every item before it has
// been archived (or staged), so any shared snapshot whose readers are all
// behind is released now, once.
func (b *stopAllBatch) step(name string) {
	if b == nil {
		return
	}
	b.c.step(name)
}

// release destroys every remaining shared snapshot once. Safe to call again.
func (b *stopAllBatch) release() {
	if b == nil {
		return
	}
	b.c.releaseSnapshots()
}

// remainingDown returns the containers Vault stopped that have not yet been
// restarted, in stop order.
func (b *stopAllBatch) remainingDown() []engine.ContainerStopTarget {
	if b == nil {
		return nil
	}
	return b.c.down
}

// restartRemaining releases any remaining snapshots once and restarts all
// containers still held stopped in start order.
func (b *stopAllBatch) restartRemaining(ctx context.Context) map[string]error {
	if b == nil {
		return nil
	}
	return b.c.finish(ctx, "", false)
}

// abandon is the deferred, cancellation-immune safety net for a panic or early
// return: releases any unreleased snapshots once and restarts every container
// still stopped in start order with context.Background().
func (b *stopAllBatch) abandon() {
	if b == nil {
		return
	}
	b.c.abandon("", false)
}
