package handlers

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// Older deduplicated Restore Points record which items they hold
// (item_manifests, item_sizes) but not their types. An item that has since
// left the job must still be discoverable when its type can be established
// from reliable evidence, and never guessed otherwise (#835).

// legacyDedupPointMetadata mirrors a reporter's Restore Point from October
// 2026: membership in item_manifests and item_sizes, and no item_types.
const legacyDedupPointMetadata = `{
	"backup_type": "full",
	"item_manifests": {
		"Jellyfin": "2fce736f3c3b80e5bc31a3f43ab30f0c9866a286570cc23d297eff49d8bec3b1",
		"Plex": "0c89230113e53fe58531e09f58a37ba983df1b242e0a663551facb066e21964c",
		"SillyTavern": "b4cc730de8f968e1c3f8ab1bdaf80baf30593752222c678246325f52cb5aba7e"
	},
	"item_sizes": {"Jellyfin": 17693655526, "Plex": 2261121, "SillyTavern": 54170},
	"items": 3,
	"items_failed": 0,
	"job_name": "Dockers",
	"verified": true
}`

// seedPointWithRunLog stores a Restore Point whose backup run logged the
// given structured entries, as the runner does for every item it backs up.
func seedPointWithRunLog(t *testing.T, d *db.DB, jobID int64, metadata string, logged map[string]string) int64 {
	t.Helper()
	rpID := seedHistoricalPoint(t, d, jobID, metadata)
	rp, err := d.GetRestorePoint(rpID)
	if err != nil {
		t.Fatalf("GetRestorePoint: %v", err)
	}
	for name, kind := range logged {
		data, _ := json.Marshal(map[string]any{"item_name": name, "item_type": kind})
		if _, err := d.AppendRunLog(context.Background(), db.RunLogEntry{
			RunID: rp.JobRunID, Level: "info",
			Message: "Backing up " + name + " (" + kind + ")", Data: string(data),
		}); err != nil {
			t.Fatalf("AppendRunLog: %v", err)
		}
	}
	return rpID
}

type listedHistoricalItem struct {
	ItemName      string `json:"item_name"`
	ItemType      string `json:"item_type"`
	RestorePoints int    `json:"restore_points"`
}

func listHistoricalItems(t *testing.T, h *JobHandler) map[string]listedHistoricalItem {
	t.Helper()
	w := httptest.NewRecorder()
	h.List(w, newReq(http.MethodGet, "/api/v1/jobs?details=true&history=true", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; body: %s", w.Code, w.Body.String())
	}
	var jobs []struct {
		HistoricalItems []listedHistoricalItem `json:"historical_items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &jobs); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(jobs) != 1 {
		t.Fatalf("jobs = %+v", jobs)
	}
	out := map[string]listedHistoricalItem{}
	for _, item := range jobs[0].HistoricalItems {
		out[item.ItemName] = item
	}
	return out
}

func TestJobList_HistoryTypesUntypedMemberFromItsRunLog(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)
	seedJobItem(t, d, jobID, "container", "Jellyfin")
	seedPointWithRunLog(t, d, jobID, legacyDedupPointMetadata,
		map[string]string{"Jellyfin": "container", "Plex": "container", "SillyTavern": "container"})

	got := listHistoricalItems(t, h)
	want := map[string]listedHistoricalItem{
		"Plex":        {ItemName: "Plex", ItemType: "container", RestorePoints: 1},
		"SillyTavern": {ItemName: "SillyTavern", ItemType: "container", RestorePoints: 1},
	}
	if len(got) != len(want) || got["Plex"] != want["Plex"] || got["SillyTavern"] != want["SillyTavern"] {
		t.Fatalf("historical items = %+v, want %+v", got, want)
	}
}

// A type another Restore Point of the job records for the same name is
// evidence for the points that hold the item without one.
func TestJobList_HistoryTypesUntypedMemberFromAnotherPoint(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)
	seedJobItem(t, d, jobID, "container", "Jellyfin")
	seedHistoricalPoint(t, d, jobID, legacyDedupPointMetadata)
	seedHistoricalPoint(t, d, jobID, `{"item_sizes":{"Plex":10},"item_types":{"Plex":"container"}}`)

	got := listHistoricalItems(t, h)
	want := listedHistoricalItem{ItemName: "Plex", ItemType: "container", RestorePoints: 2}
	if len(got) != 1 || got["Plex"] != want {
		t.Fatalf("historical items = %+v, want only %+v", got, want)
	}
}

// Conflicting evidence, evidence naming a type Vault can't restore, and no
// evidence at all each leave the untyped member out: its type is never
// guessed. A point that records the type itself still lists the item.
func TestJobList_HistoryExcludesUntypedMemberWithoutAgreedEvidence(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)
	seedJobItem(t, d, jobID, "container", "Jellyfin")
	// Plex: the run logged a folder, another point recorded a container.
	// SillyTavern: the run logged an unknown type. Nothing else is known.
	seedPointWithRunLog(t, d, jobID, legacyDedupPointMetadata,
		map[string]string{"Plex": "folder", "SillyTavern": "spaceship"})
	seedHistoricalPoint(t, d, jobID, `{"item_sizes":{"Plex":10},"item_types":{"Plex":"container"}}`)
	seedHistoricalPoint(t, d, jobID, `{"item_manifests":{"Orphan":"00"},"item_sizes":{"Orphan":1}}`)

	got := listHistoricalItems(t, h)
	want := listedHistoricalItem{ItemName: "Plex", ItemType: "container", RestorePoints: 1}
	if len(got) != 1 || got["Plex"] != want {
		t.Fatalf("historical items = %+v, want only %+v", got, want)
	}
}

// Browsing a removed container whose point records no type resolves the
// type from the run's log, so the volume manifest is expanded the way it is
// for a typed point rather than shown as raw synthetic keys.
func TestRestorePointContents_UntypedRemovedContainerExpandsVolumes(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	dest := seedDedupDest(t, d)
	mID := writeContainerManifest(t, d, dest)
	jobID, err := d.CreateJob(db.Job{Name: "untyped-" + nextUnique(), StorageDestID: dest.ID})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	meta, _ := json.Marshal(map[string]any{
		"item_manifests": map[string]string{"Plex": hex.EncodeToString(mID[:])},
		"item_sizes":     map[string]int64{"Plex": 1024},
	})
	rpID := seedPointWithRunLog(t, d, jobID, string(meta), map[string]string{"Plex": "container"})

	w := browseContents(t, h, jobID, rpID, "Plex")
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

// Preflight, the write-target review and restore accept a removed item whose type was resolved from
// evidence, and still refuse one with no evidence.
func TestRestoreAndPreflight_UntypedRemovedItemUsesResolvedType(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)
	seedJobItem(t, d, jobID, "container", "Jellyfin")
	rpID := seedPointWithRunLog(t, d, jobID, legacyDedupPointMetadata, map[string]string{"Plex": "container"})
	idStr, rpStr := strconv.FormatInt(jobID, 10), strconv.FormatInt(rpID, 10)
	preflightPath := "/api/v1/jobs/" + idStr + "/restore-points/" + rpStr + "/preflight"
	restorePath := "/api/v1/jobs/" + idStr + "/restore"

	pre := postJSON(t, h.RestorePointPreflight, preflightPath, map[string]any{"items": []string{"SillyTavern"}}, "id", idStr, "rpid", rpStr)
	if pre.Code != http.StatusBadRequest || !strings.Contains(pre.Body.String(), "not found") {
		t.Fatalf("preflight without evidence: status = %d; body: %s", pre.Code, pre.Body.String())
	}
	pre = postJSON(t, h.RestorePointPreflight, preflightPath, map[string]any{"items": []string{"Plex"}}, "id", idStr, "rpid", rpStr)
	if pre.Code != http.StatusOK {
		t.Fatalf("preflight: status = %d; body: %s", pre.Code, pre.Body.String())
	}
	// The wizard's write-target review shares preflight's scope and reports
	// the type each item resolved to.
	targetsPath := "/api/v1/jobs/" + idStr + "/restore-points/" + rpStr + "/write-targets"
	wt := postJSON(t, h.RestorePointWriteTargets, targetsPath, map[string]any{"items": []string{"Plex"}}, "id", idStr, "rpid", rpStr)
	if wt.Code != http.StatusOK {
		t.Fatalf("write targets: status = %d; body: %s", wt.Code, wt.Body.String())
	}
	var targets struct {
		Items []struct {
			Name string `json:"name"`
			Type string `json:"type"`
		} `json:"items"`
	}
	if err := json.Unmarshal(wt.Body.Bytes(), &targets); err != nil {
		t.Fatalf("decode write targets: %v", err)
	}
	if len(targets.Items) != 1 || targets.Items[0].Name != "Plex" || targets.Items[0].Type != "container" {
		t.Fatalf("write-target items = %+v, want Plex as a container", targets.Items)
	}

	if w := postJSON(t, h.Restore, restorePath, map[string]any{"restore_point_id": rpID, "items": []string{"SillyTavern"}}, "id", idStr); w.Code != http.StatusBadRequest {
		t.Fatalf("restore without evidence: status = %d; body: %s", w.Code, w.Body.String())
	}
	if w := postJSON(t, h.Restore, restorePath, map[string]any{"restore_point_id": rpID, "items": []string{"Plex"}}, "id", idStr); w.Code != http.StatusAccepted {
		t.Fatalf("restore: status = %d; body: %s", w.Code, w.Body.String())
	}
	// Drain waits for the admitted Restore Run to finish.
	if err := h.runner.Drain(t.Context()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	h.runner.WaitForBackgroundWork()
	if got := restoredItemTypes(t, d, jobID)["Plex"]; got != "container" {
		t.Fatalf("restore run restored Plex as %q, want container", got)
	}
}

// restoredItemTypes reads the item types the job's Restore Run handed to the
// engine, from the "Restoring <name> (<type>)" lines it logs per item.
func restoredItemTypes(t *testing.T, d *db.DB, jobID int64) map[string]string {
	t.Helper()
	runs, err := d.ListJobRuns(context.Background(), 50)
	if err != nil {
		t.Fatalf("ListJobRuns: %v", err)
	}
	types := map[string]string{}
	for _, run := range runs {
		if run.JobID != jobID || run.RunType != "restore" {
			continue
		}
		entries, err := d.ListRunLogEntries(context.Background(), run.ID, 0, 1000)
		if err != nil {
			t.Fatalf("ListRunLogEntries: %v", err)
		}
		for _, e := range entries {
			if !strings.HasPrefix(e.Message, "Restoring ") {
				continue
			}
			var data struct {
				ItemName string `json:"item_name"`
				ItemType string `json:"item_type"`
			}
			if json.Unmarshal([]byte(e.Data), &data) == nil && data.ItemName != "" {
				types[data.ItemName] = data.ItemType
			}
		}
	}
	return types
}

// When the evidence can't be read, history falls back to recorded types and a
// restore resolves nothing, so an untyped item is refused rather than guessed.
func TestResolvedItemTypes_UnreadableEvidenceFailsClosed(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	d.Close()
	points := []db.RestorePoint{
		{ID: 1, JobID: 1, JobRunID: 1, Metadata: legacyDedupPointMetadata},
		{ID: 2, JobID: 1, Metadata: `{"item_sizes":{"Plex":1},"item_types":{"Plex":"container"}}`},
	}
	got := h.resolvedItemTypes(context.Background(), points)
	if len(got[1]) != 0 || got[2]["Plex"] != "container" {
		t.Fatalf("resolved = %v, want recorded types only", got)
	}
	resolve := h.resolvedPointItemTypes(context.Background(), points[0])
	if types := resolve([]string{"Plex"}); types != nil {
		t.Fatalf("point types = %v, want none", types)
	}
	if _, err := resolveNamedRestoreTargets(nil, points[0], []string{"Plex"}, nil, resolve); err == nil {
		t.Fatal("untyped item restored without evidence")
	}
}

// A name whose untyped points' runs logged different types was reused for a
// different item: it is left out of history and refused from every point,
// rather than each point resolving its own type under one listed entry.
func TestHistoryAndPreflight_NameLoggedWithDifferentTypesIsExcluded(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)
	folderPoint := seedPointWithRunLog(t, d, jobID, `{"item_manifests":{"App":"aa"},"item_sizes":{"App":1}}`, map[string]string{"App": "folder"})
	containerPoint := seedPointWithRunLog(t, d, jobID, `{"item_manifests":{"App":"bb"},"item_sizes":{"App":2}}`, map[string]string{"App": "container"})

	if got := listHistoricalItems(t, h); len(got) != 0 {
		t.Fatalf("historical items = %+v, want none", got)
	}
	idStr := strconv.FormatInt(jobID, 10)
	for _, rpID := range []int64{folderPoint, containerPoint} {
		rpStr := strconv.FormatInt(rpID, 10)
		w := postJSON(t, h.RestorePointPreflight, "/api/v1/jobs/"+idStr+"/restore-points/"+rpStr+"/preflight",
			map[string]any{"items": []string{"App"}}, "id", idStr, "rpid", rpStr)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("preflight from point %d: status = %d; body: %s", rpID, w.Code, w.Body.String())
		}
	}
}

// Contents browsing only looks for evidence about an item the point holds.
func TestItemType_UnheldItemNeedsNoEvidence(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)
	rpID := seedPointWithRunLog(t, d, jobID, legacyDedupPointMetadata, map[string]string{"Sonarr": "container"})
	rp, err := d.GetRestorePoint(rpID)
	if err != nil {
		t.Fatalf("GetRestorePoint: %v", err)
	}
	if got := h.itemType(context.Background(), jobID, rp, "Sonarr"); got != "" {
		t.Fatalf("item outside the point = %q, want none", got)
	}
	if got := h.itemType(context.Background(), jobID, db.RestorePoint{ID: rpID, JobID: jobID, JobRunID: rp.JobRunID}, "Sonarr"); got != "" {
		t.Fatalf("point with unknown membership = %q, want none", got)
	}
}

// An untyped dedup Restore Point whose run log records folder "app" stays
// visible in historical_items when the Job currently holds container "app":
// resolvedItemTypes must not skip resolution by name alone (#843).
func TestJobList_HistoryResolvesUntypedItemSharingNameWithDifferentCurrentType(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)
	seedJobItem(t, d, jobID, "container", "app")
	seedPointWithRunLog(t, d, jobID,
		`{"item_manifests":{"app":"aa"},"item_sizes":{"app":10}}`,
		map[string]string{"app": "folder"},
	)

	got := listHistoricalItems(t, h)
	want := listedHistoricalItem{ItemName: "app", ItemType: "folder", RestorePoints: 1}
	if len(got) != 1 || got["app"] != want {
		t.Fatalf("historical items = %+v, want only %+v", got, want)
	}
}

// An older import can be sure of some items without knowing whether it lists
// them all. Evidence still decides their type, and an item that its manifest
// does not name either was added to the Job later (#1076).
func TestOlderImportWithIncompleteMembership(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)
	if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "Sonarr", ItemID: "/data"}); err != nil {
		t.Fatal(err)
	}
	rpID := seedPointWithRunLog(t, d, jobID, `{"imported":true,"item_manifests":{"Sonarr":"aa"},"manifest_items":[{"name":"Sonarr"},{"name":"win11"}]}`, map[string]string{"Sonarr": "container"})
	rp, err := d.GetRestorePoint(rpID)
	if err != nil {
		t.Fatal(err)
	}
	if got := h.itemType(context.Background(), jobID, rp, "Sonarr"); got != "container" {
		t.Errorf("type of a recorded item = %q, want the one its Backup Run logged", got)
	}
	for name, refused := range map[string]bool{"Sonarr": false, "win11": false, "added": true} {
		if err := validateRestorePointTargets(rp, []restoreTarget{{Name: name}}); (err != nil) != refused {
			t.Errorf("restore of %q: %v, want refused %v", name, err, refused)
		}
	}
}
