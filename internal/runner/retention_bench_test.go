package runner

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// benchmarkJob saves a Job whose policy keeps everything, with points Restore
// Points in Backup Chains of chain steps, each recording 30 items.
func benchmarkJob(b *testing.B, points, chain int) (*Runner, *db.DB, db.StorageDestination, db.Job) {
	b.Helper()
	prev := log.Writer()
	log.SetOutput(io.Discard)
	b.Cleanup(func() { log.SetOutput(prev) })
	r, d, _ := setupTestRunner(b)
	dest := createLocalDestWithMode(b, d, "bench", b.TempDir(), false)
	jobID, err := d.CreateJob(db.Job{Name: "bench", StorageDestID: dest.ID, RetentionCount: points})
	if err != nil {
		b.Fatal(err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "completed", BackupType: "full"})
	if err != nil {
		b.Fatal(err)
	}
	sizes, types, sums := map[string]int64{}, map[string]string{}, map[string]map[string]string{}
	for i := range 30 {
		name := fmt.Sprintf("container-%02d", i)
		sizes[name], types[name] = 1<<30, "container"
		sums[name] = map[string]string{"image.tar.zst": strings.Repeat("ab", 32), "volume_0.tar.zst": strings.Repeat("cd", 32)}
	}
	meta, err := json.Marshal(map[string]any{"item_sizes": sizes, "item_types": types, "checksums": sums})
	if err != nil {
		b.Fatal(err)
	}
	tx, err := d.Begin()
	if err != nil {
		b.Fatal(err)
	}
	start := time.Now().AddDate(0, 0, -points)
	for i := range points {
		parent, kind := int64(0), "full"
		if i%chain != 0 {
			parent, kind = int64(i), "incremental" // IDs start at 1
		}
		if _, err := tx.Exec(`INSERT INTO restore_points (id, job_run_id, job_id, storage_dest_id, backup_type, storage_path, metadata, size_bytes, parent_restore_point_id, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, ?)`,
			i+1, runID, jobID, dest.ID, kind, fmt.Sprintf("bench/%d", i), string(meta), parent, start.AddDate(0, 0, i).UTC().Format(time.DateTime)); err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	job, err := d.GetJob(jobID)
	if err != nil {
		b.Fatal(err)
	}
	return r, d, dest, job
}

// BenchmarkRetentionSweep measures a sweep that finds nothing to delete, which
// is what most Backup Runs do.
func BenchmarkRetentionSweep(b *testing.B) {
	for _, chain := range []int{1, 30, 5000} {
		b.Run(fmt.Sprintf("5000 points, chains of %d", chain), func(b *testing.B) {
			r, _, dest, job := benchmarkJob(b, 5000, chain)
			b.ReportAllocs()
			for b.Loop() {
				r.enforceRetention(b.Context(), dest, job, 0)
			}
		})
	}
}

// BenchmarkAnnotateRestorePoints measures what the Restore Point list adds.
func BenchmarkAnnotateRestorePoints(b *testing.B) {
	for _, chain := range []int{30, 5000} {
		b.Run(fmt.Sprintf("5000 points, chains of %d", chain), func(b *testing.B) {
			_, d, _, job := benchmarkJob(b, 5000, chain)
			points, err := d.ListRestorePoints(job.ID)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := AnnotateRestorePoints(b.Context(), d, job, points); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
