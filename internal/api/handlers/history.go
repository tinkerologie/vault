package handlers

import (
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// HistoryHandler serves job run history endpoints.
type HistoryHandler struct {
	db *db.DB
}

// NewHistoryHandler creates a new HistoryHandler.
func NewHistoryHandler(database *db.DB) *HistoryHandler {
	return &HistoryHandler{db: database}
}

// List returns a single bounded collection, newest first: the newest runs of
// every job (limit_per_job, the default), or the newest runs on the server
// whichever jobs they belong to (limit).
//
//	GET /api/v1/history?limit_per_job=200
//	GET /api/v1/history?limit=50
func (h *HistoryHandler) List(w http.ResponseWriter, r *http.Request) {
	const maxLimit = 1000
	q := r.URL.Query()
	name, limit := "limit_per_job", 200
	acrossJobs := q.Get("limit") != ""
	if acrossJobs {
		if q.Get("limit_per_job") != "" {
			respondError(w, http.StatusBadRequest, "use either limit or limit_per_job, not both")
			return
		}
		name = "limit"
	}
	if raw := q.Get(name); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 {
			respondError(w, http.StatusBadRequest, name+" must be a positive integer")
			return
		}
		limit = min(parsed, maxLimit)
	}
	var runs []db.JobRun
	var err error
	if acrossJobs {
		runs, err = h.db.ListRecentRuns(limit)
	} else {
		runs, err = h.db.ListJobRuns(r.Context(), limit)
	}
	if err != nil {
		respondInternalError(w, err)
		return
	}
	if runs == nil {
		runs = []db.JobRun{}
	}
	respondJSON(w, http.StatusOK, runs)
}

// Purge deletes all job run history records.
//
//	DELETE /api/v1/history
func (h *HistoryHandler) Purge(w http.ResponseWriter, _ *http.Request) {
	count, err := h.db.PurgeJobRuns()
	if err != nil {
		log.Printf("ERROR purging job runs: %v", err)
		respondError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	h.db.LogActivity("info", "system", "Job run history purged", fmt.Sprintf(`{"deleted_count":%d}`, count))
	w.WriteHeader(http.StatusNoContent)
}

// trendRun is one completed run reduced to what the trend needs.
type trendRun struct {
	Start           time.Time
	Size            int64
	Category        string
	DurationSeconds float64
}

// trendBucket is one chart bar.
type trendBucket struct {
	Start              time.Time        `json:"start"`
	TotalBytes         int64            `json:"total_bytes,omitempty"`
	Categories         map[string]int64 `json:"categories,omitempty"`
	AvgDurationSeconds float64          `json:"avg_duration_seconds,omitempty"`
	RunCount           int              `json:"run_count,omitempty"`
}

// trendRunPoint is one Backup Run of metric=runs.
type trendRunPoint struct {
	Start      time.Time `json:"start"`
	JobID      int64     `json:"job_id"`
	Status     string    `json:"status"`
	TotalBytes int64     `json:"total_bytes"`
}

// periodToWindow maps a period to (lookback duration, bucket granularity).
func periodToWindow(period string) (time.Duration, string, bool) {
	switch period {
	case "7d":
		return 7 * 24 * time.Hour, "run", true
	case "5w":
		// Today and the 35 days before it: five calendar weeks in any time zone,
		// also when the clocks changed in between.
		return 36 * 24 * time.Hour, "day", true
	case "30d":
		return 30 * 24 * time.Hour, "day", true
	case "90d":
		return 90 * 24 * time.Hour, "day", true
	case "6m":
		return 182 * 24 * time.Hour, "week", true
	case "1y":
		return 365 * 24 * time.Hour, "week", true
	default:
		return 0, "", false
	}
}

// bucketKey returns the UTC bucket-start for a run time at the given granularity.
func bucketKey(t time.Time, bucket string) time.Time {
	u := t.UTC()
	switch bucket {
	case "day":
		return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
	case "week":
		offset := (int(u.Weekday()) + 6) % 7 // snap back to Monday
		d := time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
		return d.AddDate(0, 0, -offset)
	default: // "run"
		return u
	}
}

// bucketTrend groups runs (any order) into ordered buckets summed by category.
func bucketTrend(runs []trendRun, bucket string) []trendBucket {
	out := []trendBucket{}
	if len(runs) == 0 {
		return out
	}
	index := map[int64]int{} // bucket-start unix -> position in out
	for _, r := range runs {
		key := bucketKey(r.Start, bucket)
		k := key.Unix()
		pos, ok := index[k]
		if !ok {
			pos = len(out)
			index[k] = pos
			out = append(out, trendBucket{Start: key, Categories: map[string]int64{}})
		}
		out[pos].TotalBytes += r.Size
		cat := r.Category
		if cat == "" {
			cat = "other"
		}
		out[pos].Categories[cat] += r.Size
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start.Before(out[j].Start) })
	return out
}

// bucketDurationTrend groups runs into ordered buckets and records the average
// run duration (seconds) and run count for each bucket. Runs with zero or
// negative duration (e.g. imported runs that carry no wall-clock duration)
// are skipped so they do not drag the average down.
func bucketDurationTrend(runs []trendRun, bucket string) []trendBucket {
	type acc struct {
		start time.Time
		sum   float64
		count int
	}
	index := map[int64]int{}
	accs := []acc{}
	for _, r := range runs {
		if r.DurationSeconds <= 0 {
			continue
		}
		key := bucketKey(r.Start, bucket)
		k := key.Unix()
		pos, ok := index[k]
		if !ok {
			pos = len(accs)
			index[k] = pos
			accs = append(accs, acc{start: key})
		}
		accs[pos].sum += r.DurationSeconds
		accs[pos].count++
	}
	sort.Slice(accs, func(i, j int) bool { return accs[i].start.Before(accs[j].start) })
	out := make([]trendBucket, len(accs))
	for i, a := range accs {
		out[i] = trendBucket{Start: a.start, AvgDurationSeconds: a.sum / float64(a.count), RunCount: a.count}
	}
	return out
}

// Trend serves GET /api/v1/history/trend?period=7d|5w|30d|90d|6m|1y&metric=size|duration|runs
//
// metric=size (default) buckets total backup bytes per category; metric=duration
// buckets the average run duration in seconds; metric=runs returns one point for
// each Backup Run that made a backup, so a client can group them by local day.
func (h *HistoryHandler) Trend(w http.ResponseWriter, r *http.Request) {
	period := r.URL.Query().Get("period")
	if period == "" {
		period = "30d"
	}
	metric := r.URL.Query().Get("metric")
	if metric == "" {
		metric = "size"
	}
	if metric != "size" && metric != "duration" && metric != "runs" {
		respondError(w, http.StatusBadRequest, "invalid metric (use size|duration|runs)")
		return
	}
	window, bucket, ok := periodToWindow(period)
	if !ok {
		respondError(w, http.StatusBadRequest, "invalid period (use 7d|5w|30d|90d|6m|1y)")
		return
	}
	since := time.Now().Add(-window)

	jobs, err := h.db.ListJobs()
	if err != nil {
		respondInternalError(w, err)
		return
	}
	if metric == "runs" {
		points, err := h.backupRunPoints(jobs, since)
		if err != nil {
			respondInternalError(w, err)
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"period": period, "bucket": "run", "metric": metric, "points": points})
		return
	}
	cat := map[int64]string{}
	for _, j := range jobs {
		items, err := h.db.GetJobItems(j.ID)
		if err != nil {
			log.Printf("trend: listing items for job %d: %v", j.ID, err)
		}
		cat[j.ID] = dominantCategory(items)
	}

	var runs []trendRun
	for _, j := range jobs {
		// Time-filtered in SQL (and without the log payload) so we don't load
		// the full run history into memory just to discard most of it.
		jrs, err := h.db.GetJobRunsSince(j.ID, since)
		if err != nil {
			log.Printf("trend: listing runs for job %d: %v", j.ID, err)
			continue
		}
		for _, run := range jrs {
			if run.Status != "success" && run.Status != "completed" {
				continue
			}
			tr := trendRun{Start: run.StartedAt, Size: run.SizeBytes, Category: cat[j.ID]}
			if run.CompletedAt != nil {
				tr.DurationSeconds = run.CompletedAt.Sub(run.StartedAt).Seconds()
			}
			if metric == "size" {
				if run.SizeBytes <= 0 {
					continue
				}
			} else if tr.DurationSeconds <= 0 {
				continue
			}
			runs = append(runs, tr)
		}
	}

	var points []trendBucket
	if metric == "duration" {
		points = bucketDurationTrend(runs, bucket)
	} else {
		points = bucketTrend(runs, bucket)
	}

	respondJSON(w, http.StatusOK, map[string]any{
		"period": period,
		"bucket": bucket,
		"metric": metric,
		"points": points,
	})
}

// backupRunPoints lists the Backup Runs since a time that made a backup, oldest
// first. A Partial Backup counts, with its status, because part of the data was
// stored. So does a run that found nothing new to store.
func (h *HistoryHandler) backupRunPoints(jobs []db.Job, since time.Time) ([]trendRunPoint, error) {
	points := []trendRunPoint{}
	for _, j := range jobs {
		runs, err := h.db.GetJobRunsSince(j.ID, since)
		if err != nil {
			return nil, err
		}
		for _, run := range runs {
			made := run.Status == "success" || run.Status == "completed" || run.Status == "partial"
			if run.RunType != "backup" || !made {
				continue
			}
			points = append(points, trendRunPoint{Start: run.StartedAt.UTC(), JobID: j.ID, Status: run.Status, TotalBytes: run.SizeBytes})
		}
	}
	sort.Slice(points, func(a, b int) bool { return points[a].Start.Before(points[b].Start) })
	return points, nil
}

// dominantCategory mirrors the frontend SizeChart classification: the job's
// most common item-type category (ties resolve by canonical order).
func dominantCategory(items []db.JobItem) string {
	if len(items) == 0 {
		return "other"
	}
	order := []string{"containers", "vms", "folders", "flash", "other"}
	counts := map[string]int{}
	for _, it := range items {
		counts[classifyItemType(it.ItemType)]++
	}
	best, bestN := "other", -1
	for _, c := range order {
		if counts[c] > bestN {
			bestN = counts[c]
			best = c
		}
	}
	return best
}

func classifyItemType(itemType string) string {
	switch strings.ToLower(itemType) {
	case "container", "docker":
		return "containers"
	case "vm", "libvirt":
		return "vms"
	case "folder", "folders", "file", "files", "path":
		return "folders"
	case "flash", "usb", "boot":
		return "flash"
	default:
		return "other"
	}
}
