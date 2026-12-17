package runner

import (
	"fmt"
	"sort"
	"time"

	"github.com/tinkerologie/vault/internal/db"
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

// AnnotateRestorePoints enriches restore points with chain-health information
// and retention hints without changing their existing API shape.
func AnnotateRestorePoints(job db.Job, points []db.RestorePoint) []AnnotatedRestorePoint {
	return annotateRestorePoints(job, points, time.Now())
}

func annotateRestorePoints(job db.Job, points []db.RestorePoint, now time.Time) []AnnotatedRestorePoint {
	sorted := sortRestorePointsNewest(points)

	// Retention runs independently per (Job, Destination), applying either the
	// Job's policy (Primary or inheriting Secondary) or a Secondary's override.
	overrideByDest := make(map[int64]db.JobDestination, len(job.SecondaryDestinations))
	for _, sd := range job.SecondaryDestinations {
		overrideByDest[sd.StorageDestID] = sd
	}
	byDest := make(map[int64][]db.RestorePoint)
	for _, rp := range sorted {
		destID := db.EffectiveStorageDestID(rp, job)
		byDest[destID] = append(byDest[destID], rp)
	}
	directKeep := make(map[int64]struct{}, len(sorted))
	protected := make(map[int64]struct{}, len(sorted))
	dependencyCounts := make(map[int64]int)
	for destID, group := range byDest {
		var (
			groupDirect    map[int64]struct{}
			groupProtected map[int64]struct{}
		)
		ltr, keepCount, keepDays := effectiveRetentionForDest(job, destID, overrideByDest)
		if ltr.IsActive() {
			groupDirect = ltrDirectlyKept(group, ltr, time.Local)
			groupProtected = ltrProtectedRestorePointIDs(group, ltr, time.Local)
		} else {
			groupDirect = directlyKeptRestorePointIDs(group, keepCount, keepDays, now)
			groupProtected = protectedRestorePointIDs(group, keepCount, keepDays, now)
		}
		for id := range groupDirect {
			directKeep[id] = struct{}{}
		}
		for id := range groupProtected {
			protected[id] = struct{}{}
		}
		for id, cnt := range retainedDependencyCounts(group, groupDirect) {
			dependencyCounts[id] += cnt
		}
	}
	byID := make(map[int64]db.RestorePoint, len(sorted))
	for _, rp := range sorted {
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
		if _, isProtected := protected[rp.ID]; isProtected {
			if _, isDirectKeep := directKeep[rp.ID]; !isDirectKeep && dependencyCounts[rp.ID] > 0 {
				entry.RetentionPreserved = true
				entry.RetentionPreservedFor = dependencyCounts[rp.ID]
			}
		}
		annotated = append(annotated, entry)
	}

	return annotated
}

// effectiveRetentionForDest returns the LTR policy or count/days retention
// effective for (job, destID): Primary and inheriting Secondaries use the Job's
// policy; a Secondary with inherit_retention == false uses its own overrides.
func effectiveRetentionForDest(job db.Job, destID int64, overrides map[int64]db.JobDestination) (LTRPolicy, int, int) {
	if sd, ok := overrides[destID]; ok && !sd.InheritRetention {
		ltr := LTRPolicy{
			KeepLatest:  sd.KeepLatest,
			KeepDaily:   sd.KeepDaily,
			KeepWeekly:  sd.KeepWeekly,
			KeepMonthly: sd.KeepMonthly,
			KeepYearly:  sd.KeepYearly,
		}
		return ltr, sd.RetentionCount, sd.RetentionDays
	}
	return ltrPolicyFromJob(job), job.RetentionCount, job.RetentionDays
}

func sortRestorePointsNewest(points []db.RestorePoint) []db.RestorePoint {
	sorted := make([]db.RestorePoint, len(points))
	copy(sorted, points)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].CreatedAt.Equal(sorted[j].CreatedAt) {
			return sorted[i].ID > sorted[j].ID
		}
		return sorted[i].CreatedAt.After(sorted[j].CreatedAt)
	})
	return sorted
}

func directlyKeptRestorePointIDs(points []db.RestorePoint, keepCount, keepDays int, now time.Time) map[int64]struct{} {
	candidates := points
	if keepCount > 0 && keepCount < len(candidates) {
		candidates = candidates[:keepCount]
	}
	if keepDays > 0 {
		cutoff := now.AddDate(0, 0, -keepDays)
		filtered := make([]db.RestorePoint, 0, len(candidates))
		for _, rp := range candidates {
			if !rp.CreatedAt.Before(cutoff) {
				filtered = append(filtered, rp)
			}
		}
		candidates = filtered
	}

	kept := make(map[int64]struct{}, len(candidates))
	for _, rp := range candidates {
		kept[rp.ID] = struct{}{}
	}
	return kept
}

func retainedDependencyCounts(points []db.RestorePoint, directKeep map[int64]struct{}) map[int64]int {
	byID := make(map[int64]db.RestorePoint, len(points))
	for _, rp := range points {
		byID[rp.ID] = rp
	}

	counts := make(map[int64]int)
	for _, rp := range points {
		if _, keep := directKeep[rp.ID]; !keep {
			continue
		}
		current := rp
		seen := map[int64]struct{}{rp.ID: {}}
		for current.ParentRestorePointID > 0 {
			parentID := current.ParentRestorePointID
			if _, ok := seen[parentID]; ok {
				break
			}
			parent, ok := byID[parentID]
			if !ok {
				break
			}
			counts[parent.ID]++
			seen[parent.ID] = struct{}{}
			current = parent
		}
	}

	return counts
}

// RestorePointChainHealth reports the recorded parent chain without accessing storage.
func RestorePointChainHealth(point db.RestorePoint, byID map[int64]db.RestorePoint, linksTruncated bool) (status string, depth int, warning string) {
	status, depth, missingID, warning, _ := restorePointChainState(point, byID)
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
