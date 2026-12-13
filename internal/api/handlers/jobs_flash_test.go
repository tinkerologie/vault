package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	jobintake "github.com/tinkerologie/vault/internal/jobs"
)

type advisoryResp struct {
	ID         int64 `json:"id"`
	Advisories []struct {
		Code     string `json:"code"`
		Severity string `json:"severity"`
		Message  string `json:"message"`
	} `json:"advisories"`
}

func hasAdvisory(r advisoryResp, code string) bool {
	for _, a := range r.Advisories {
		if a.Code == code {
			return true
		}
	}
	return false
}

// TestJobFlashUnencryptedAdvisory: saving or reading a Job that backs up the
// Flash Drive to an unencrypted Destination returns a non-blocking advisory;
// encryption, a Deduplicated Destination or a custom /boot folder do not.
func TestJobFlashUnencryptedAdvisory(t *testing.T) {
	d := newTestDB(t)
	h := NewJobHandler(d, nil, nil, jobintake.New(d, nil, nil, nil, nil))
	plainID, err := d.CreateStorageDestination(db.StorageDestination{Name: "plain", Type: "local", Config: `{"path":"/mnt/user/backups"}`})
	if err != nil {
		t.Fatal(err)
	}
	dedupID, err := d.CreateStorageDestination(db.StorageDestination{Name: "dedup", Type: "local", Config: `{"path":"/mnt/user/dedup"}`, DedupEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	const flashItem = `{"item_type":"folder","item_name":"Flash Drive","settings":"{\"preset\":\"flash\",\"flash_scope\":\"full\"}"}`
	const customItem = `{"item_type":"folder","item_name":"boot","settings":"{\"flash_scope\":\"full\"}"}`

	cases := []struct {
		name       string
		dest       int64
		encryption string
		item       string
		want       bool
	}{
		{"flash plain unencrypted", plainID, "none", flashItem, true},
		{"flash plain age", plainID, "age", flashItem, false},
		{"flash dedup", dedupID, "none", flashItem, false},
		{"custom folder", plainID, "none", customItem, false},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"name":"flash-` + strconv.Itoa(i) + `","storage_dest_id":` + strconv.FormatInt(tc.dest, 10) +
				`,"encryption":"` + tc.encryption + `","compression":"none","backup_type_chain":"full","items":[` + tc.item + `]}`
			w := httptest.NewRecorder()
			h.Create(w, newReq(http.MethodPost, "/api/v1/jobs", []byte(body)))
			if w.Code != http.StatusCreated {
				t.Fatalf("Create status %d: %s", w.Code, w.Body.String())
			}
			var created advisoryResp
			if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
				t.Fatal(err)
			}
			if got := hasAdvisory(created, "flash_unencrypted_destination"); got != tc.want {
				t.Errorf("Create advisory = %v, want %v (%s)", got, tc.want, w.Body.String())
			}

			id := strconv.FormatInt(created.ID, 10)
			w = httptest.NewRecorder()
			h.Get(w, withURLParam(newReq(http.MethodGet, "/api/v1/jobs/"+id, nil), "id", id))
			var got advisoryResp
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if hasAdvisory(got, "flash_unencrypted_destination") != tc.want {
				t.Errorf("Get advisory mismatch: %s", w.Body.String())
			}

			w = httptest.NewRecorder()
			h.Update(w, withURLParam(newReq(http.MethodPut, "/api/v1/jobs/"+id, []byte(body)), "id", id))
			var updated advisoryResp
			if err := json.Unmarshal(w.Body.Bytes(), &updated); err != nil {
				t.Fatal(err)
			}
			if hasAdvisory(updated, "flash_unencrypted_destination") != tc.want {
				t.Errorf("Update advisory mismatch: %s", w.Body.String())
			}
		})
	}
}
