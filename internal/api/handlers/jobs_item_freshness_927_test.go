package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// Restore wizard step 1 shows each item's newest Restore Point, whether it
// passed Verification, and whether it is older than its schedule (#927).

type freshness struct {
	CreatedAt string `json:"created_at"`
	Verified  bool   `json:"verified"`
	OutOfDate bool   `json:"out_of_date"`
}

type freshnessItem struct {
	ItemName           string     `json:"item_name"`
	ItemType           string     `json:"item_type"`
	LatestRestorePoint *freshness `json:"latest_restore_point"`
}

type freshnessJob struct {
	ID              int64            `json:"id"`
	Items           []freshnessItem  `json:"items"`
	HistoricalItems []map[string]any `json:"historical_items"`
}

func listFreshness(t *testing.T, h *JobHandler, url string) map[int64]map[string]*freshness {
	t.Helper()
	w := httptest.NewRecorder()
	h.List(w, newReq(http.MethodGet, url, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; body: %s", w.Code, w.Body.String())
	}
	var jobs []freshnessJob
	if err := json.Unmarshal(w.Body.Bytes(), &jobs); err != nil {
		t.Fatalf("decode %s: %v", w.Body.String(), err)
	}
	out := map[int64]map[string]*freshness{}
	for _, job := range jobs {
		out[job.ID] = map[string]*freshness{}
		for _, item := range job.Items {
			out[job.ID][item.ItemName] = item.LatestRestorePoint
		}
		for _, hist := range job.HistoricalItems {
			if _, has := hist["latest_restore_point"]; has {
				t.Errorf("historical item %v carries latest_restore_point", hist["item_name"])
			}
		}
	}
	return out
}

// fixedNow pins the handler's clock, so freshness never depends on how long
// the test takes, and returns the pinned time.
func fixedNow(h *JobHandler) time.Time {
	now := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return now }
	return now
}

func agePoint(t *testing.T, d *db.DB, rpID int64, at time.Time) {
	t.Helper()
	if _, err := d.Exec(`UPDATE restore_points SET created_at = ? WHERE id = ?`, at.UTC(), rpID); err != nil {
		t.Fatalf("age point: %v", err)
	}
}

func TestJobList_ItemsReportNewestRestorePoint(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	now := fixedNow(h)

	// Job A runs hourly.
	jobA := seedJob(t, d)
	for _, name := range []string{"fresh", "stale", "rechecked", "pending", "shared"} {
		seedJobItem(t, d, jobA, "container", name)
	}
	old := seedHistoricalPoint(t, d, jobA, `{"item_sizes":{"stale":1,"rechecked":1,"shared":1},"verified":true}`)
	agePoint(t, d, old, now.Add(-72*time.Hour))
	recent := seedHistoricalPoint(t, d, jobA, `{"item_sizes":{"fresh":1},"verified":true}`)
	agePoint(t, d, recent, now.Add(-time.Hour))
	// A newer point without Verification wins over the older verified one.
	unverified := seedHistoricalPoint(t, d, jobA, `{"item_sizes":{"rechecked":1}}`)
	agePoint(t, d, unverified, now.Add(-30*time.Minute))
	// A point removed from the job still shows only as a historical item.
	gone := seedHistoricalPoint(t, d, jobA, `{"item_sizes":{"gone":1},"item_types":{"gone":"container"}}`)
	agePoint(t, d, gone, now.Add(-2*time.Hour))

	// Job B backs "shared" up recently, so it is not out of date anywhere.
	jobB := seedJob(t, d)
	seedJobItem(t, d, jobB, "container", "shared")
	sharedB := seedHistoricalPoint(t, d, jobB, `{"item_sizes":{"shared":1}}`)
	agePoint(t, d, sharedB, now.Add(-10*time.Minute))

	if got := listFreshness(t, h, "/api/v1/jobs?details=true"); got[jobA]["fresh"] != nil {
		t.Fatalf("latest_restore_point listed without history=true: %+v", got[jobA]["fresh"])
	}

	got := listFreshness(t, h, "/api/v1/jobs?details=true&history=true")
	want := map[string]freshness{
		"fresh":     {CreatedAt: now.Add(-time.Hour).Format(time.RFC3339), Verified: true},
		"stale":     {CreatedAt: now.Add(-72 * time.Hour).Format(time.RFC3339), Verified: true, OutOfDate: true},
		"rechecked": {CreatedAt: now.Add(-30 * time.Minute).Format(time.RFC3339)},
		"shared":    {CreatedAt: now.Add(-72 * time.Hour).Format(time.RFC3339), Verified: true},
	}
	for name, w := range want {
		g := got[jobA][name]
		if g == nil || *g != w {
			t.Errorf("job A %s latest_restore_point = %+v, want %+v", name, g, w)
		}
	}
	if g := got[jobA]["pending"]; g != nil {
		t.Errorf("pending item latest_restore_point = %+v, want none", g)
	}
	if g := got[jobB]["shared"]; g == nil || g.OutOfDate || g.Verified || g.CreatedAt != now.Add(-10*time.Minute).Format(time.RFC3339) {
		t.Errorf("job B shared latest_restore_point = %+v", g)
	}
}

// A Restore Point recorded before per-item membership counts for every item
// in its job, the same rule the protection summary uses.
func TestJobList_UnknownMembershipCountsForEveryItem(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)
	seedJobItem(t, d, jobID, "container", "plex")
	now := fixedNow(h)
	agePoint(t, d, seedHistoricalPoint(t, d, jobID, `{}`), now.Add(-time.Hour))
	// An imported legacy point is skipped, as in the protection summary.
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "success", BackupType: "full"})
	if err != nil {
		t.Fatalf("CreateJobRun: %v", err)
	}
	legacy, err := d.CreateRestorePoint(db.RestorePoint{
		JobRunID: runID, JobID: jobID, BackupType: "full", StoragePath: "legacy-" + nextUnique(),
		Metadata: `{"item_sizes":{"plex":1},"verified":true}`, LegacySource: "appdata_backup", LegacySetID: 1,
	})
	if err != nil {
		t.Fatalf("CreateRestorePoint: %v", err)
	}
	agePoint(t, d, legacy, now)

	got := listFreshness(t, h, "/api/v1/jobs?details=true&history=true")
	if g := got[jobID]["plex"]; g == nil || g.Verified || g.OutOfDate || g.CreatedAt != now.Add(-time.Hour).Format(time.RFC3339) {
		t.Fatalf("plex latest_restore_point = %+v", g)
	}
}

// A container and a folder with the same name in one Job each get the newest
// Restore Point that recorded their own type.
func TestJobList_SameNameItemsKeyedByType(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	now := fixedNow(h)
	jobID := seedJob(t, d)
	seedJobItem(t, d, jobID, "container", "plex")
	seedJobItem(t, d, jobID, "folder", "plex")
	container := seedHistoricalPoint(t, d, jobID, `{"item_sizes":{"plex":1},"item_types":{"plex":"container"},"verified":true}`)
	agePoint(t, d, container, now.Add(-2*time.Hour))
	folder := seedHistoricalPoint(t, d, jobID, `{"item_sizes":{"plex":1},"item_types":{"plex":"folder"}}`)
	agePoint(t, d, folder, now.Add(-time.Hour))

	w := httptest.NewRecorder()
	h.List(w, newReq(http.MethodGet, "/api/v1/jobs?details=true&history=true", nil))
	var jobs []freshnessJob
	if err := json.Unmarshal(w.Body.Bytes(), &jobs); err != nil {
		t.Fatalf("decode %s: %v", w.Body.String(), err)
	}
	got := map[string]*freshness{}
	for _, job := range jobs {
		for _, item := range job.Items {
			got[item.ItemType] = item.LatestRestorePoint
		}
	}
	want := map[string]freshness{
		"container": {CreatedAt: now.Add(-2 * time.Hour).Format(time.RFC3339), Verified: true},
		"folder":    {CreatedAt: now.Add(-time.Hour).Format(time.RFC3339)},
	}
	for typ, w := range want {
		if g := got[typ]; g == nil || *g != w {
			t.Errorf("%s plex latest_restore_point = %+v, want %+v", typ, g, w)
		}
	}
}
