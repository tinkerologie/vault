package runner

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/pbs"
)

// TestLivePBSImportOfHostileSnapshots stores what somebody with write access to a
// real datastore can store, and looks at what a scan costs and says.
func TestLivePBSImportOfHostileSnapshots(t *testing.T) {
	if os.Getenv("VAULT_PBS_TEST_ADDR") == "" {
		t.Skip("needs a real PBS")
	}
	f := newPBSFixture(t, pbsServer(t))
	now := time.Now().Unix()
	put := func(at int64, manifest []byte) {
		t.Helper()
		ref := pbs.Ref{Group: pbs.Group{Type: "host", ID: "srv-job-7"}, Time: at}
		b, err := f.client.StartBackup(t.Context(), ref)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		t.Cleanup(func() { _ = f.client.Forget(context.Background(), ref) })
		if _, err := b.AddArchive(t.Context(), "folder-docs", pbs.Dir(t.TempDir())); err != nil {
			t.Fatal(err)
		}
		if err := b.AddBlob(t.Context(), "vault-manifest.json", manifest); err != nil {
			t.Fatal(err)
		}
		if err := b.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	honest := func(at int64) []byte {
		return hostileManifest(func(_, record map[string]any) { record["backup_time"] = at })
	}
	put(now-1000, honest(now-1000))
	zeros, objects := make([]byte, 100<<20), []byte(`{"x":[`+strings.Repeat(`{},`, 2_700_000)+`{}]}`)
	for i := range int64(8) {
		put(now-900+2*i, zeros)
		put(now-899+2*i, objects)
	}
	// PBS takes no backup time from the future, so one needs a wrong clock there,
	// or a write around the API.
	if _, err := f.client.StartBackup(t.Context(), pbs.Ref{Group: pbs.Group{Type: "host", ID: "srv-job-7"}, Time: now + 30*24*3600}); err == nil {
		t.Error("PBS takes a backup time from the future")
	}

	var scan ManifestScan
	grew := peakHeap(func() { scan = f.scan() })
	t.Logf("the heap grew by %d MiB", grew>>20)
	if grew > 400<<20 {
		t.Errorf("the heap grew by %d MiB", grew>>20)
	}
	mine, damaged := 0, 0
	for _, m := range scan.Manifests {
		if m["server_id"] == "srv" {
			mine++
		}
	}
	for _, s := range scan.Skipped {
		if strings.HasPrefix(s.StoragePath, "host/srv-job-7/") && s.Reason == ImportReasonChanged {
			damaged++
		}
	}
	if mine != 1 || damaged != 16 {
		t.Errorf("%d offered, %d damaged: %+v", mine, damaged, scan.Skipped)
	}
}
