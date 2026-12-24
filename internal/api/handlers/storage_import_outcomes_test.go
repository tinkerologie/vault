package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

type importResponse struct {
	Imported        int  `json:"imported"`
	Total           int  `json:"total"`
	AlreadyImported *int `json:"already_imported"`
	NotImported     []struct {
		StoragePath string `json:"storage_path"`
		JobName     string `json:"job_name"`
		Reason      string `json:"reason"`
		Message     string `json:"message"`
	} `json:"not_imported"`
}

func postImport(t *testing.T, h *StorageHandler, destID int64, body string) (importResponse, string) {
	t.Helper()
	id := strconv.FormatInt(destID, 10)
	w := httptest.NewRecorder()
	h.Import(w, reqWithID(http.MethodPost, "/api/v1/storage/"+id+"/import", id, []byte(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	raw := w.Body.String()
	var resp importResponse
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return resp, raw
}

// The import response accounts for every submitted backup and says why each
// one that was left out was left out (#1014).
func TestStorageImport_ReportsEveryBackup(t *testing.T) {
	t.Parallel()
	h, destID := newDedupStorageHandler(t, false)
	dest, err := h.db.GetStorageDestination(destID)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct{ Path string }
	if err := json.Unmarshal([]byte(dest.Config), &cfg); err != nil {
		t.Fatal(err)
	}
	for dir, manifest := range map[string]string{
		"photos/run1": `{"job_name":"photos","run_id":1,"backup_type":"full","items_done":1}`,
		"docs/run1":   `{"vault_manifest_enc":1,"key":"age","algo":"age","payload":"AAAA"}`,
	} {
		full := filepath.Join(cfg.Path, filepath.FromSlash(dir))
		if err := os.MkdirAll(full, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(full, "manifest.json"), []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const body = `{"backups":[
		{"job_name":"photos","storage_path":"photos/run1"},
		{"job_name":"docs","storage_path":"docs/run1","encrypted":true,"key":"age"}]}`

	first, _ := postImport(t, h, destID, body)
	if first.Imported != 1 || first.Total != 2 || first.AlreadyImported == nil || *first.AlreadyImported != 0 {
		t.Fatalf("first import = %+v, want 1 of 2 and 0 already imported", first)
	}
	if len(first.NotImported) != 1 {
		t.Fatalf("not_imported = %+v, want the locked backup", first.NotImported)
	}
	if got := first.NotImported[0]; got.StoragePath != "docs/run1" || got.JobName != "docs" || got.Reason != "locked" || got.Message == "" {
		t.Errorf("not_imported[0] = %+v", got)
	}

	second, _ := postImport(t, h, destID, body)
	if second.Imported != 0 || second.AlreadyImported == nil || *second.AlreadyImported != 1 || len(second.NotImported) != 1 {
		t.Errorf("second import = %+v, want 0 imported, 1 already imported, 1 not imported", second)
	}

	// With nothing left out the list is empty, never null.
	third, raw := postImport(t, h, destID, `{"backups":[{"job_name":"photos","storage_path":"photos/run1"}]}`)
	if third.NotImported == nil || len(third.NotImported) != 0 || !strings.Contains(raw, `"not_imported":[]`) {
		t.Errorf("response = %s, want an empty not_imported list", raw)
	}
}

// The scan response lists the backups it leaves out, and an empty list, never
// null, when there are none (#1015).
func TestStorageScan_ReportsSkippedBackups(t *testing.T) {
	t.Parallel()
	h, destID := newDedupStorageHandler(t, false)
	dest, err := h.db.GetStorageDestination(destID)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct{ Path string }
	if err := json.Unmarshal([]byte(dest.Config), &cfg); err != nil {
		t.Fatal(err)
	}
	id := strconv.FormatInt(destID, 10)
	scan := func() string {
		w := httptest.NewRecorder()
		h.Scan(w, reqWithID(http.MethodPost, "/api/v1/storage/"+id+"/scan", id, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	if body := scan(); !strings.Contains(body, `"skipped":[]`) || !strings.Contains(body, `"backups":[]`) {
		t.Errorf("empty scan = %s", body)
	}
	run := filepath.Join(cfg.Path, "docs", "run1")
	if err := os.MkdirAll(run, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(run, "manifest.json"), []byte(`{"version":99,"job_name":"docs"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if body := scan(); !strings.Contains(body, `"storage_path":"docs/run1","job_name":"docs","reason":"unsupported_format"`) {
		t.Errorf("scan = %s", body)
	}
}
