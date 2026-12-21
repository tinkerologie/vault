package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/tinkerologie/vault/internal/api/handlers"
	"github.com/tinkerologie/vault/internal/db"
	jobintake "github.com/tinkerologie/vault/internal/jobs"
)

func TestMCPJobAdvisoriesMatchREST(t *testing.T) {
	session, d := setupTest(t)
	ctx := context.Background()

	plainID, err := d.CreateStorageDestination(db.StorageDestination{
		Name:   "plain",
		Type:   "local",
		Config: `{"path":"/mnt/user/backups"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	dedupID, err := d.CreateStorageDestination(db.StorageDestination{
		Name:         "dedup",
		Type:         "local",
		Config:       `{"path":"/mnt/user/dedup"}`,
		DedupEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	flashItem := map[string]any{
		"item_type": "folder",
		"item_name": "Flash Drive",
		"item_id":   "flash",
		"settings":  `{"preset":"flash","flash_scope":"full"}`,
	}
	customItem := map[string]any{
		"item_type": "folder",
		"item_name": "boot",
		"item_id":   "/mnt/user/appdata",
		"settings":  `{"flash_scope":"full"}`,
	}

	decodeMap := func(raw string) map[string]any {
		t.Helper()
		var out map[string]any
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatalf("decode json: %v (%s)", err, raw)
		}
		return out
	}

	// Compare REST advisories for the same job directly to guarantee identical
	// code, severity, and message.
	restH := handlers.NewJobHandler(d, nil, nil, jobintake.New(d, nil, nil, nil, nil))
	restRouter := chi.NewRouter()
	restRouter.Get("/api/v1/jobs/{id}", restH.Get)
	restAdvisoriesFor := func(jobID int64) []handlers.JobAdvisory {
		t.Helper()
		w := httptest.NewRecorder()
		restRouter.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(jobID, 10), nil))
		if w.Code != http.StatusOK {
			t.Fatalf("REST GET job %d = %d: %s", jobID, w.Code, w.Body.String())
		}
		var resp struct {
			Advisories []handlers.JobAdvisory `json:"advisories"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode REST job: %v", err)
		}
		return resp.Advisories
	}

	cases := []struct {
		name       string
		destID     int64
		encryption string
		item       map[string]any
		wantAdv    bool
	}{
		{"flash plain unencrypted", plainID, "none", flashItem, true},
		{"flash plain age", plainID, "age", flashItem, false},
		{"flash dedup", dedupID, "none", flashItem, false},
		{"custom folder", plainID, "none", customItem, false},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			createdRaw := callTool(t, session, ctx, "create_job", map[string]any{
				"name":            "mcp-flash-" + strconv.Itoa(i),
				"schedule":        "0 2 * * *",
				"storage_dest_id": tc.destID,
				"compression":     "none",
				"encryption":      tc.encryption,
				"items":           []map[string]any{tc.item},
			})
			created := decodeMap(createdRaw)
			jobID := int64(created["id"].(float64))
			wantList := restAdvisoriesFor(jobID)

			assertAdvisories := func(op string, raw string, obj map[string]any) {
				t.Helper()
				advField, exists := obj["advisories"]
				if !tc.wantAdv {
					if exists {
						t.Fatalf("%s: expected advisories key omitted, got %v (%s)", op, advField, raw)
					}
					return
				}
				if !exists {
					t.Fatalf("%s: expected advisories key, got %s", op, raw)
				}
				advBytes, _ := json.Marshal(advField)
				var got []handlers.JobAdvisory
				if err := json.Unmarshal(advBytes, &got); err != nil {
					t.Fatalf("%s: decode advisories: %v", op, err)
				}
				if len(got) != len(wantList) || len(got) != 1 {
					t.Fatalf("%s: got %+v, want %+v", op, got, wantList)
				}
				if got[0] != wantList[0] || got[0].Code != handlers.AdvisoryFlashUnencrypted {
					t.Fatalf("%s: got %+v, want %+v", op, got[0], wantList[0])
				}
			}

			assertAdvisories("create_job", createdRaw, created)

			gotRaw := callTool(t, session, ctx, "get_job", map[string]any{"id": jobID})
			assertAdvisories("get_job", gotRaw, decodeMap(gotRaw))

			updatedRaw := callTool(t, session, ctx, "update_job", map[string]any{
				"id":          jobID,
				"description": "updated",
			})
			assertAdvisories("update_job", updatedRaw, decodeMap(updatedRaw))
		})
	}

	// Toggling encryption via update_job clears and restores the advisory.
	createdRaw := callTool(t, session, ctx, "create_job", map[string]any{
		"name":            "mcp-flash-toggle",
		"schedule":        "0 3 * * *",
		"storage_dest_id": plainID,
		"encryption":      "none",
		"items":           []map[string]any{flashItem},
	})
	toggleID := int64(decodeMap(createdRaw)["id"].(float64))

	encRaw := callTool(t, session, ctx, "update_job", map[string]any{
		"id":         toggleID,
		"encryption": "age",
	})
	if _, exists := decodeMap(encRaw)["advisories"]; exists {
		t.Fatalf("update_job enabling encryption still returned advisories: %s", encRaw)
	}

	plainRaw := callTool(t, session, ctx, "update_job", map[string]any{
		"id":         toggleID,
		"encryption": "none",
	})
	if _, exists := decodeMap(plainRaw)["advisories"]; !exists {
		t.Fatalf("update_job disabling encryption omitted advisories: %s", plainRaw)
	}

	// Unreadable destination yields no advisories.
	if adv := handlers.JobAdvisories(d, db.Job{StorageDestID: 99999}, nil); adv != nil {
		t.Fatalf("missing destination advisories = %+v, want nil", adv)
	}
}

// get_job shares the REST advisory for Restore Points left on a Destination
// the Job no longer backs up to (#857).
func TestMCPGetJobAdvisesRestorePointsOnFormerDestination(t *testing.T) {
	session, d := setupTest(t)
	ctx := context.Background()
	oldID, _ := d.CreateStorageDestination(db.StorageDestination{Name: "old-nas", Type: "local", Config: `{"path":"/tmp/old"}`})
	newID, _ := d.CreateStorageDestination(db.StorageDestination{Name: "new-nas", Type: "local", Config: `{"path":"/tmp/new"}`})
	jobID, err := d.CreateJob(db.Job{Name: "moved", StorageDestID: oldID})
	if err != nil {
		t.Fatal(err)
	}
	runID, _ := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "success", BackupType: "full"})
	if _, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: jobID, BackupType: "full", StoragePath: "/x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE jobs SET storage_dest_id = ? WHERE id = ?`, newID, jobID); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Advisories []handlers.JobAdvisory `json:"advisories"`
	}
	if err := json.Unmarshal([]byte(callTool(t, session, ctx, "get_job", map[string]any{"id": jobID})), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Advisories) != 1 || got.Advisories[0].Code != "restore_points_on_former_destination" {
		t.Fatalf("advisories = %+v", got.Advisories)
	}
}
