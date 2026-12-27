package runner

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// A Restore Point whose manifest IDs cannot all be read never passes
// Verification, and the summary names the item (#1075).
func TestVerifyFailsOnInvalidManifestIDs(t *testing.T) {
	d, r, rp, _ := setupDedupVerifyFixture(t)
	valid := `"src":"` + hex.EncodeToString(rp.ManifestID) + `"`
	for name, tc := range map[string]struct {
		metadata string
		row      []byte
		want     string
	}{
		"malformed":              {`{"item_manifests":{` + valid + `,"plex":"zz"}}`, nil, `"plex"`},
		"wrong length":           {`{"item_manifests":{` + valid + `,"plex":"abcd"}}`, nil, `"plex"`},
		"null":                   {`{"item_manifests":{` + valid + `,"plex":null}}`, nil, `"plex"`},
		"only item invalid":      {`{"item_manifests":{"plex":"zz"}}`, nil, `"plex"`},
		"wrong row length":       {`{}`, []byte{1, 2}, `"src"`},
		"map is not an object":   {`{"item_manifests":["ab"]}`, rp.ManifestID, `"src"`},
		"unreadable metadata":    {`{not json`, rp.ManifestID, `"src"`},
		"unreadable, no row ID":  {`{not json`, nil, `"src"`},
		"null metadata, row ID":  {`null`, rp.ManifestID, `"src"`},
		"truncated item listing": {`{"item_manifests":{` + valid, rp.ManifestID, `"src"`},
	} {
		t.Run(name, func(t *testing.T) {
			point := rp
			point.Metadata, point.ManifestID = tc.metadata, tc.row
			for _, mode := range []VerifyMode{VerifyModeQuick, VerifyModeDeep} {
				id, err := r.RunVerify(point, mode)
				if err != nil {
					t.Fatal(err)
				}
				run := waitForVerifyCompletion(t, d, id, 10*time.Second)
				if run.Status != "failed" || !strings.Contains(run.ErrorSummary, tc.want) {
					t.Errorf("%s verify = %q, summary %q; want failed naming %s", mode, run.Status, run.ErrorSummary, tc.want)
				}
			}
		})
	}
}

// An empty placeholder marks a classic item and an older point has only a row
// ID. Neither is a fault.
func TestVerifyPassesWithPlaceholderAndRowID(t *testing.T) {
	d, r, rp, storageDir := setupDedupVerifyFixture(t)
	vmDir := filepath.Join(storageDir, rp.StoragePath, "vm")
	if err := os.MkdirAll(vmDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vmDir, "disk"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, metadata := range map[string]string{
		"placeholder": `{"item_manifests":{"src":"` + hex.EncodeToString(rp.ManifestID) + `","vm":""},"checksums":{"vm":{"disk":"00"}}}`,
		"row ID only": "",
	} {
		point := rp
		point.Metadata = metadata
		id, err := r.RunVerify(point, VerifyModeQuick)
		if err != nil {
			t.Fatal(err)
		}
		if run := waitForVerifyCompletion(t, d, id, 10*time.Second); run.Status != "passed" {
			t.Errorf("%s: %q (%s), want passed", name, run.Status, run.ErrorSummary)
		}
	}
}

// Pre-flight fails where the restore would refuse, and warns where the restore
// still goes ahead as a classic one.
func TestPreflightReportsUnreadableManifestMetadata(t *testing.T) {
	stubFreeSpace(t, 1<<40)
	d, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	storageDir := t.TempDir()
	run := filepath.Join(storageDir, "job1/run1/a")
	if err := os.MkdirAll(run, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(run, "a.tar"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, job := newLocalDest(t, d, storageDir, false)
	id := strings.Repeat("ab", 32)
	row, _ := hex.DecodeString(id)

	for name, tc := range map[string]struct {
		metadata string
		row      []byte
		items    []string
		status   string
		detail   string
	}{
		"unreadable, no row ID":            {metadata: `{bad`, items: []string{"a"}, status: "warn", detail: "cannot be read"},
		"unreadable, no row ID, all items": {metadata: `{bad`, status: "warn", detail: "cannot be read"},
		"unreadable with row ID":           {metadata: `{bad`, row: row, items: []string{"a"}, status: "fail", detail: `"a"`},
		"unreadable with row ID, all":      {metadata: `{bad`, row: row, status: "fail", detail: "unreadable metadata"},
		"invalid ID":                       {metadata: `{"item_manifests":{"a":"zz"}}`, items: []string{"a"}, status: "fail", detail: `"a"`},
		"invalid ID, all items":            {metadata: `{"item_manifests":{"a":"zz"}}`, status: "fail", detail: `"a"`},
		"another item is invalid":          {metadata: `{"item_manifests":{"a":"","b":"zz"}}`, items: []string{"a"}},
		"valid":                            {metadata: `{"item_manifests":{"a":"` + id + `"}}`, items: []string{"a"}},
		"classic":                          {metadata: `{"item_sizes":{"a":1}}`, items: []string{"a"}},
		"no metadata":                      {},
	} {
		t.Run(name, func(t *testing.T) {
			rp := db.RestorePoint{StoragePath: "job1/run1", SizeBytes: 1, Metadata: tc.metadata, ManifestID: tc.row}
			res := (&Runner{db: d}).PreflightRestore(t.Context(), job, rp, PreflightRestoreOptions{Items: tc.items})
			c := checkByID(res, "metadata")
			if c.Status != tc.status || !strings.Contains(c.Detail, tc.detail) {
				t.Errorf("metadata check = %+v, want status %q with %q", c, tc.status, tc.detail)
			}
			if tc.status == "fail" && res.OK {
				t.Error("pre-flight passed a restore that would be refused")
			}
		})
	}
}
