package runner

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/bounded"
	"github.com/tinkerologie/vault/internal/storage"
)

// faultyScanAdapter fails chosen reads and listings, or cuts a read short.
type faultyScanAdapter struct {
	storage.Adapter
	readErr, bodyErr, listErr map[string]error
}

func (a *faultyScanAdapter) Read(p string) (io.ReadCloser, error) {
	if err := a.readErr[p]; err != nil {
		return nil, err
	}
	if err := a.bodyErr[p]; err != nil {
		return io.NopCloser(io.MultiReader(strings.NewReader(`{"version":`), cutReader{err})), nil
	}
	return a.Adapter.Read(p)
}

func (a *faultyScanAdapter) List(p string) ([]storage.FileInfo, error) {
	if err := a.listErr[p]; err != nil {
		return nil, err
	}
	return a.Adapter.List(p)
}

type cutReader struct{ err error }

func (r cutReader) Read([]byte) (int, error) { return 0, r.err }

// A scan reports every backup it finds but cannot offer, and still returns
// the rest (#1015).
func TestScanReportsTheBackupsItLeavesOut(t *testing.T) {
	r, d, root := setupTestRunner(t)
	dest := createLocalDest(t, d, root)
	manifest := func(job, run, body string) {
		b458WriteFile(t, filepath.Join(root, job, run, "manifest.json"), body)
	}
	manifest("jobA", "good", `{"version":2,"job_name":"jobA"}`)
	manifest("jobA", "newer", `{"version":99,"job_name":"Job A"}`)
	manifest("jobA", "envelope", `{"vault_manifest_enc":2,"key":"future"}`)
	manifest("jobA", "scheme", `{"vault_manifest_enc":1,"key":"future","algo":"x","payload":"AAAA"}`)
	manifest("jobA", "image", `{"version":3,"job_name":"jobA","item_image_formats":{"web":"hologram"}}`)
	manifest("jobA", "text", "not json")
	manifest("jobA", "null", "null")
	manifest("jobA", "denied", "{}")
	manifest("jobA", "cut", "{}")
	manifest("jobA", "large", "{}")
	manifest("hidden", "run", `{"version":2,"job_name":"hidden"}`)
	manifest("zlast", "good", `{"version":2,"job_name":"zlast"}`)
	for _, dir := range []string{"photos/album", "_vault/packs"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	secret := errors.New("dial nas.internal: password hunter2 refused")
	adapter := &faultyScanAdapter{
		Adapter: b458LocalAdapter(t, root),
		readErr: map[string]error{"jobA/denied/manifest.json": secret, "_vault/packs/manifest.json": secret},
		bodyErr: map[string]error{"jobA/cut/manifest.json": secret, "jobA/large/manifest.json": bounded.ErrTooLarge},
		listErr: map[string]error{"hidden": secret},
	}

	scan, err := ScanManifests(adapter, d, dest.ID, r.serverKey, "")
	if err != nil {
		t.Fatal(err)
	}
	var good []string
	for _, m := range scan.Manifests {
		good = append(good, m["storage_path"].(string))
	}
	if strings.Join(good, " ") != "jobA/good zlast/good" {
		t.Errorf("manifests = %v, want the two good ones", good)
	}
	want := map[string]struct {
		job    string
		reason ImportReason
	}{
		"jobA/newer":    {"Job A", ImportReasonUnsupportedFormat},
		"jobA/envelope": {"jobA", ImportReasonUnsupportedFormat},
		"jobA/scheme":   {"jobA", ImportReasonUnsupportedFormat},
		"jobA/image":    {"jobA", ImportReasonUnsupportedFormat},
		"jobA/text":     {"jobA", ImportReasonNotVaultBackup},
		"jobA/null":     {"jobA", ImportReasonNotVaultBackup},
		"jobA/large":    {"jobA", ImportReasonNotVaultBackup},
		"jobA/denied":   {"jobA", ImportReasonStorageUnreadable},
		"jobA/cut":      {"jobA", ImportReasonStorageUnreadable},
		"hidden":        {"hidden", ImportReasonStorageUnreadable},
	}
	for _, s := range scan.Skipped {
		w, ok := want[s.StoragePath]
		if !ok {
			t.Errorf("unexpected skipped entry %+v", s)
			continue
		}
		delete(want, s.StoragePath)
		if s.JobName != w.job || s.Reason != w.reason || s.Message == "" {
			t.Errorf("%s = %+v, want job %q and reason %q", s.StoragePath, s, w.job, w.reason)
		}
		if strings.Contains(s.Message, "hunter2") || strings.Contains(s.Message, "nas.internal") {
			t.Errorf("%s leaks the storage error: %q", s.StoragePath, s.Message)
		}
	}
	if len(want) != 0 {
		t.Errorf("not reported: %v", want)
	}
}
