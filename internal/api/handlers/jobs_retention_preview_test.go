package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

type retentionPreviewResp struct {
	Total         int     `json:"total_restore_points"`
	KeptDirectly  []int64 `json:"kept_directly"`
	KeptAncestors []int64 `json:"kept_with_ancestors"`
	WouldDelete   []int64 `json:"would_delete"`
	PolicyActive  bool    `json:"policy_active"`
}

// The preview answers for every Destination that holds the Job's Restore
// Points, each by its own rule, as the sweep after a Backup Run does (#1074).
func TestRetentionPreviewPerDestination(t *testing.T) {
	const primary, inheriting, own, former, deleted, readOnly = "primary", "inheriting", "own", "former", "deleted", "read-only"
	type point struct {
		dest    string
		daysAgo int
		parent  int // 1-based index of the parent in points
		legacy  bool
	}
	cases := []struct {
		name       string
		secondary  map[string]db.JobDestination
		points     []point
		query      string
		direct     []int // 1-based indexes into points
		kept       []int
		wouldPrune []int
	}{
		{
			name:       "one Destination",
			points:     []point{{dest: primary, daysAgo: 4}, {dest: primary, daysAgo: 3}, {dest: primary, daysAgo: 2, parent: 2}},
			query:      "keep_latest=1",
			direct:     []int{3},
			kept:       []int{2, 3},
			wouldPrune: []int{1},
		},
		{
			name:      "an inheriting Secondary keeps as many as the Primary",
			secondary: map[string]db.JobDestination{inheriting: {InheritRetention: true}},
			points: []point{
				{dest: primary, daysAgo: 3}, {dest: inheriting, daysAgo: 3},
				{dest: primary, daysAgo: 2}, {dest: inheriting, daysAgo: 2},
				{dest: primary, daysAgo: 1}, {dest: inheriting, daysAgo: 1},
			},
			query:      "keep_latest=2",
			direct:     []int{3, 4, 5, 6},
			kept:       []int{3, 4, 5, 6},
			wouldPrune: []int{1, 2},
		},
		{
			name:      "a Secondary with its own retention ignores the draft",
			secondary: map[string]db.JobDestination{own: {RetentionCount: 1}},
			points: []point{
				{dest: primary, daysAgo: 3}, {dest: own, daysAgo: 3},
				{dest: primary, daysAgo: 2}, {dest: own, daysAgo: 2},
			},
			query:      "keep_latest=2",
			direct:     []int{1, 3, 4},
			kept:       []int{1, 3, 4},
			wouldPrune: []int{2},
		},
		{
			name:       "a former Destination keeps the parent another Destination needs",
			points:     []point{{dest: former, daysAgo: 5}, {dest: former, daysAgo: 4}, {dest: former, daysAgo: 3}, {dest: primary, daysAgo: 1, parent: 1}},
			query:      "keep_latest=1",
			direct:     []int{3, 4},
			kept:       []int{1, 3, 4},
			wouldPrune: []int{2},
		},
		{
			name:       "the Primary keeps the parent a Secondary needs",
			secondary:  map[string]db.JobDestination{inheriting: {InheritRetention: true}},
			points:     []point{{dest: primary, daysAgo: 5}, {dest: primary, daysAgo: 4}, {dest: primary, daysAgo: 3}, {dest: inheriting, daysAgo: 1, parent: 1}},
			query:      "keep_latest=1",
			direct:     []int{3, 4},
			kept:       []int{1, 3, 4},
			wouldPrune: []int{2},
		},
		{
			name:   "Destinations the sweep skips and imported history stay",
			points: []point{{dest: deleted, daysAgo: 6}, {dest: deleted, daysAgo: 5}, {dest: readOnly, daysAgo: 6}, {dest: readOnly, daysAgo: 5}, {dest: primary, daysAgo: 4, legacy: true}, {dest: primary, daysAgo: 1}},
			query:  "keep_latest=1",
			direct: []int{1, 2, 3, 4, 5, 6},
			kept:   []int{1, 2, 3, 4, 5, 6},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, d := newJobHandlerDB(t)
			dests := map[string]int64{}
			for _, name := range []string{primary, inheriting, own, former, deleted, readOnly} {
				id, err := d.CreateStorageDestination(db.StorageDestination{Name: name, Type: "local", Config: `{"path":"/mnt/user/` + name + `"}`})
				if err != nil {
					t.Fatal(err)
				}
				dests[name] = id
			}
			jobID, err := d.CreateJob(db.Job{Name: "preview", BackupTypeChain: "full", StorageDestID: dests[primary]})
			if err != nil {
				t.Fatal(err)
			}
			var secondaries []db.JobDestination
			for name, sd := range tc.secondary {
				sd.StorageDestID = dests[name]
				secondaries = append(secondaries, sd)
			}
			if err := d.SetJobDestinations(t.Context(), jobID, secondaries); err != nil {
				t.Fatal(err)
			}
			ids := make([]int64, len(tc.points))
			for i, p := range tc.points {
				runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "completed", BackupType: "full"})
				if err != nil {
					t.Fatal(err)
				}
				rp := db.RestorePoint{JobRunID: runID, JobID: jobID, StorageDestID: dests[p.dest], BackupType: "full"}
				if p.parent > 0 {
					rp.BackupType, rp.ParentRestorePointID = "incremental", ids[p.parent-1]
				}
				if p.legacy {
					rp.LegacySource = "appdata.backup"
				}
				if ids[i], err = d.CreateRestorePoint(rp); err != nil {
					t.Fatal(err)
				}
				at := time.Now().UTC().AddDate(0, 0, -p.daysAgo).Format(time.DateTime)
				if _, err := d.Exec(`UPDATE restore_points SET created_at = ? WHERE id = ?`, at, ids[i]); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := d.DeleteStorageDestination(dests[deleted]); err != nil {
				t.Fatal(err)
			}
			if _, err := d.Exec(`UPDATE storage_destinations SET read_only = 1 WHERE id = ?`, dests[readOnly]); err != nil {
				t.Fatal(err)
			}

			id := strconv.FormatInt(jobID, 10)
			w := httptest.NewRecorder()
			h.RetentionPreview(w, withURLParam(newReq(http.MethodGet, "/api/v1/jobs/"+id+"/retention-preview?"+tc.query, nil), "id", id))
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d; body: %s", w.Code, w.Body.String())
			}
			var got retentionPreviewResp
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.Total != len(ids) || !got.PolicyActive {
				t.Errorf("total = %d, policy_active = %v; want %d and true", got.Total, got.PolicyActive, len(ids))
			}
			check := func(field string, gotIDs []int64, want []int) {
				t.Helper()
				if gotIDs == nil {
					t.Errorf("%s is null, want an array", field)
				}
				points := []int{}
				for _, id := range gotIDs {
					points = append(points, slices.Index(ids, id)+1)
				}
				slices.Sort(points)
				if !slices.Equal(points, want) {
					t.Errorf("%s = points %v, want %v", field, points, want)
				}
			}
			check("kept_directly", got.KeptDirectly, tc.direct)
			check("kept_with_ancestors", got.KeptAncestors, tc.kept)
			check("would_delete", got.WouldDelete, tc.wouldPrune)
		})
	}
}
