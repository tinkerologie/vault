package handlers

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// An item removed from its job stays restorable from the Restore Points that
// hold it (#669): its type comes from the point's metadata, not the job.

func seedHistoricalPoint(t *testing.T, d *db.DB, jobID int64, metadata string) int64 {
	t.Helper()
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "success", BackupType: "full"})
	if err != nil {
		t.Fatalf("CreateJobRun: %v", err)
	}
	rpID, err := d.CreateRestorePoint(db.RestorePoint{
		JobRunID: runID, JobID: jobID, BackupType: "full",
		StoragePath: "historical-" + nextUnique(), Metadata: metadata,
	})
	if err != nil {
		t.Fatalf("CreateRestorePoint: %v", err)
	}
	return rpID
}

func postJSON(t *testing.T, handler http.HandlerFunc, path string, body any, params ...string) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	handler(w, withURLParams(newReq(http.MethodPost, path, raw), params...))
	return w
}

func TestRestorePointContents_RemovedContainerExpandsVolumes(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	dest := seedDedupDest(t, d)
	mID := writeContainerManifest(t, d, dest)
	jobID, err := d.CreateJob(db.Job{Name: "removed-" + nextUnique(), StorageDestID: dest.ID})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	// The container is no longer in the job; only the point records it.
	meta, _ := json.Marshal(map[string]any{
		"item_manifests": map[string]string{"plex": hex.EncodeToString(mID[:])},
		"item_types":     map[string]string{"plex": "container"},
	})
	rpID := seedHistoricalPoint(t, d, jobID, string(meta))

	w := browseContents(t, h, jobID, rpID, "plex")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; body: %s", w.Code, w.Body.String())
	}
	var idx engine.TarIndex
	if err := json.Unmarshal(w.Body.Bytes(), &idx); err != nil {
		t.Fatalf("decode: %v", err)
	}
	paths := map[string]bool{}
	for _, f := range idx.Files {
		paths[f.Path] = true
		if engine.IsSyntheticContainerKey(f.Path) {
			t.Errorf("raw volume entry %q leaked into the listing", f.Path)
		}
	}
	if !paths["/config/settings.yml"] {
		t.Fatalf("volume was not expanded: %v", paths)
	}
}

func TestRestore_RemovedItemResolvesFromRestorePoint(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)
	rpID := seedHistoricalPoint(t, d, jobID, `{"item_sizes":{"plex":10},"item_types":{"plex":"container"}}`)
	path := "/api/v1/jobs/" + strconv.FormatInt(jobID, 10) + "/restore"
	params := []string{"id", strconv.FormatInt(jobID, 10)}

	if w := postJSON(t, h.Restore, path, map[string]any{"restore_point_id": rpID, "items": []string{"ghost"}}, params...); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown item: status = %d; body: %s", w.Code, w.Body.String())
	}
	if w := postJSON(t, h.Restore, path, map[string]any{
		"restore_point_id": rpID, "items": []string{"plex"}, "destination": "/mnt/user/../etc",
	}, params...); w.Code != http.StatusBadRequest {
		t.Fatalf("unsafe destination: status = %d; body: %s", w.Code, w.Body.String())
	}
	if w := postJSON(t, h.Restore, path, map[string]any{"restore_point_id": rpID, "items": []string{"plex"}}, params...); w.Code != http.StatusAccepted {
		t.Fatalf("removed item: status = %d; body: %s", w.Code, w.Body.String())
	}
	h.runner.WaitForBackgroundWork()
}

func TestRestorePointPreflight_RemovedItemResolvesFromRestorePoint(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)
	rpID := seedHistoricalPoint(t, d, jobID, `{"item_sizes":{"plex":10},"item_types":{"plex":"container"}}`)
	path := "/api/v1/jobs/" + strconv.FormatInt(jobID, 10) + "/restore-points/" + strconv.FormatInt(rpID, 10) + "/preflight"
	params := []string{"id", strconv.FormatInt(jobID, 10), "rpid", strconv.FormatInt(rpID, 10)}

	if w := postJSON(t, h.RestorePointPreflight, path, map[string]any{"items": []string{"ghost"}}, params...); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown item: status = %d; body: %s", w.Code, w.Body.String())
	}
	if w := postJSON(t, h.RestorePointPreflight, path, map[string]any{"items": []string{"plex"}}, params...); w.Code != http.StatusOK {
		t.Fatalf("removed item: status = %d; body: %s", w.Code, w.Body.String())
	}
}

func TestJobList_HistoryListsItemsNoLongerInTheJob(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)
	seedJobItem(t, d, jobID, "container", "sonarr")
	seedHistoricalPoint(t, d, jobID, `{"item_sizes":{"plex":10,"sonarr":5},"item_types":{"plex":"container","sonarr":"container"}}`)
	seedHistoricalPoint(t, d, jobID, `{"item_sizes":{"plex":12,"legacy":1,"win":3},"vm_checkpoints":{"win":"cp"},"item_types":{"plex":"container"}}`)

	type listed struct {
		ID              int64 `json:"id"`
		HistoricalItems []struct {
			ItemName      string `json:"item_name"`
			ItemType      string `json:"item_type"`
			RestorePoints int    `json:"restore_points"`
		} `json:"historical_items"`
	}
	read := func(url string) []listed {
		t.Helper()
		w := httptest.NewRecorder()
		h.List(w, newReq(http.MethodGet, url, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; body: %s", w.Code, w.Body.String())
		}
		var jobs []listed
		if err := json.Unmarshal(w.Body.Bytes(), &jobs); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return jobs
	}

	if jobs := read("/api/v1/jobs?details=true"); len(jobs) != 1 || jobs[0].HistoricalItems != nil {
		t.Fatalf("history listed without being asked: %+v", jobs)
	}
	jobs := read("/api/v1/jobs?details=true&history=true")
	if len(jobs) != 1 {
		t.Fatalf("jobs = %+v", jobs)
	}
	got := map[string]string{}
	counts := map[string]int{}
	for _, item := range jobs[0].HistoricalItems {
		got[item.ItemName] = item.ItemType
		counts[item.ItemName] = item.RestorePoints
	}
	// sonarr is still in the job; legacy has no recorded type, so it cannot be restored safely.
	want := map[string]string{"plex": "container", "win": "vm"}
	if len(got) != len(want) || got["plex"] != "container" || got["win"] != "vm" {
		t.Fatalf("historical items = %v, want %v", got, want)
	}
	if counts["plex"] != 2 {
		t.Fatalf("plex restore points = %d, want 2", counts["plex"])
	}
}

// When the job's item and the Restore Point disagree on an item's type, the
// restore is refused: browsing shows the point's recorded type, so restoring
// with the job's type would write data in the wrong layout.
func TestRestore_ItemTypeChangedSinceBackupIsRefused(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)
	seedJobItem(t, d, jobID, "folder", "app")
	rpID := seedHistoricalPoint(t, d, jobID, `{"item_sizes":{"app":10},"item_types":{"app":"container"}}`)
	idStr := strconv.FormatInt(jobID, 10)

	restore := postJSON(t, h.Restore, "/api/v1/jobs/"+idStr+"/restore",
		map[string]any{"restore_point_id": rpID, "items": []string{"app"}}, "id", idStr)
	if restore.Code != http.StatusBadRequest || !strings.Contains(restore.Body.String(), "type changed") {
		t.Fatalf("restore: status = %d; body: %s", restore.Code, restore.Body.String())
	}
	preflight := postJSON(t, h.RestorePointPreflight,
		"/api/v1/jobs/"+idStr+"/restore-points/"+strconv.FormatInt(rpID, 10)+"/preflight",
		map[string]any{"items": []string{"app"}}, "id", idStr, "rpid", strconv.FormatInt(rpID, 10))
	if preflight.Code != http.StatusBadRequest || !strings.Contains(preflight.Body.String(), "type changed") {
		t.Fatalf("preflight: status = %d; body: %s", preflight.Code, preflight.Body.String())
	}
}

func TestResolveNamedRestoreTargets(t *testing.T) {
	t.Parallel()
	point := db.RestorePoint{Metadata: `{"item_types":{"app":"container","plex":"container"}}`}
	untypedPoint := db.RestorePoint{Metadata: `{"item_sizes":{"app":10,"plex":20}}`}
	jobItems := []db.JobItem{{ItemName: "plex", ItemType: "container"}, {ItemName: "share", ItemType: "folder"}}

	got, err := resolveNamedRestoreTargets(jobItems, point, []string{"plex", "share"}, nil, nil)
	if err != nil || len(got) != 2 || got[0].Type != "container" || got[1].Type != "folder" {
		t.Fatalf("matching types: %+v %v", got, err)
	}
	if got, err := resolveNamedRestoreTargets(nil, point, []string{"app"}, nil, nil); err != nil || got[0].Type != "container" {
		t.Fatalf("historical item: %+v %v", got, err)
	}
	if _, err := resolveNamedRestoreTargets([]db.JobItem{{ItemName: "app", ItemType: "folder"}}, point, []string{"app"}, nil, nil); err == nil || !strings.Contains(err.Error(), "type changed") {
		t.Fatalf("type changed: %v", err)
	}
	// Explicit requestedTypes (#843): validates against point recorded/inferred type or matching job pair.
	if got, err := resolveNamedRestoreTargets([]db.JobItem{{ItemName: "app", ItemType: "folder"}}, point, []string{"app"}, map[string]string{"app": "container"}, nil); err != nil || got[0].Type != "container" {
		t.Fatalf("explicit requestedType matching point: %+v %v", got, err)
	}
	if _, err := resolveNamedRestoreTargets(nil, point, []string{"app"}, map[string]string{"app": "folder"}, nil); err == nil || !strings.Contains(err.Error(), "type changed") {
		t.Fatalf("explicit requestedType mismatching point: %v", err)
	}
	if got, err := resolveNamedRestoreTargets(jobItems, untypedPoint, []string{"plex"}, map[string]string{"plex": "container"}, nil); err != nil || got[0].Type != "container" {
		t.Fatalf("explicit requestedType matching untyped job pair: %+v %v", got, err)
	}
	if got, err := resolveNamedRestoreTargets(nil, untypedPoint, []string{"app"}, map[string]string{"app": "folder"}, func([]string) map[string]string { return map[string]string{"app": "folder"} }); err != nil || got[0].Type != "folder" {
		t.Fatalf("explicit requestedType matching inferred point type: %+v %v", got, err)
	}
	if _, err := resolveNamedRestoreTargets(jobItems, untypedPoint, []string{"plex"}, map[string]string{"plex": "folder"}, nil); err == nil || !strings.Contains(err.Error(), "type changed") {
		t.Fatalf("explicit requestedType mismatching untyped job pair: %v", err)
	}
	if _, err := resolveNamedRestoreTargets(nil, untypedPoint, []string{"ghost"}, map[string]string{"ghost": "folder"}, nil); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("explicit requestedType unknown item: %v", err)
	}
}

// The legacy single-item form (item_name + item_type) gets the same check: a
// type that differs from the one the Restore Point recorded is refused.
func TestRestore_LegacyItemTypeMismatchIsRefused(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)
	rpID := seedHistoricalPoint(t, d, jobID, `{"item_sizes":{"app":10},"item_types":{"app":"folder"}}`)
	idStr := strconv.FormatInt(jobID, 10)
	w := postJSON(t, h.Restore, "/api/v1/jobs/"+idStr+"/restore",
		map[string]any{"restore_point_id": rpID, "item_name": "app", "item_type": "container"}, "id", idStr)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "type changed") {
		t.Fatalf("status = %d; body: %s", w.Code, w.Body.String())
	}
}

// A whole-job restore gets the same recorded-type check as named items.
func TestRestore_WholeJobTypeMismatchIsRefused(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)
	seedJobItem(t, d, jobID, "folder", "app")
	rpID := seedHistoricalPoint(t, d, jobID, `{"item_sizes":{"app":10},"item_types":{"app":"container"}}`)
	idStr := strconv.FormatInt(jobID, 10)
	w := postJSON(t, h.Restore, "/api/v1/jobs/"+idStr+"/restore", map[string]any{"restore_point_id": rpID}, "id", idStr)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "type changed") {
		t.Fatalf("status = %d; body: %s", w.Code, w.Body.String())
	}
}

// A folder or ZFS item that left its job has no recorded original location,
// so its restore needs an explicit destination instead of failing mid-run.
func TestRestore_RemovedFolderNeedsADestination(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)
	rpID := seedHistoricalPoint(t, d, jobID, `{"item_sizes":{"share":10},"item_types":{"share":"folder"}}`)
	idStr := strconv.FormatInt(jobID, 10)
	path := "/api/v1/jobs/" + idStr + "/restore"
	w := postJSON(t, h.Restore, path, map[string]any{"restore_point_id": rpID, "items": []string{"share"}}, "id", idStr)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "choose a restore destination") {
		t.Fatalf("no destination: status = %d; body: %s", w.Code, w.Body.String())
	}
	w = postJSON(t, h.Restore, path, map[string]any{"restore_point_id": rpID, "items": []string{"share"}, "destination": "/mnt/user/restored"}, "id", idStr)
	if w.Code != http.StatusAccepted {
		t.Fatalf("with destination: status = %d; body: %s", w.Code, w.Body.String())
	}
	h.runner.WaitForBackgroundWork()
}

// TestRemovedItemWithoutLocation_FailsClosedOnDBError: if the job's items
// cannot be read, the check must report an error rather than letting a
// removed folder restore through without a destination (#669).
func TestRemovedItemWithoutLocation_FailsClosedOnDBError(t *testing.T) {
	d := newTestDB(t)
	d.Close()
	name, err := removedItemWithoutLocation(1, []restoreTarget{{Name: "gone", Type: "folder"}}, d)
	if err == nil {
		t.Fatalf("removedItemWithoutLocation on a closed DB = (%q, nil), want an error", name)
	}
}

func seedHistoricalPointAt(t *testing.T, d *db.DB, jobID int64, metadata string, at time.Time) int64 {
	t.Helper()
	rpID := seedHistoricalPoint(t, d, jobID, metadata)
	if _, err := d.Exec(`UPDATE restore_points SET created_at = ? WHERE id = ?`, at.UTC().Format("2006-01-02 15:04:05"), rpID); err != nil {
		t.Fatalf("update restore_points created_at: %v", err)
	}
	return rpID
}

// Reusing one name for two different item types over time must keep both
// entries in historical_items, keyed by (name, type) with separate counts,
// latest backup times, and deterministic (name, type) ordering (#843).
func TestJobList_HistoryKeysReusedNameByNameAndType(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)

	t1 := time.Date(2026, 10, 1, 2, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 10, 2, 2, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 10, 3, 2, 0, 0, 0, time.UTC)

	seedHistoricalPointAt(t, d, jobID, `{"item_sizes":{"app":10},"item_types":{"app":"folder"}}`, t1)
	seedHistoricalPointAt(t, d, jobID, `{"item_sizes":{"app":12},"item_types":{"app":"folder"}}`, t2)
	seedHistoricalPointAt(t, d, jobID, `{"item_sizes":{"app":20},"item_types":{"app":"container"}}`, t3)

	w := httptest.NewRecorder()
	h.List(w, newReq(http.MethodGet, "/api/v1/jobs?details=true&history=true", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; body: %s", w.Code, w.Body.String())
	}
	var jobs []struct {
		HistoricalItems []historicalItem `json:"historical_items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &jobs); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(jobs) != 1 {
		t.Fatalf("jobs = %+v", jobs)
	}
	want := []historicalItem{
		{ItemName: "app", ItemType: "container", LastBackupAt: t3.Format(time.RFC3339), RestorePoints: 1},
		{ItemName: "app", ItemType: "folder", LastBackupAt: t2.Format(time.RFC3339), RestorePoints: 2},
	}
	got := jobs[0].HistoricalItems
	if len(got) != len(want) {
		t.Fatalf("historical_items = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("historical_items[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// A current Job Item hides only a historical entry with the same name AND type;
// a removed folder "app" remains listed while a current container "app" is in
// the Job, and stays restorable when the caller passes its type (#843).
func TestJobList_CurrentItemHidesOnlyMatchingNameAndType(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)
	seedJobItem(t, d, jobID, "container", "app")

	t1 := time.Date(2026, 10, 1, 2, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 10, 2, 2, 0, 0, 0, time.UTC)
	folderRP := seedHistoricalPointAt(t, d, jobID, `{"item_sizes":{"app":10},"item_types":{"app":"folder"}}`, t1)
	seedHistoricalPointAt(t, d, jobID, `{"item_sizes":{"app":20},"item_types":{"app":"container"}}`, t2)

	w := httptest.NewRecorder()
	h.List(w, newReq(http.MethodGet, "/api/v1/jobs?details=true&history=true", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; body: %s", w.Code, w.Body.String())
	}
	var jobs []struct {
		HistoricalItems []historicalItem `json:"historical_items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &jobs); err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := []historicalItem{
		{ItemName: "app", ItemType: "folder", LastBackupAt: t1.Format(time.RFC3339), RestorePoints: 1},
	}
	if len(jobs) != 1 || len(jobs[0].HistoricalItems) != 1 || jobs[0].HistoricalItems[0] != want[0] {
		t.Fatalf("historical_items = %+v, want %+v", jobs, want)
	}

	// Preflight and Restore for the removed folder "app" succeed when item_types
	// specifies "folder", still require a destination (since folder "app" is no
	// longer in the job), and refuse a mismatched type.
	idStr := strconv.FormatInt(jobID, 10)
	rpStr := strconv.FormatInt(folderRP, 10)
	preflightPath := "/api/v1/jobs/" + idStr + "/restore-points/" + rpStr + "/preflight"
	restorePath := "/api/v1/jobs/" + idStr + "/restore"

	pre := postJSON(t, h.RestorePointPreflight, preflightPath, map[string]any{
		"items": []string{"app"}, "item_types": map[string]string{"app": "folder"}, "destination": "/mnt/user/restored",
	}, "id", idStr, "rpid", rpStr)
	if pre.Code != http.StatusOK {
		t.Fatalf("preflight historical folder: status = %d; body: %s", pre.Code, pre.Body.String())
	}
	badPre := postJSON(t, h.RestorePointPreflight, preflightPath, map[string]any{
		"items": []string{"app"}, "item_types": map[string]string{"app": "container"},
	}, "id", idStr, "rpid", rpStr)
	if badPre.Code != http.StatusBadRequest || !strings.Contains(badPre.Body.String(), "type changed") {
		t.Fatalf("preflight mismatched type: status = %d; body: %s", badPre.Code, badPre.Body.String())
	}
	noDest := postJSON(t, h.Restore, restorePath, map[string]any{
		"restore_point_id": folderRP, "items": []string{"app"}, "item_types": map[string]string{"app": "folder"},
	}, "id", idStr)
	if noDest.Code != http.StatusBadRequest || !strings.Contains(noDest.Body.String(), "choose a restore destination") {
		t.Fatalf("restore removed folder without dest: status = %d; body: %s", noDest.Code, noDest.Body.String())
	}
	okRestore := postJSON(t, h.Restore, restorePath, map[string]any{
		"restore_point_id": folderRP, "items": []string{"app"}, "item_types": map[string]string{"app": "folder"}, "destination": "/mnt/user/restored",
	}, "id", idStr)
	if okRestore.Code != http.StatusAccepted {
		t.Fatalf("restore historical folder: status = %d; body: %s", okRestore.Code, okRestore.Body.String())
	}
	h.runner.WaitForBackgroundWork()
}

func TestHistoricalItems_DeterministicOrderAndEmptyTypeSkipped(t *testing.T) {
	t.Parallel()
	t1 := time.Date(2026, 10, 1, 2, 0, 0, 0, time.UTC)
	points := []db.RestorePoint{
		{ID: 1, CreatedAt: t1, Metadata: `{"item_sizes":{"zeta":1,"alpha":2,"blank":3}}`},
		{ID: 2, CreatedAt: t1, Metadata: `{"item_sizes":{"alpha":4}}`},
		{ID: 3, CreatedAt: t1, Metadata: `{}`},
	}
	types := map[int64]map[string]string{
		1: {"zeta": "vm", "alpha": "folder", "blank": ""},
		2: {"alpha": "container"},
	}
	got := historicalItems(nil, points, types)
	want := []historicalItem{
		{ItemName: "alpha", ItemType: "container", LastBackupAt: t1.Format(time.RFC3339), RestorePoints: 1},
		{ItemName: "alpha", ItemType: "folder", LastBackupAt: t1.Format(time.RFC3339), RestorePoints: 1},
		{ItemName: "zeta", ItemType: "vm", LastBackupAt: t1.Format(time.RFC3339), RestorePoints: 1},
	}
	if len(got) != len(want) {
		t.Fatalf("historicalItems = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("historicalItems[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}
