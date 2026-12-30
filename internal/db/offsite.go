package db

import (
	"context"
	"fmt"
)

// CountRetainedRestorePointsByDestination returns, per storage destination,
// how many retained Restore Points this server's own Jobs hold there (#785, #803).
// Imported history (ADR 0011) and replicated Jobs, which hold another
// server's backups, are left out: neither is this server's current backup. A
// point whose backup was not found is left out too, and one imported from PBS
// (see RestorePoint.CountsAsBackup).
// Counts both Primary and Secondary Destination copies via
// COALESCE(NULLIF(rp.storage_dest_id, 0), j.storage_dest_id).
func (d *DB) CountRetainedRestorePointsByDestination(ctx context.Context) (map[int64]int, error) {
	rows, err := d.QueryContext(ctx, `
		SELECT COALESCE(NULLIF(rp.storage_dest_id, 0), j.storage_dest_id) AS dest_id, COUNT(*)
		FROM restore_points rp
		JOIN jobs j ON j.id = rp.job_id
		WHERE COALESCE(NULLIF(rp.storage_dest_id, 0), j.storage_dest_id) IS NOT NULL
		  AND COALESCE(NULLIF(rp.storage_dest_id, 0), j.storage_dest_id) > 0
		  AND COALESCE(j.job_kind, 'standard') <> ?
		  AND COALESCE(j.source_id, 0) = 0
		  AND COALESCE(rp.legacy_source, '') = ''
		  AND COALESCE(rp.legacy_set_id, 0) = 0
		  AND rp.unavailable_reason = ''
		  AND CASE WHEN rp.storage_path = '' AND json_valid(rp.metadata)
		      THEN COALESCE(json_extract(rp.metadata, '$.imported'), 0) ELSE 0 END = 0
		GROUP BY dest_id`, JobKindLegacyHistory)
	if err != nil {
		return nil, fmt.Errorf("counting restore points by destination: %w", err)
	}
	defer rows.Close()
	counts := map[int64]int{}
	for rows.Next() {
		var destID int64
		var n int
		if err := rows.Scan(&destID, &n); err != nil {
			return nil, fmt.Errorf("scanning restore point count: %w", err)
		}
		counts[destID] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading restore point counts: %w", err)
	}
	return counts, nil
}
