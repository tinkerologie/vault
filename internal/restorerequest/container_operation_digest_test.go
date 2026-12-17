package restorerequest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/recovery"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/storage"
)

const (
	rrDigest1     = "docker.io/library/nginx@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	rrDigest2     = "docker.io/library/nginx@sha256:2222222222222222222222222222222222222222222222222222222222222222"
	rrOtherDigest = "docker.io/library/redis@sha256:3333333333333333333333333333333333333333333333333333333333333333"
)

func rrImageRef(t *testing.T, image, digest string) []byte {
	t.Helper()
	b, err := json.Marshal(engine.ContainerImageRef{
		Version:     engine.ContainerImageRefVersion,
		Disposition: engine.ImageDispositionDigest,
		Image:       image,
		Digest:      digest,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func rrEncrypt(t *testing.T, pass string, data []byte) []byte {
	t.Helper()
	rc, err := crypto.EncryptReader(pass, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	out, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func rrSeedPoint(t *testing.T, database *db.DB, root string, jobID, runID, parentID int64, relPath, backupType string, files map[string][]byte, formats, digests map[string]string) db.RestorePoint {
	t.Helper()
	dir := filepath.Join(root, relPath, "app")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	checksums := map[string]string{}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		checksums[name] = hex.EncodeToString(sum[:])
	}
	meta := map[string]any{
		"item_sizes": map[string]int64{"app": 64},
		"item_types": map[string]string{"app": "container"},
		"checksums":  map[string]map[string]string{"app": checksums},
	}
	if len(formats) > 0 {
		meta["item_image_formats"] = formats
	}
	if len(digests) > 0 {
		meta["item_image_digests"] = digests
	}
	rawMeta, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	rp := db.RestorePoint{
		JobRunID:             runID,
		JobID:                jobID,
		BackupType:           backupType,
		ParentRestorePointID: parentID,
		StoragePath:          relPath,
		Metadata:             string(rawMeta),
		SizeBytes:            64,
	}
	id, err := database.CreateRestorePoint(rp)
	if err != nil {
		t.Fatal(err)
	}
	rp.ID = id
	return rp
}

func TestRestoreRequest_ClassicDigestOnlyParityAndApprovalGate(t *testing.T) {
	database, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	root := t.TempDir()
	destCfg, _ := json.Marshal(map[string]string{"path": root})
	dest := db.StorageDestination{Name: "local", Type: "local", Config: string(destCfg)}
	if dest.ID, err = database.CreateStorageDestination(dest); err != nil {
		t.Fatal(err)
	}
	job := db.Job{Name: "containers", Enabled: true, StorageDestID: dest.ID}
	if job.ID, err = database.CreateJob(job); err != nil {
		t.Fatal(err)
	}
	runID, err := database.CreateJobRun(db.JobRun{JobID: job.ID, Status: "completed"})
	if err != nil {
		t.Fatal(err)
	}

	cfg := []byte(`{"Name":"/app","Config":{"Image":"nginx:1.27"},"State":{"Running":true}}`)
	vols := []byte(`[]`)
	r := runner.New(database, nil, nil)
	svc := New(database, nil, &sync.Mutex{}, r, nil, nil)

	// 1. Multi-step digest-only chain: RecoveryEvidence and RestoreRequest Review agree.
	fullRP := rrSeedPoint(t, database, root, job.ID, runID, 0, "containers/full", "full",
		map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: rrImageRef(t, "nginx:1.27", rrDigest1)},
		map[string]string{"app": db.ImageFormatDigest},
		map[string]string{"app": rrDigest1},
	)
	incrRP := rrSeedPoint(t, database, root, job.ID, runID, fullRP.ID, "containers/incr", "incremental",
		map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: rrImageRef(t, "nginx:1.27", rrDigest2)},
		map[string]string{"app": db.ImageFormatDigest},
		map[string]string{"app": rrDigest2},
	)

	itemSel := runner.ItemSelection{ItemType: "container", ItemName: "app"}
	ev, err := recovery.GetEvidence(t.Context(), database, incrRP.ID, itemSel)
	if err != nil {
		t.Fatalf("GetEvidence: %v", err)
	}
	op, err := svc.capture(t.Context(), Input{JobID: job.ID, RestorePointID: incrRP.ID, ItemName: "app", ItemType: "container", WriteMode: "replace"}, "")
	if err != nil {
		t.Fatalf("capture digest chain: %v", err)
	}
	if !ev.EligibleForApproval || !op.Eligible {
		t.Fatalf("eligible mismatch: ev=%+v op=%+v", ev, op.Review)
	}
	if op.Container == nil || op.Container.ImageFormat != engine.ImageFormatDigest || op.Container.ImageDigest != rrDigest2 {
		t.Fatalf("op.Container = %+v, want digest %s", op.Container, rrDigest2)
	}
	if ev.ImageFormat != op.Container.ImageFormat || ev.ImageDigest != op.Container.ImageDigest {
		t.Fatalf("evidence (%s, %s) disagrees with review (%s, %s)", ev.ImageFormat, ev.ImageDigest, op.Container.ImageFormat, op.Container.ImageDigest)
	}
	if !slices.Contains(op.Effects, "pin_saved_image") || slices.Contains(op.Effects, "load_saved_image") {
		t.Fatalf("effects = %v, want pin_saved_image without load_saved_image", op.Effects)
	}

	// 2. Encrypted digest-only point: locked until passphrase provided, then reveals format + digest.
	pass := "enc-passphrase"
	encRP := rrSeedPoint(t, database, root, job.ID, runID, 0, "containers/enc", "full",
		map[string][]byte{
			"config.json.age":                     rrEncrypt(t, pass, cfg),
			"volumes.json.age":                    rrEncrypt(t, pass, vols),
			engine.ContainerImageRefFile + ".age": rrEncrypt(t, pass, rrImageRef(t, "nginx:1.27", rrDigest1)),
		},
		map[string]string{"app": db.ImageFormatDigest},
		map[string]string{"app": rrDigest1},
	)
	locked, err := svc.capture(t.Context(), Input{JobID: job.ID, RestorePointID: encRP.ID, ItemName: "app", ItemType: "container", WriteMode: "replace"}, "")
	if err != nil {
		t.Fatalf("capture locked encrypted: %v", err)
	}
	if !locked.RequiresMetadataReview || !locked.RequiresPassphrase || !slices.Contains(locked.Reasons, "backup_metadata_locked") {
		t.Fatalf("locked encrypted op = %+v", locked.Review)
	}
	unlocked, err := svc.capture(t.Context(), Input{JobID: job.ID, RestorePointID: encRP.ID, ItemName: "app", ItemType: "container", WriteMode: "replace"}, pass)
	if err != nil {
		t.Fatalf("capture unlocked encrypted: %v", err)
	}
	if !unlocked.Eligible || unlocked.Container == nil || unlocked.Container.ImageFormat != engine.ImageFormatDigest || unlocked.Container.ImageDigest != rrDigest1 {
		t.Fatalf("unlocked encrypted op = %+v", unlocked.Review)
	}
	if !slices.Contains(unlocked.Effects, "pin_saved_image") {
		t.Fatalf("unlocked encrypted effects = %v", unlocked.Effects)
	}

	// 3. Digest mismatch between config.json and image_ref.json -> manual_restore_required (ADR 0009).
	mismatchRP := rrSeedPoint(t, database, root, job.ID, runID, 0, "containers/mismatch", "full",
		map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: rrImageRef(t, "redis:7", rrOtherDigest)},
		map[string]string{"app": db.ImageFormatDigest},
		map[string]string{"app": rrOtherDigest},
	)
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		t.Fatal(err)
	}
	objs, err := adapter.List(filepath.Join(mismatchRP.StoragePath, "app"))
	storage.CloseAdapter(adapter)
	if err != nil {
		t.Fatal(err)
	}
	mismatchOp := &Operation{Review: Review{Item: itemSel, WriteMode: "replace"}}
	mismatchOp.plan = runner.ApprovedRestorePlan{Job: job, Destination: dest, Point: mismatchRP, Item: itemSel,
		Steps: []runner.ApprovedRestoreStep{{Point: mismatchRP, Objects: objs}}}
	if err := mismatchOp.captureContainer(t.Context(), r, ""); err != nil {
		t.Fatalf("captureContainer mismatch: %v", err)
	}
	if !mismatchOp.ManualRestoreRequired || !slices.Contains(mismatchOp.Reasons, "manual_restore_required") {
		t.Fatalf("mismatch op = %+v, want manual_restore_required", mismatchOp.Review)
	}
	if mismatchOp.Container == nil || mismatchOp.Container.ImageFormat != engine.ImageFormatDigest || slices.Contains(mismatchOp.Effects, "load_saved_image") {
		t.Fatalf("mismatch container/effects = %+v / %v", mismatchOp.Container, mismatchOp.Effects)
	}

	// 4. Legacy archive point continues emitting load_saved_image and ImageFormat="archive".
	archiveRP := rrSeedPoint(t, database, root, job.ID, runID, 0, "containers/archive", "full",
		map[string][]byte{"config.json": cfg, "volumes.json": vols, "image.tar": []byte("archive-bytes")},
		nil, nil,
	)
	archiveOp, err := svc.capture(t.Context(), Input{JobID: job.ID, RestorePointID: archiveRP.ID, ItemName: "app", ItemType: "container", WriteMode: "replace"}, "")
	if err != nil {
		t.Fatalf("capture archive: %v", err)
	}
	if !archiveOp.Eligible || archiveOp.Container == nil || archiveOp.Container.ImageFormat != engine.ImageFormatArchive || archiveOp.Container.ImageDigest != "" {
		t.Fatalf("archive op = %+v", archiveOp.Review)
	}
	if !slices.Contains(archiveOp.Effects, "load_saved_image") || slices.Contains(archiveOp.Effects, "pin_saved_image") {
		t.Fatalf("archive effects = %v", archiveOp.Effects)
	}
}
