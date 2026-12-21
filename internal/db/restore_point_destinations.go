package db

import (
	"context"
	"fmt"
)

// CountJobRestorePointsByDestination returns, per Destination, how many of the
// Job's Restore Points are stored there (#857). Each point counts on the
// Destination it records, falling back to the Job's Primary for older rows.
func (d *DB) CountJobRestorePointsByDestination(ctx context.Context, jobID int64) (map[int64]int, error) {
	rows, err := d.QueryContext(ctx, `
		SELECT COALESCE(NULLIF(rp.storage_dest_id, 0), j.storage_dest_id, 0) AS dest_id, COUNT(*)
		FROM restore_points rp
		JOIN jobs j ON j.id = rp.job_id
		WHERE rp.job_id = ?
		GROUP BY dest_id
		HAVING dest_id > 0`, jobID)
	if err != nil {
		return nil, fmt.Errorf("counting restore points of job %d by destination: %w", jobID, err)
	}
	defer rows.Close()
	counts := map[int64]int{}
	for rows.Next() {
		var destID int64
		var n int
		if err := rows.Scan(&destID, &n); err != nil {
			return nil, fmt.Errorf("scanning restore point count of job %d: %w", jobID, err)
		}
		counts[destID] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading restore point counts of job %d: %w", jobID, err)
	}
	return counts, nil
}
