package health

import (
	"context"
	"fmt"
	"strconv"

	"github.com/tinkerologie/vault/internal/db"
)

// OffsiteAcknowledgedSetting records the operator's statement that backups are
// copied offsite outside Vault, or pulled by another Vault (#785). "true"
// acknowledges; anything else, or no row, does not. It is reversible.
const OffsiteAcknowledgedSetting = "offsite_copy_acknowledged"

// OffsiteStatus is the installation-wide offsite-copy evaluation (#785). The
// health summary serves it as offsite_copy, and the Setup Readiness Checklist
// and Dead Man's Switch read it through EvaluateOffsite.
type OffsiteStatus struct {
	// RetainedRestorePoints counts this server's own retained Restore Points.
	RetainedRestorePoints int `json:"retained_restore_points"`
	// OffsiteRestorePoints counts those on a Destination that counts as offsite.
	OffsiteRestorePoints int `json:"offsite_restore_points"`
	// Acknowledged is the external offsite copy acknowledgement.
	Acknowledged bool `json:"acknowledged"`
	// ReadOnly is true on a read-only replica, which never warns.
	ReadOnly bool `json:"read_only"`
	// NoOffsiteCopy is the warning: backups exist, none are offsite, and
	// nothing explains why.
	NoOffsiteCopy bool `json:"no_offsite_copy"`
}

// Met reports whether an offsite copy is in place: a retained Restore Point
// on an offsite Destination, or an acknowledged external copy. It is the
// "Offsite copy configured" checklist step.
func (s OffsiteStatus) Met() bool {
	return s.OffsiteRestorePoints > 0 || s.Acknowledged
}

// OffsiteAcknowledged reports whether the external offsite copy
// acknowledgement is set.
func OffsiteAcknowledged(database *db.DB) bool {
	v, _ := database.GetSetting(OffsiteAcknowledgedSetting, "")
	ack, err := strconv.ParseBool(v)
	return err == nil && ack
}

// EvaluateOffsite classifies the installation's offsite copy. The warning
// fires only when retained Restore Points exist, none sit on an offsite
// Destination, the instance isn't a read-only replica and no external copy
// is acknowledged, so a fresh install with no backups never warns.
func EvaluateOffsite(ctx context.Context, database *db.DB, readOnly bool) (OffsiteStatus, error) {
	status := OffsiteStatus{ReadOnly: readOnly, Acknowledged: OffsiteAcknowledged(database)}
	counts, err := database.CountRetainedRestorePointsByDestination(ctx)
	if err != nil {
		return status, err
	}
	dests, err := database.ListStorageDestinations()
	if err != nil {
		return status, fmt.Errorf("listing storage destinations: %w", err)
	}
	offsite := make(map[int64]bool, len(dests))
	for _, dest := range dests {
		offsite[dest.ID] = dest.IsOffsite()
	}
	for destID, n := range counts {
		status.RetainedRestorePoints += n
		if offsite[destID] {
			status.OffsiteRestorePoints += n
		}
	}
	status.NoOffsiteCopy = status.RetainedRestorePoints > 0 &&
		status.OffsiteRestorePoints == 0 &&
		!status.ReadOnly &&
		!status.Acknowledged
	return status, nil
}
