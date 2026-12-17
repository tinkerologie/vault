package runner

import (
	"bytes"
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

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/storage"
)

const (
	testDigestHex1 = "1111111111111111111111111111111111111111111111111111111111111111"
	testDigestHex2 = "2222222222222222222222222222222222222222222222222222222222222222"
	testDigestRef1 = "docker.io/library/nginx@sha256:" + testDigestHex1
	testDigestRef2 = "docker.io/library/nginx@sha256:" + testDigestHex2
)

// metadataOnlyReadBlocker mirrors recovery.metadataReadOnlyAdapter: it exposes
// storage.Adapter (like metadataReadOnlyAdapter does) while failing the test if
// Read is ever invoked during metadata-only recovery evidence inspection.
type metadataOnlyReadBlocker struct {
	t     *testing.T
	inner storage.Adapter
}

func (b metadataOnlyReadBlocker) Write(string, io.Reader) error { return errors.New("read-only") }
func (b metadataOnlyReadBlocker) Read(p string) (io.ReadCloser, error) {
	b.t.Errorf("ADR 0009 violation: metadata-only evidence probe attempted Read(%q)", p)
	return nil, errors.New("read-only metadata adapter")
}
func (b metadataOnlyReadBlocker) Delete(string) error                       { return errors.New("read-only") }
func (b metadataOnlyReadBlocker) List(p string) ([]storage.FileInfo, error) { return b.inner.List(p) }
func (b metadataOnlyReadBlocker) Stat(p string) (storage.FileInfo, error)   { return b.inner.Stat(p) }
func (b metadataOnlyReadBlocker) TestConnection() error                     { return errors.New("read-only") }
func (b metadataOnlyReadBlocker) ReadRange(string, int64, int64) (io.ReadCloser, error) {
	b.t.Error("ADR 0009 violation: metadata-only evidence probe attempted ReadRange")
	return nil, errors.New("read-only metadata adapter")
}
func (b metadataOnlyReadBlocker) GetCapacity(ctx context.Context) (storage.Capacity, error) {
	return b.inner.GetCapacity(ctx)
}

func testSHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func testImageRefJSON(t *testing.T, image, digest string) []byte {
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

func testEncryptAge(t *testing.T, pass string, data []byte) []byte {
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

func writeClassicContainerStep(t *testing.T, fx *ctrcovRunnerFixture, relDir, backupType string, parentID int64, files map[string][]byte, formats, digests map[string]string) db.RestorePoint {
	t.Helper()
	itemDir := filepath.Join(fx.root, relDir, "app")
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	checksums := make(map[string]string, len(files))
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(itemDir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
		checksums[name] = testSHA256Hex(data)
	}
	meta := map[string]any{
		"item_sizes": map[string]int64{"app": 128},
		"item_types": map[string]string{"app": "container"},
		"checksums":  map[string]map[string]string{"app": checksums},
	}
	if len(formats) > 0 {
		meta["item_image_formats"] = formats
	}
	if len(digests) > 0 {
		meta["item_image_digests"] = digests
	}
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	rp := db.RestorePoint{
		JobRunID:             fx.runID,
		JobID:                fx.job.ID,
		BackupType:           backupType,
		ParentRestorePointID: parentID,
		StoragePath:          relDir,
		Metadata:             string(metaBytes),
		SizeBytes:            128,
	}
	id, err := fx.d.CreateRestorePoint(rp)
	if err != nil {
		t.Fatal(err)
	}
	rp.ID = id
	return rp
}

func TestInspectRecovery_ClassicDigestOnlyHealthySingleAndChain(t *testing.T) {
	fx := newCtrcovRunnerFixture(t)
	item := ItemSelection{ItemType: "container", ItemName: "app"}
	cfg := []byte(`{"Name":"/app","Config":{"Image":"nginx:1.27"},"State":{"Running":true}}`)
	vols := []byte(`[]`)

	fullFiles := map[string][]byte{
		"config.json":                cfg,
		"volumes.json":               vols,
		engine.ContainerImageRefFile: testImageRefJSON(t, "nginx:1.27", testDigestRef1),
	}
	fullRP := writeClassicContainerStep(t, fx, "containers/digest-full", "full", 0, fullFiles,
		map[string]string{"app": db.ImageFormatDigest},
		map[string]string{"app": testDigestRef1},
	)

	incrFiles := map[string][]byte{
		"config.json":                cfg,
		"volumes.json":               vols,
		engine.ContainerImageRefFile: testImageRefJSON(t, "nginx:1.27", testDigestRef2),
	}
	incrRP := writeClassicContainerStep(t, fx, "containers/digest-incr", "incremental", fullRP.ID, incrFiles,
		map[string]string{"app": db.ImageFormatDigest},
		map[string]string{"app": testDigestRef2},
	)

	encPass := "secret-passphrase"
	encFiles := map[string][]byte{
		"config.json.age":                     testEncryptAge(t, encPass, cfg),
		"volumes.json.age":                    testEncryptAge(t, encPass, vols),
		engine.ContainerImageRefFile + ".age": testEncryptAge(t, encPass, testImageRefJSON(t, "nginx:1.27", testDigestRef1)),
	}
	encRP := writeClassicContainerStep(t, fx, "containers/digest-enc", "full", 0, encFiles,
		map[string]string{"app": db.ImageFormatDigest},
		map[string]string{"app": testDigestRef1},
	)

	wrappers := map[string]func(storage.Adapter) RecoveryMetadata{
		"metadata-only": func(a storage.Adapter) RecoveryMetadata { return metadataOnlyReadBlocker{t: t, inner: a} },
		"readable":      func(a storage.Adapter) RecoveryMetadata { return a },
	}

	for wName, wrap := range wrappers {
		t.Run(wName+"/single-unencrypted", func(t *testing.T) {
			ev, err := InspectRecovery(t.Context(), fx.d, fullRP.ID, item, wrap)
			if err != nil {
				t.Fatalf("InspectRecovery: %v", err)
			}
			if !ev.EligibleForApproval || ev.ImageFormat != db.ImageFormatDigest || ev.ImageDigest != testDigestRef1 {
				t.Fatalf("evidence = %+v, want eligible digest %s", ev, testDigestRef1)
			}
			if len(ev.Chain.Steps) != 1 || ev.Chain.Steps[0].Artifacts != Confirmed ||
				ev.Chain.Steps[0].ImageFormat != db.ImageFormatDigest || ev.Chain.Steps[0].ImageDigest != testDigestRef1 {
				t.Fatalf("steps = %+v", ev.Chain.Steps)
			}
		})

		t.Run(wName+"/chain", func(t *testing.T) {
			ev, err := InspectRecovery(t.Context(), fx.d, incrRP.ID, item, wrap)
			if err != nil {
				t.Fatalf("InspectRecovery: %v", err)
			}
			if !ev.EligibleForApproval || ev.ImageFormat != db.ImageFormatDigest || ev.ImageDigest != testDigestRef2 {
				t.Fatalf("evidence = %+v, want eligible digest %s", ev, testDigestRef2)
			}
			if len(ev.Chain.Steps) != 2 ||
				ev.Chain.Steps[0].Artifacts != Confirmed || ev.Chain.Steps[0].ImageDigest != testDigestRef1 ||
				ev.Chain.Steps[1].Artifacts != Confirmed || ev.Chain.Steps[1].ImageDigest != testDigestRef2 {
				t.Fatalf("steps = %+v", ev.Chain.Steps)
			}
		})

		t.Run(wName+"/single-encrypted", func(t *testing.T) {
			ev, err := InspectRecovery(t.Context(), fx.d, encRP.ID, item, wrap)
			if err != nil {
				t.Fatalf("InspectRecovery: %v", err)
			}
			if !ev.EligibleForApproval || ev.ImageFormat != db.ImageFormatDigest || ev.ImageDigest != testDigestRef1 {
				t.Fatalf("evidence = %+v", ev)
			}
			if len(ev.Chain.Steps) != 1 || ev.Chain.Steps[0].Artifacts != Confirmed {
				t.Fatalf("steps = %+v", ev.Chain.Steps)
			}
		})
	}
}

func TestInspectRecovery_ClassicDigestOnlyFailuresAndUnsupported(t *testing.T) {
	fx := newCtrcovRunnerFixture(t)
	item := ItemSelection{ItemType: "container", ItemName: "app"}
	cfg := []byte(`{"Name":"/app","Config":{"Image":"nginx:1.27"},"State":{"Running":true}}`)
	vols := []byte(`[]`)
	validRef := testImageRefJSON(t, "nginx:1.27", testDigestRef1)

	metaOnly := func(a storage.Adapter) RecoveryMetadata { return metadataOnlyReadBlocker{t: t, inner: a} }
	readable := func(a storage.Adapter) RecoveryMetadata { return a }

	// 1. Missing image_ref.json on full digest-only point -> Missing.
	missingFull := writeClassicContainerStep(t, fx, "containers/missing-full", "full", 0,
		map[string][]byte{"config.json": cfg, "volumes.json": vols},
		map[string]string{"app": db.ImageFormatDigest},
		map[string]string{"app": testDigestRef1},
	)
	ev, err := InspectRecovery(t.Context(), fx.d, missingFull.ID, item, metaOnly)
	if err != nil {
		t.Fatal(err)
	}
	if ev.EligibleForApproval || ev.Chain.Steps[0].Artifacts != Missing {
		t.Fatalf("missing full image_ref.json: eligible=%v artifacts=%s", ev.EligibleForApproval, ev.Chain.Steps[0].Artifacts)
	}

	// 2. Missing image_ref.json on incremental digest-only step -> Missing.
	okFull := writeClassicContainerStep(t, fx, "containers/ok-full", "full", 0,
		map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: validRef},
		map[string]string{"app": db.ImageFormatDigest},
		map[string]string{"app": testDigestRef1},
	)
	missingIncr := writeClassicContainerStep(t, fx, "containers/missing-incr", "incremental", okFull.ID,
		map[string][]byte{"config.json": cfg, "volumes.json": vols},
		map[string]string{"app": db.ImageFormatDigest},
		map[string]string{"app": testDigestRef2},
	)
	ev, err = InspectRecovery(t.Context(), fx.d, missingIncr.ID, item, metaOnly)
	if err != nil {
		t.Fatal(err)
	}
	if ev.EligibleForApproval || ev.Chain.Steps[0].Artifacts != Confirmed || ev.Chain.Steps[1].Artifacts != Missing {
		t.Fatalf("missing incr image_ref.json: eligible=%v steps=%+v", ev.EligibleForApproval, ev.Chain.Steps)
	}

	// 3. Empty (0-byte) image_ref.json -> Broken.
	emptyRef := writeClassicContainerStep(t, fx, "containers/empty-ref", "full", 0,
		map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: nil},
		map[string]string{"app": db.ImageFormatDigest},
		map[string]string{"app": testDigestRef1},
	)
	ev, err = InspectRecovery(t.Context(), fx.d, emptyRef.ID, item, metaOnly)
	if err != nil {
		t.Fatal(err)
	}
	if ev.EligibleForApproval || ev.Chain.Steps[0].Artifacts != Broken {
		t.Fatalf("empty image_ref.json: eligible=%v artifacts=%s", ev.EligibleForApproval, ev.Chain.Steps[0].Artifacts)
	}

	// 4. Empty or malformed recorded digest in metadata -> Broken.
	for name, digests := range map[string]map[string]string{
		"empty-digest":     nil,
		"malformed-digest": {"app": "nginx:1.27"},
		"wrong-algo":       {"app": "nginx@md5:12345678901234567890123456789012"},
	} {
		rp := writeClassicContainerStep(t, fx, "containers/"+name, "full", 0,
			map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: validRef},
			map[string]string{"app": db.ImageFormatDigest},
			digests,
		)
		ev, err := InspectRecovery(t.Context(), fx.d, rp.ID, item, metaOnly)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if ev.EligibleForApproval || ev.Chain.Steps[0].Artifacts != Broken {
			t.Fatalf("%s: eligible=%v artifacts=%s, want Broken", name, ev.EligibleForApproval, ev.Chain.Steps[0].Artifacts)
		}
	}

	// 5. Malformed JSON in image_ref.json caught on direct readable InspectRecovery -> Broken.
	malformedJSON := writeClassicContainerStep(t, fx, "containers/malformed-json", "full", 0,
		map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: []byte(`{"version":1,"disposition":"digest","image":"nginx:1.27","digest":"not-a-digest"}`)},
		map[string]string{"app": db.ImageFormatDigest},
		map[string]string{"app": testDigestRef1},
	)
	ev, err = InspectRecovery(t.Context(), fx.d, malformedJSON.ID, item, readable)
	if err != nil {
		t.Fatal(err)
	}
	if ev.EligibleForApproval || ev.Chain.Steps[0].Artifacts != Broken {
		t.Fatalf("malformed JSON on readable inspect: eligible=%v artifacts=%s", ev.EligibleForApproval, ev.Chain.Steps[0].Artifacts)
	}

	// 6. Digest mismatch between image_ref.json and metadata caught on direct readable InspectRecovery -> Broken.
	mismatchedRef := writeClassicContainerStep(t, fx, "containers/mismatched-ref", "full", 0,
		map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: testImageRefJSON(t, "nginx:1.27", testDigestRef2)},
		map[string]string{"app": db.ImageFormatDigest},
		map[string]string{"app": testDigestRef1},
	)
	ev, err = InspectRecovery(t.Context(), fx.d, mismatchedRef.ID, item, readable)
	if err != nil {
		t.Fatal(err)
	}
	if ev.EligibleForApproval || ev.Chain.Steps[0].Artifacts != Broken {
		t.Fatalf("mismatched ref on readable inspect: eligible=%v artifacts=%s", ev.EligibleForApproval, ev.Chain.Steps[0].Artifacts)
	}

	// 7. Unsupported image format -> Broken and EligibleForApproval=false.
	unsupported := writeClassicContainerStep(t, fx, "containers/unsupported-fmt", "full", 0,
		map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: validRef},
		map[string]string{"app": "oci-v2"},
		nil,
	)
	ev, err = InspectRecovery(t.Context(), fx.d, unsupported.ID, item, metaOnly)
	if err != nil {
		t.Fatal(err)
	}
	if ev.EligibleForApproval || ev.ImageFormat != "oci-v2" || ev.Chain.Steps[0].Artifacts != Broken {
		t.Fatalf("unsupported format: eligible=%v format=%q artifacts=%s", ev.EligibleForApproval, ev.ImageFormat, ev.Chain.Steps[0].Artifacts)
	}
}

func TestInspectRecovery_LegacyArchiveAndDedupContainerFormats(t *testing.T) {
	fx := newCtrcovRunnerFixture(t)
	item := ItemSelection{ItemType: "container", ItemName: "app"}
	cfg := []byte(`{"Name":"/app","Config":{"Image":"nginx:1.27"},"State":{"Running":true}}`)
	vols := []byte(`[]`)
	metaOnly := func(a storage.Adapter) RecoveryMetadata { return metadataOnlyReadBlocker{t: t, inner: a} }

	// Legacy archive point with image.tar -> Confirmed, ImageFormat="archive".
	legacyOK := writeClassicContainerStep(t, fx, "containers/legacy-ok", "full", 0,
		map[string][]byte{"config.json": cfg, "volumes.json": vols, "image.tar": []byte("tar-bytes")},
		nil, nil,
	)
	ev, err := InspectRecovery(t.Context(), fx.d, legacyOK.ID, item, metaOnly)
	if err != nil {
		t.Fatal(err)
	}
	if !ev.EligibleForApproval || ev.ImageFormat != db.ImageFormatArchive || ev.ImageDigest != "" || ev.Chain.Steps[0].Artifacts != Confirmed {
		t.Fatalf("legacy archive OK: %+v", ev)
	}

	// Legacy archive point missing image.tar -> Missing.
	legacyMissing := writeClassicContainerStep(t, fx, "containers/legacy-missing", "full", 0,
		map[string][]byte{"config.json": cfg, "volumes.json": vols},
		nil, nil,
	)
	ev, err = InspectRecovery(t.Context(), fx.d, legacyMissing.ID, item, metaOnly)
	if err != nil {
		t.Fatal(err)
	}
	if ev.EligibleForApproval || ev.ImageFormat != db.ImageFormatArchive || ev.Chain.Steps[0].Artifacts != Missing {
		t.Fatalf("legacy archive missing image.tar: %+v", ev)
	}

	// Deduplicated container point -> ImageFormat="digest".
	dedupRP := db.RestorePoint{
		JobRunID:    fx.runID,
		JobID:       fx.job.ID,
		BackupType:  "full",
		StoragePath: "containers/dedup",
		Metadata:    `{"item_sizes":{"app":100},"item_types":{"app":"container"},"item_manifests":{"app":"` + strings.Repeat("ab", 32) + `"}}`,
	}
	dedupID, err := fx.d.CreateRestorePoint(dedupRP)
	if err != nil {
		t.Fatal(err)
	}
	ev, err = InspectRecovery(t.Context(), fx.d, dedupID, item, metaOnly)
	if err != nil {
		t.Fatal(err)
	}
	if ev.ImageFormat != db.ImageFormatDigest {
		t.Fatalf("dedup ImageFormat = %q, want %q", ev.ImageFormat, db.ImageFormatDigest)
	}
}

type stubReadErrorAdapter struct {
	storage.Adapter
	readErr error
}

func (a *stubReadErrorAdapter) Read(string) (io.ReadCloser, error) {
	return nil, a.readErr
}

func TestVerifyDigestImageRef_EdgeCases(t *testing.T) {
	if sameAdapterPointer(nil, nil) {
		t.Fatal("sameAdapterPointer(nil, nil) = true, want false")
	}
	point := db.RestorePoint{
		Metadata: `{"item_image_formats":{"app":"digest"},"item_image_digests":{"app":"` + testDigestRef1 + `"}}`,
	}
	stub := &stubReadErrorAdapter{}

	// Missing from selected.
	probe := &evidenceProbe{readable: stub, remaining: 4}
	if got := probe.verifyDigestImageRef(point, "app", nil); got != Missing {
		t.Fatalf("missing selected = %s, want Missing", got)
	}

	// Oversized file.
	oversized := []storage.FileInfo{{Path: "p/app/" + engine.ContainerImageRefFile, Size: engine.MaxContainerImageRefBytes + 1}}
	if got := probe.verifyDigestImageRef(point, "app", oversized); got != Broken {
		t.Fatalf("oversized = %s, want Broken", got)
	}

	// Exhausted probe budget.
	normal := []storage.FileInfo{{Path: "p/app/" + engine.ContainerImageRefFile, Size: 64}}
	exhausted := &evidenceProbe{readable: stub, remaining: 0}
	if got := exhausted.verifyDigestImageRef(point, "app", normal); got != Unknown {
		t.Fatalf("exhausted budget = %s, want Unknown", got)
	}

	// Read returns NotExist -> Missing.
	notExistProbe := &evidenceProbe{readable: &stubReadErrorAdapter{readErr: os.ErrNotExist}, remaining: 4}
	if got := notExistProbe.verifyDigestImageRef(point, "app", normal); got != Missing {
		t.Fatalf("read NotExist = %s, want Missing", got)
	}

	// Read returns transient error -> Unknown.
	errProbe := &evidenceProbe{readable: &stubReadErrorAdapter{readErr: errors.New("io error")}, remaining: 4}
	if got := errProbe.verifyDigestImageRef(point, "app", normal); got != Unknown {
		t.Fatalf("read error = %s, want Unknown", got)
	}

	// Metadata-only probe (readable == nil) must still enforce size bounds for
	// both plaintext image_ref.json (>64 KiB) and encrypted image_ref.json.age
	// (> maxEncryptedImageRefBytes) without issuing any storage Read calls (#665).
	metaOnlyProbe := &evidenceProbe{readable: nil, remaining: 4}
	if got := metaOnlyProbe.verifyDigestImageRef(point, "app", oversized); got != Broken {
		t.Fatalf("metadata-only oversized image_ref.json = %s, want Broken", got)
	}
	oversizedAge := []storage.FileInfo{{Path: "p/app/" + engine.ContainerImageRefFile + ".age", Size: maxEncryptedImageRefBytes + 1}}
	if got := metaOnlyProbe.verifyDigestImageRef(point, "app", oversizedAge); got != Broken {
		t.Fatalf("metadata-only oversized image_ref.json.age = %s, want Broken", got)
	}
	validAge := []storage.FileInfo{{Path: "p/app/" + engine.ContainerImageRefFile + ".age", Size: maxEncryptedImageRefBytes}}
	if got := metaOnlyProbe.verifyDigestImageRef(point, "app", validAge); got != Confirmed {
		t.Fatalf("metadata-only bounded image_ref.json.age = %s, want Confirmed", got)
	}
}

func TestInspectRecovery_MalformedNonObjectImageFormatsBroken(t *testing.T) {
	fx := newCtrcovRunnerFixture(t)
	item := ItemSelection{ItemType: "container", ItemName: "app"}
	cfg := []byte(`{"Name":"/app","Config":{"Image":"nginx:1.27"},"State":{"Running":true}}`)
	vols := []byte(`[]`)

	rp := writeClassicContainerStep(t, fx, "containers/malformed-array", "full", 0,
		map[string][]byte{
			"config.json":                cfg,
			"volumes.json":               vols,
			engine.ContainerImageRefFile: testImageRefJSON(t, "nginx:1.27", testDigestRef1),
		},
		nil, nil,
	)
	var meta map[string]any
	if err := json.Unmarshal([]byte(rp.Metadata), &meta); err != nil {
		t.Fatal(err)
	}
	meta["item_image_formats"] = []string{"oci-v2"}
	updated, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.d.Exec(`UPDATE restore_points SET metadata = ? WHERE id = ?`, string(updated), rp.ID); err != nil {
		t.Fatal(err)
	}

	metaOnly := func(a storage.Adapter) RecoveryMetadata { return metadataOnlyReadBlocker{t: t, inner: a} }
	ev, err := InspectRecovery(t.Context(), fx.d, rp.ID, item, metaOnly)
	if err != nil {
		t.Fatalf("InspectRecovery: %v", err)
	}
	if ev.EligibleForApproval {
		t.Fatalf("malformed non-object item_image_formats must not be eligible: %+v", ev)
	}
	if len(ev.Chain.Steps) != 1 || ev.Chain.Steps[0].Artifacts != Broken {
		t.Fatalf("steps = %+v, want single Broken step", ev.Chain.Steps)
	}
}
