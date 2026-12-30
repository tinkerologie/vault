package runner

import (
	"context"
	"fmt"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/retention"
)

// AnnotatedRestorePoint extends a restore point with chain-health and
// retention-preservation information for the restore UI.
type AnnotatedRestorePoint struct {
	db.RestorePoint
	ChainStatus                 string     `json:"chain_status"`
	ChainDepth                  int        `json:"chain_depth"`
	ChainWarning                string     `json:"chain_warning,omitempty"`
	MissingParentRestorePointID int64      `json:"missing_parent_restore_point_id,omitempty"`
	RetentionPreserved          bool       `json:"retention_preserved,omitempty"`
	RetentionPreservedFor       int        `json:"retention_preserved_for,omitempty"`
	BaseFullRestorePointID      int64      `json:"base_full_restore_point_id,omitempty"`
	BaseFullCreatedAt           *time.Time `json:"base_full_created_at,omitempty"`
	BaseFullSizeBytes           int64      `json:"base_full_size_bytes,omitempty"`
}

// AnnotateRestorePoints enriches all of a Job's Restore Points with chain-health
// information and what the next retention sweep keeps for others, without
// changing their existing API shape.
func AnnotateRestorePoints(ctx context.Context, dests retention.Destinations, job db.Job, points []db.RestorePoint) ([]AnnotatedRestorePoint, error) {
	evaluation, err := retention.New(ctx, dests, job, points)
	if err != nil {
		return nil, err
	}
	plan := evaluation.Preview()
	byID := make(map[int64]db.RestorePoint, len(points))
	for _, rp := range points {
		byID[rp.ID] = rp
	}

	annotated := make([]AnnotatedRestorePoint, 0, len(points))
	for _, rp := range points {
		status, depth, missingParentID, warning, base := restorePointChainState(rp, byID)
		entry := AnnotatedRestorePoint{
			RestorePoint:                rp,
			ChainStatus:                 status,
			ChainDepth:                  depth,
			ChainWarning:                warning,
			MissingParentRestorePointID: missingParentID,
		}
		if (status == "healthy" || status == "standalone") && base != nil && base.BackupType == "full" {
			entry.BaseFullRestorePointID = base.ID
			entry.BaseFullCreatedAt = &base.CreatedAt
			entry.BaseFullSizeBytes = base.SizeBytes
		}
		if v := plan.Of(rp.ID); v.Outcome == retention.KeptAsAncestor {
			entry.RetentionPreserved = true
			entry.RetentionPreservedFor = v.Dependents
		}
		annotated = append(annotated, entry)
	}

	return annotated, nil
}

// RestorePointChainHealth reports the recorded parent chain without accessing storage.
func RestorePointChainHealth(point db.RestorePoint, byID map[int64]db.RestorePoint, linksTruncated bool) (status string, depth int, warning string) {
	status, depth, missingID, warning, _ := restorePointChainState(point, byID)
	if point.UnavailableReason != "" {
		return "unavailable", depth, point.UnavailableReason
	}
	if linksTruncated && missingID > 0 {
		if _, loaded := byID[missingID]; !loaded {
			return "unknown", depth, "The catalog reached its Backup Chain limit."
		}
	}
	return status, depth, warning
}

func restorePointChainState(rp db.RestorePoint, byID map[int64]db.RestorePoint) (string, int, int64, string, *db.RestorePoint) {
	if rp.ParentRestorePointID <= 0 {
		return "standalone", 1, 0, "", &rp
	}

	depth := 1
	current := rp
	seen := map[int64]struct{}{rp.ID: {}}
	for current.ParentRestorePointID > 0 {
		depth++
		parentID := current.ParentRestorePointID
		if _, ok := seen[parentID]; ok {
			return "broken", depth, parentID, fmt.Sprintf("Restore chain loops back to restore point #%d.", parentID), nil
		}
		parent, ok := byID[parentID]
		if !ok {
			return "broken", depth, parentID, fmt.Sprintf("Parent restore point #%d is missing. Restore from this point will fail until the chain is repaired.", parentID), nil
		}
		seen[parentID] = struct{}{}
		current = parent
	}

	return "healthy", depth, 0, "", &current
}
