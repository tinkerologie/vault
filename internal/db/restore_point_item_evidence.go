package db

import (
	"context"
	"fmt"
	"strings"
)

// inferableItemTypes are the Backup Item types an inferred type may take: the
// types the runner can restore. A recorded type is trusted as written; an
// inferred one must also name a type the restore path knows.
var inferableItemTypes = map[string]bool{
	"container": true,
	"vm":        true,
	"folder":    true,
	"plugin":    true,
	"zfs":       true,
}

// runLogEvidenceBatch bounds the run IDs in one evidence query, well below
// SQLite's host-parameter limit.
const runLogEvidenceBatch = 500

// ResolveItemTypesContext returns, for each of points (keyed by Restore Point
// ID), the type of every item it records: the types from RecordedItemTypes,
// plus a type for each member that point holds without one (#835).
//
// Older deduplicated points list their members in item_manifests/item_sizes
// but record no type. Such a member gets a type only from reliable evidence:
// the type another of points records for the same name, and the type the
// backup run that produced the point logged for that item. All the evidence
// must agree on one known type; conflicting or missing evidence leaves the
// member out, so a type is never guessed. points should be every retained
// point of one job, because each is evidence for the others.
func (d *DB) ResolveItemTypesContext(ctx context.Context, points []RestorePoint) (map[int64]map[string]string, error) {
	resolved := make(map[int64]map[string]string, len(points))
	recordedByName := map[string]map[string]bool{}
	untyped := map[int64][]string{}
	var runIDs []int64
	for _, point := range points {
		recorded := point.RecordedItemTypes()
		resolved[point.ID] = recorded
		for name, kind := range recorded {
			if recordedByName[name] == nil {
				recordedByName[name] = map[string]bool{}
			}
			recordedByName[name][kind] = true
		}
		members, known := point.BackedUpItems()
		if !known {
			continue
		}
		for name := range members {
			if _, typed := recorded[name]; !typed {
				untyped[point.ID] = append(untyped[point.ID], name)
			}
		}
		if len(untyped[point.ID]) > 0 && point.JobRunID > 0 {
			runIDs = append(runIDs, point.JobRunID)
		}
	}
	if len(untyped) == 0 {
		return resolved, nil
	}

	logged, err := d.runLoggedItemTypes(ctx, runIDs)
	if err != nil {
		return nil, err
	}
	for _, point := range points {
		for _, name := range untyped[point.ID] {
			evidence := map[string]bool{}
			for kind := range recordedByName[name] {
				evidence[kind] = true
			}
			for kind := range logged[point.JobRunID][name] {
				evidence[kind] = true
			}
			if len(evidence) != 1 {
				continue
			}
			for kind := range evidence {
				if inferableItemTypes[kind] {
					resolved[point.ID][name] = kind
				}
			}
		}
	}
	return resolved, nil
}

// ResolvePointItemTypesContext returns the recorded and resolved item types of
// one Restore Point, using every retained point of its job as evidence (see
// ResolveItemTypesContext).
func (d *DB) ResolvePointItemTypesContext(ctx context.Context, point RestorePoint) (map[string]string, error) {
	points, err := d.ListRestorePointsContext(ctx, point.JobID)
	if err != nil {
		return nil, fmt.Errorf("listing restore points for job %d: %w", point.JobID, err)
	}
	included := false
	for _, p := range points {
		if p.ID == point.ID {
			included = true
			break
		}
	}
	if !included {
		points = append(points, point)
	}
	resolved, err := d.ResolveItemTypesContext(ctx, points)
	if err != nil {
		return nil, err
	}
	return resolved[point.ID], nil
}

// runLoggedItemTypes returns, per run, the item types its structured run log
// entries recorded for each item name. The runner logs item_name and
// item_type together for every item it backs up.
func (d *DB) runLoggedItemTypes(ctx context.Context, runIDs []int64) (map[int64]map[string]map[string]bool, error) {
	out := map[int64]map[string]map[string]bool{}
	for start := 0; start < len(runIDs); start += runLogEvidenceBatch {
		batch := runIDs[start:min(start+runLogEvidenceBatch, len(runIDs))]
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		// #nosec G202 -- only "?" placeholders are concatenated; values are bound.
		query := `SELECT run_id, name, kind FROM (
				SELECT run_id,
					json_extract(data, '$.item_name') AS name,
					json_extract(data, '$.item_type') AS kind
				FROM run_log_entries
				WHERE run_id IN (?` + strings.Repeat(",?", len(batch)-1) + `)
					AND json_valid(data)
					AND json_type(data, '$.item_name') = 'text'
					AND json_type(data, '$.item_type') = 'text'
			) GROUP BY run_id, name, kind`
		rows, err := d.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("reading logged item types: %w", err)
		}
		for rows.Next() {
			var runID int64
			var name, kind string
			if err := rows.Scan(&runID, &name, &kind); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scanning logged item type: %w", err)
			}
			if name == "" || kind == "" {
				continue
			}
			if out[runID] == nil {
				out[runID] = map[string]map[string]bool{}
			}
			if out[runID][name] == nil {
				out[runID][name] = map[string]bool{}
			}
			out[runID][name][kind] = true
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, fmt.Errorf("reading logged item types: %w", err)
		}
	}
	return out, nil
}
