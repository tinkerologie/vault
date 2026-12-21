package api

import (
	"context"

	"github.com/tinkerologie/vault/internal/drill"
	"github.com/tinkerologie/vault/internal/engine"
)

// openDumpDriller connects to Docker for a drill run's Docker Restore Drills
// (#794); the drill package closes it when the run ends.
func openDumpDriller() (drill.DumpDriller, error) {
	return engine.NewContainerHandler()
}

// reapDrillContainers removes throwaway Restore Drill containers left by a
// crash: only containers labelled vault.restore_drill=true.
func reapDrillContainers(ctx context.Context) (int, error) {
	h, err := engine.NewContainerHandler()
	if err != nil {
		return 0, err
	}
	defer func() { _ = h.Close() }()
	return h.ReapDrillContainers(ctx)
}

// checkDrillTarget checks a container can be a Drill Target (#856), changing
// nothing.
func checkDrillTarget(ctx context.Context, name string, kind engine.DatabaseKind, jobContainers []string) (engine.DrillTargetInfo, error) {
	h, err := engine.NewContainerHandler()
	if err != nil {
		return engine.DrillTargetInfo{}, err
	}
	defer func() { _ = h.Close() }()
	return h.CheckDrillTarget(ctx, name, kind, jobContainers)
}

// listDrillTargetCandidates lists the database containers that could be
// Drill Targets, each checked like checkDrillTarget (#856).
func listDrillTargetCandidates(ctx context.Context, jobContainers []string) ([]engine.DrillTargetCandidate, error) {
	h, err := engine.NewContainerHandler()
	if err != nil {
		return nil, err
	}
	defer func() { _ = h.Close() }()
	return h.DrillTargetCandidates(ctx, jobContainers)
}

// restoreInterruptedDrillTarget puts back a Drill Target a crash left
// mid-drill (#856); it changes nothing unless the container is mid-drill.
func restoreInterruptedDrillTarget(ctx context.Context, rec engine.DrillTargetRecovery) (bool, error) {
	h, err := engine.NewContainerHandler()
	if err != nil {
		return false, err
	}
	defer func() { _ = h.Close() }()
	return h.RestoreInterruptedDrillTarget(ctx, rec)
}
