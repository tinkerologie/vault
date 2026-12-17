package engine

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/tinkerologie/vault/internal/bounded"
	"github.com/tinkerologie/vault/internal/dedup"
)

const (
	reviewDigest1 = "docker.io/library/nginx@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	reviewDigest2 = "docker.io/library/nginx@sha256:2222222222222222222222222222222222222222222222222222222222222222"
	reviewOther   = "docker.io/library/redis@sha256:3333333333333333333333333333333333333333333333333333333333333333"
)

func reviewImageRefBytes(t *testing.T, image, digest string) []byte {
	t.Helper()
	b, err := json.Marshal(ContainerImageRef{
		Version:     ContainerImageRefVersion,
		Disposition: ImageDispositionDigest,
		Image:       image,
		Digest:      digest,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestReviewClassicRestore_DigestOnlySingleAndChain(t *testing.T) {
	dir := t.TempDir()
	config := ctrcovConfig(t, "/app", "nginx:1.27", true, nil, ctrcovMount{Type: "bind", Source: dir, Destination: "/config"})
	vols := ctrcovJSON(t, []volumeManifestEntry{{Index: 0, Source: dir, BackedUp: true, Archive: volumeArchiveBase(dir)}})
	ref1 := reviewImageRefBytes(t, "nginx:1.27", reviewDigest1)
	ref2 := reviewImageRefBytes(t, "nginx:1.27", reviewDigest2)

	h := &ContainerHandler{cli: &fakeDocker458{}}

	// Single-point digest-only.
	step1 := ContainerBackupMetadata{
		Inspect:  config,
		Volumes:  vols,
		ImageRef: ref1,
		Files:    []string{"config.json", "volumes.json", ContainerImageRefFile, volumeArchiveBase(dir)},
	}
	rev1, err := h.ReviewClassicRestore(trustedCtrcovContext(t), BackupItem{Name: "app"}, []ContainerBackupMetadata{step1}, "", false)
	if err != nil {
		t.Fatalf("single digest-only ReviewClassicRestore: %v", err)
	}
	if rev1.Effects.ImageFormat != ImageFormatDigest || rev1.Effects.ImageDigest != reviewDigest1 {
		t.Fatalf("effects = %+v, want digest %s", rev1.Effects, reviewDigest1)
	}
	if rev1.ImageRefDigest != sha256.Sum256(ref1) {
		t.Fatalf("ImageRefDigest mismatch")
	}

	// Multi-step chain: newest step's image_ref.json wins.
	step2 := ContainerBackupMetadata{
		Inspect:  config,
		Volumes:  vols,
		ImageRef: ref2,
		Files:    []string{"config.json", "volumes.json", ContainerImageRefFile, volumeArchiveBase(dir)},
	}
	rev2, err := h.ReviewClassicRestore(trustedCtrcovContext(t), BackupItem{Name: "app"}, []ContainerBackupMetadata{step1, step2}, "", false)
	if err != nil {
		t.Fatalf("chained digest-only ReviewClassicRestore: %v", err)
	}
	if rev2.Effects.ImageFormat != ImageFormatDigest || rev2.Effects.ImageDigest != reviewDigest2 {
		t.Fatalf("chained effects = %+v, want digest %s", rev2.Effects, reviewDigest2)
	}
	if rev2.ImageRefDigest != sha256.Sum256(ref2) {
		t.Fatalf("chained ImageRefDigest mismatch")
	}

	// matches() rejects differing ImageRefDigest or ImageFormat.
	if rev1.matches(rev2) {
		t.Fatal("reviews with different image_ref.json digests must not match")
	}
	tampered := rev1
	tampered.ImageRefDigest[0] ^= 0xff
	if rev1.matches(tampered) {
		t.Fatal("reviews with tampered ImageRefDigest must not match")
	}

	// Legacy archive point reports ImageFormat="archive".
	archiveStep := ContainerBackupMetadata{
		Inspect: config,
		Volumes: vols,
		Files:   []string{"config.json", "volumes.json", "image.tar", volumeArchiveBase(dir)},
	}
	revArchive, err := h.ReviewClassicRestore(trustedCtrcovContext(t), BackupItem{Name: "app"}, []ContainerBackupMetadata{archiveStep}, "", false)
	if err != nil {
		t.Fatalf("archive ReviewClassicRestore: %v", err)
	}
	if revArchive.Effects.ImageFormat != ImageFormatArchive || revArchive.Effects.ImageDigest != "" {
		t.Fatalf("archive effects = %+v, want archive format", revArchive.Effects)
	}
	if rev1.matches(revArchive) {
		t.Fatal("digest-only and archive reviews must not match")
	}
}

func TestReviewClassicRestore_DigestOnlyValidationAndApprovalGate(t *testing.T) {
	dir := t.TempDir()
	config := ctrcovConfig(t, "/app", "nginx:1.27", true, nil, ctrcovMount{Type: "bind", Source: dir, Destination: "/config"})
	vols := ctrcovJSON(t, []volumeManifestEntry{{Index: 0, Source: dir, BackedUp: true, Archive: volumeArchiveBase(dir)}})
	h := &ContainerHandler{cli: &fakeDocker458{}}

	for name, step := range map[string]ContainerBackupMetadata{
		"listed but missing bytes": {
			Inspect: config, Volumes: vols,
			Files: []string{"config.json", "volumes.json", ContainerImageRefFile, volumeArchiveBase(dir)},
		},
		"empty bytes": {
			Inspect: config, Volumes: vols, ImageRef: []byte{},
			Files: []string{"config.json", "volumes.json", ContainerImageRefFile, volumeArchiveBase(dir)},
		},
		"malformed json": {
			Inspect: config, Volumes: vols, ImageRef: []byte(`{bad`),
			Files: []string{"config.json", "volumes.json", ContainerImageRefFile, volumeArchiveBase(dir)},
		},
		"neither archive nor ref": {
			Inspect: config, Volumes: vols,
			Files: []string{"config.json", "volumes.json", volumeArchiveBase(dir)},
		},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := h.ReviewClassicRestore(trustedCtrcovContext(t), BackupItem{Name: "app"}, []ContainerBackupMetadata{step}, "", false); err == nil {
				t.Fatalf("%s: expected error, got nil", name)
			}
		})
	}

	// Valid image_ref.json whose repo disagrees with config.json -> ErrRestoreNeedsApproval.
	mismatchStep := ContainerBackupMetadata{
		Inspect:  config,
		Volumes:  vols,
		ImageRef: reviewImageRefBytes(t, "redis:7", reviewOther),
		Files:    []string{"config.json", "volumes.json", ContainerImageRefFile, volumeArchiveBase(dir)},
	}
	rev, err := h.ReviewClassicRestore(trustedCtrcovContext(t), BackupItem{Name: "app"}, []ContainerBackupMetadata{mismatchStep}, "", false)
	if !errors.Is(err, ErrRestoreNeedsApproval) {
		t.Fatalf("mismatch err = %v, want ErrRestoreNeedsApproval", err)
	}
	if rev.Effects.ImageFormat != ImageFormatDigest || rev.Effects.ImageDigest != "" {
		t.Fatalf("mismatch effects = %+v", rev.Effects)
	}
}

type stubChunkedReviewRepo struct {
	blobs map[dedup.ID][]byte
}

func (r stubChunkedReviewRepo) Get(id dedup.ID) ([]byte, error) {
	b, ok := r.blobs[id]
	if !ok {
		return nil, os.ErrNotExist
	}
	return b, nil
}

func (r stubChunkedReviewRepo) GetManifest(dedup.ID) (dedup.Manifest, error) {
	return dedup.Manifest{}, os.ErrNotExist
}

func TestReviewChunkedRestore_SetsDigestImageFormat(t *testing.T) {
	config := ctrcovConfig(t, "/app", "nginx:1.27", true, nil)
	metaBytes, _ := json.Marshal(imageMeta{ImageTag: "nginx:1.27", RepoDigests: []string{reviewDigest1}})
	cfgID := dedup.ID{1}
	metaID := dedup.ID{2}
	manifest := dedup.Manifest{
		Files: map[string]dedup.ManifestEntry{
			containerInspectKey:   {Size: int64(len(config)), Chunks: []dedup.ID{cfgID}},
			containerImageMetaKey: {Size: int64(len(metaBytes)), Chunks: []dedup.ID{metaID}},
		},
	}
	repo := stubChunkedReviewRepo{blobs: map[dedup.ID][]byte{cfgID: config, metaID: metaBytes}}
	h := &ContainerHandler{cli: &fakeDocker458{}}
	rev, err := h.ReviewChunkedRestore(trustedCtrcovContext(t), BackupItem{Name: "app"}, manifest, repo, "", false)
	if err != nil {
		t.Fatalf("ReviewChunkedRestore: %v", err)
	}
	if rev.Effects.ImageFormat != ImageFormatDigest || rev.Effects.ImageDigest != reviewDigest1 {
		t.Fatalf("chunked effects = %+v, want digest %s", rev.Effects, reviewDigest1)
	}
}

func TestReadStagedContainerMetadata_IncludesImageRef(t *testing.T) {
	dir := t.TempDir()
	refBytes := reviewImageRefBytes(t, "nginx:1.27", reviewDigest1)
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ContainerImageRefFile), refBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	meta, err := readStagedContainerMetadata(dir)
	if err != nil {
		t.Fatalf("readStagedContainerMetadata: %v", err)
	}
	if string(meta.ImageRef) != string(refBytes) {
		t.Fatalf("ImageRef = %q, want %q", meta.ImageRef, refBytes)
	}

	// Oversized image_ref.json (>64 KiB) must be rejected with bounded.ErrTooLarge (#665).
	if err := os.WriteFile(filepath.Join(dir, ContainerImageRefFile), make([]byte, MaxContainerImageRefBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readStagedContainerMetadata(dir); !errors.Is(err, bounded.ErrTooLarge) {
		t.Fatalf("oversized staged image_ref.json err = %v, want bounded.ErrTooLarge", err)
	}
}
