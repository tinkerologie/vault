package health

import (
	"context"
	"log"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/drill"
)

// drillFacts are the Restore Drill figures of the health summary (#795).
type drillFacts struct {
	// items counts DB-backed Backup Items a drill can test: those whose
	// recorded Database Dump kind has a drill kind, or with drill history.
	items int
	// passing and failing count items by their latest drill: passed in
	// full, or with a failed Database Dump. Skipped, incomplete or cancelled
	// items count in neither.
	passing, failing int
	// anyPassed is true once any item has passed a drill in full.
	anyPassed bool
	lastAt    *time.Time
}

// summarizeDrills reads the per-item drill statuses the Restore Drills card
// shows. An unreadable history is logged and reported as no drills, which
// leaves step 6 out rather than showing a false state.
func summarizeDrills(ctx context.Context, database *db.DB) drillFacts {
	// Turned off (#855): nothing is counted and step 6 is hidden.
	if !drill.Enabled(database) {
		return drillFacts{}
	}
	statuses, err := database.ListDrillItemStatuses(ctx)
	if err != nil {
		log.Printf("health summary: reading Restore Drill statuses: %v", err)
		return drillFacts{}
	}
	// A dump kind without a drill could never pass one (#795).
	statuses = drill.DrillableItems(statuses)
	f := drillFacts{items: len(statuses)}
	for _, s := range statuses {
		if s.LastPassed != nil {
			f.anyPassed = true
		}
		if s.Latest == nil {
			continue
		}
		switch s.Latest.Status {
		case db.DrillItemPassed:
			f.passing++
		case db.DrillItemFailed:
			f.failing++
		}
		if at := s.Latest.DrilledAt; f.lastAt == nil || at.After(*f.lastAt) {
			at = at.UTC()
			f.lastAt = &at
		}
	}
	return f
}
