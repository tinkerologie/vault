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

// runLogEvidenceBatch bounds the run IDs, and separately the item names, in
// one evidence query, well below SQLite's host-parameter limit.
const runLogEvidenceBatch = 500

// ResolveItemTypesContext returns, for each of points (keyed by Restore Point
// ID), the type of every item it records: the types from RecordedItemTypes,
// plus a type for each member that point holds without one (#835).
//
// Older deduplicated points list their members in item_manifests/item_sizes
// but record no type. Such a member gets a type only from reliable evidence,
// pooled across points: the types any of points records for the name, and
// the types the backup runs that produced the untyped points logged for it.
// All of that evidence must agree on one known type, so a name reused for a
// different kind of item is left out of every point rather than resolved
// differently per point; missing evidence leaves it out too. A type is never
// guessed. points should be every retained point of one job, because each is
// evidence for the others.
//
// resolvable limits which untyped names are resolved, such as the names no
// longer in the job; nil resolves every untyped member. When nothing is left
// to resolve the run logs are not read.
func (d *DB) ResolveItemTypesContext(ctx context.Context, points []RestorePoint, resolvable func(name string) bool) (map[int64]map[string]string, error) {
	resolved := make(map[int64]map[string]string, len(points))
	evidence := map[string]map[string]bool{}
	addEvidence := func(name, kind string) {
		if evidence[name] == nil {
			evidence[name] = map[string]bool{}
		}
		evidence[name][kind] = true
	}
	untyped := map[int64][]string{}
	untypedNames := map[string]bool{}
	var runIDs []int64
	for _, point := range points {
		recorded := point.RecordedItemTypes()
		resolved[point.ID] = recorded
		for name, kind := range recorded {
			addEvidence(name, kind)
		}
		members, known := point.BackedUpItems()
		if !known {
			continue
		}
		for name := range members {
			if _, typed := recorded[name]; typed || (resolvable != nil && !resolvable(name)) {
				continue
			}
			untyped[point.ID] = append(untyped[point.ID], name)
			untypedNames[name] = true
		}
		if len(untyped[point.ID]) > 0 && point.JobRunID > 0 {
			runIDs = append(runIDs, point.JobRunID)
		}
	}
	if len(untyped) == 0 {
		return resolved, nil
	}

	names := make([]string, 0, len(untypedNames))
	for name := range untypedNames {
		names = append(names, name)
	}
	if err := d.runLoggedItemTypes(ctx, runIDs, names, addEvidence); err != nil {
		return nil, err
	}
	for _, point := range points {
		for _, name := range untyped[point.ID] {
			if len(evidence[name]) != 1 {
				continue
			}
			for kind := range evidence[name] {
				if inferableItemTypes[kind] {
					resolved[point.ID][name] = kind
				}
			}
		}
	}
	return resolved, nil
}

// ResolvePointItemTypesContext returns the recorded item types of one Restore
// Point, plus a resolved type for each of names it holds without one, using
// every retained point of its job as evidence (see ResolveItemTypesContext).
func (d *DB) ResolvePointItemTypesContext(ctx context.Context, point RestorePoint, names []string) (map[string]string, error) {
	wanted := make(map[string]bool, len(names))
	for _, name := range names {
		wanted[name] = true
	}
	recorded := point.RecordedItemTypes()
	members, known := point.BackedUpItems()
	pending := false
	for name := range wanted {
		if _, member := members[name]; known && member && recorded[name] == "" {
			pending = true
			break
		}
	}
	if !pending {
		return recorded, nil
	}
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
	resolved, err := d.ResolveItemTypesContext(ctx, points, func(name string) bool { return wanted[name] })
	if err != nil {
		return nil, err
	}
	return resolved[point.ID], nil
}

// runLoggedItemTypes reports to add each item type the structured run logs
// of runIDs recorded for one of names. The runner logs item_name and
// item_type together for every item it backs up.
func (d *DB) runLoggedItemTypes(ctx context.Context, runIDs []int64, names []string, add func(name, kind string)) error {
	for runStart := 0; runStart < len(runIDs); runStart += runLogEvidenceBatch {
		runs := runIDs[runStart:min(runStart+runLogEvidenceBatch, len(runIDs))]
		for nameStart := 0; nameStart < len(names); nameStart += runLogEvidenceBatch {
			batch := names[nameStart:min(nameStart+runLogEvidenceBatch, len(names))]
			if err := d.runLoggedItemTypesBatch(ctx, runs, batch, add); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *DB) runLoggedItemTypesBatch(ctx context.Context, runIDs []int64, names []string, add func(name, kind string)) error {
	args := make([]any, 0, len(runIDs)+len(names))
	for _, id := range runIDs {
		args = append(args, id)
	}
	for _, name := range names {
		args = append(args, name)
	}
	// #nosec G202 -- only "?" placeholders are concatenated; values are bound.
	query := `SELECT DISTINCT name, kind FROM (
			SELECT json_extract(data, '$.item_name') AS name,
				json_extract(data, '$.item_type') AS kind
			FROM run_log_entries
			WHERE run_id IN (?` + strings.Repeat(",?", len(runIDs)-1) + `)
				AND json_valid(data)
				AND json_type(data, '$.item_name') = 'text'
				AND json_type(data, '$.item_type') = 'text'
		) WHERE name IN (?` + strings.Repeat(",?", len(names)-1) + `)`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("reading logged item types: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			return fmt.Errorf("scanning logged item type: %w", err)
		}
		if kind != "" {
			add(name, kind)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading logged item types: %w", err)
	}
	return nil
}
