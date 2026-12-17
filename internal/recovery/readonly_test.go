package recovery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/storage"
)

// TestReadOnlyAdapterRefusesMutations checks writes and deletes never reach
// the wrapped storage, while reads still do.
func TestReadOnlyAdapterRefusesMutations(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "keep.txt"), []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	inner, err := storage.NewAdapter("local", `{"path":`+jsonString(dir)+`}`)
	if err != nil {
		t.Fatal(err)
	}
	a := readOnlyAdapter{inner: inner}

	if err := a.Write("keep.txt", strings.NewReader("changed")); !errors.Is(err, ErrReadOnly) {
		t.Errorf("Write = %v, want ErrReadOnly", err)
	}
	if err := a.WriteFrom("new.txt", func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("x")), nil }); !errors.Is(err, ErrReadOnly) {
		t.Errorf("WriteFrom = %v, want ErrReadOnly", err)
	}
	if err := a.Delete("keep.txt"); !errors.Is(err, ErrReadOnly) {
		t.Errorf("Delete = %v, want ErrReadOnly", err)
	}

	rc, err := a.Read("keep.txt")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "original" {
		t.Fatalf("file content = %q, want unchanged", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "new.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("WriteFrom created a file: %v", err)
	}

	// ReadContext / ListContext forward context and metadataReadOnlyAdapter blocks ReadContext.
	rc, err = storage.ReadContext(t.Context(), a, "keep.txt")
	if err != nil {
		t.Fatalf("ReadContext: %v", err)
	}
	_ = rc.Close()
	if entries, err := storage.ListContext(t.Context(), a, ""); err != nil || len(entries) != 1 {
		t.Fatalf("ListContext = (%+v, %v)", entries, err)
	}
	cctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := storage.ReadContext(cctx, a, "keep.txt"); !errors.Is(err, context.Canceled) {
		t.Errorf("ReadContext(cancelled) = %v, want context.Canceled", err)
	}
	if _, err := storage.ListContext(cctx, a, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("ListContext(cancelled) = %v, want context.Canceled", err)
	}
	meta := metadataReadOnlyAdapter{readOnlyAdapter: a}
	if _, err := storage.ReadContext(t.Context(), meta, "keep.txt"); !errors.Is(err, ErrReadOnly) {
		t.Errorf("metadataReadOnlyAdapter ReadContext = %v, want ErrReadOnly", err)
	}
}

func jsonString(s string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`) + `"`
}

// TestGetEvidence_OversizedDigestImageRefMetadataOnly verifies that the
// production metadata-only GetEvidence path (using metadataReadOnlyAdapter,
// zero storage Read calls) marks oversized image_ref.json (>64 KiB) and
// oversized image_ref.json.age (>128 KiB) as Broken and ineligible (#665).
func TestGetEvidence_OversizedDigestImageRefMetadataOnly(t *testing.T) {
	const digestRef = "docker.io/library/nginx@sha256:1111111111111111111111111111111111111111111111111111111111111111"

	database, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	storageRoot := t.TempDir()
	destID, err := database.CreateStorageDestination(db.StorageDestination{
		Name:   "local-ev",
		Type:   "local",
		Config: `{"path":` + jsonString(storageRoot) + `}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := database.CreateJob(db.Job{Name: "ev-job", StorageDestID: destID, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := database.CreateJobRun(db.JobRun{JobID: jobID, Status: "completed"})
	if err != nil {
		t.Fatal(err)
	}

	writeRP := func(relDir, refName string, refBytes []byte) int64 {
		t.Helper()
		itemDir := filepath.Join(storageRoot, relDir, "app")
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		files := map[string][]byte{
			"config.json":  []byte(`{"Name":"/app","Config":{"Image":"nginx:1.27"}}`),
			"volumes.json": []byte(`[]`),
			refName:        refBytes,
		}
		checksums := make(map[string]string, len(files))
		for name, data := range files {
			if err := os.WriteFile(filepath.Join(itemDir, name), data, 0o600); err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(data)
			checksums[name] = hex.EncodeToString(sum[:])
		}
		metaBytes, err := json.Marshal(map[string]any{
			"item_sizes":         map[string]int64{"app": 128},
			"item_types":         map[string]string{"app": "container"},
			"checksums":          map[string]map[string]string{"app": checksums},
			"item_image_formats": map[string]string{"app": db.ImageFormatDigest},
			"item_image_digests": map[string]string{"app": digestRef},
		})
		if err != nil {
			t.Fatal(err)
		}
		id, err := database.CreateRestorePoint(db.RestorePoint{
			JobRunID:    runID,
			JobID:       jobID,
			BackupType:  "full",
			StoragePath: relDir,
			Metadata:    string(metaBytes),
			SizeBytes:   128,
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	plainID := writeRP("containers/oversized-plain", engine.ContainerImageRefFile, make([]byte, engine.MaxContainerImageRefBytes+1))
	ageID := writeRP("containers/oversized-age", engine.ContainerImageRefFile+".age", make([]byte, 2*engine.MaxContainerImageRefBytes+1))

	item := runner.ItemSelection{ItemType: "container", ItemName: "app"}
	for _, tc := range []struct {
		name string
		id   int64
	}{
		{"oversized_plaintext_image_ref", plainID},
		{"oversized_encrypted_image_ref", ageID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev, err := GetEvidence(t.Context(), database, tc.id, item)
			if err != nil {
				t.Fatalf("GetEvidence: %v", err)
			}
			if ev.EligibleForApproval {
				t.Fatalf("%s: EligibleForApproval = true, want false; ev = %+v", tc.name, ev)
			}
			if len(ev.Chain.Steps) != 1 || ev.Chain.Steps[0].Artifacts != runner.Broken {
				t.Fatalf("%s: steps = %+v, want single Broken step", tc.name, ev.Chain.Steps)
			}
		})
	}
}
