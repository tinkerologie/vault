package api

import (
	"context"

	"github.com/tinkerologie/vault/internal/drill"
	"github.com/tinkerologie/vault/internal/engine"
)

// openDumpDriller connects to Docker for a Docker Restore Drill (#794).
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
	return h.ReapDrillContainers(ctx)
}
