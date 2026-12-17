package engine

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

func writeClassicDigestFixture(t *testing.T, volDir string) string {
	t.Helper()
	withTestTemplatesDir(t)
	srcDir := t.TempDir()

	cfg := map[string]any{
		"Id":    "cid-old",
		"Name":  "/web",
		"Image": "sha256:old-image",
		"Config": map[string]any{
			"Image": "nginx:1",
		},
		"State": map[string]any{
			"Running": true,
		},
		"HostConfig": map[string]any{},
		"Mounts": []map[string]any{
			{
				"Type":        "bind",
				"Source":      volDir,
				"Destination": "/data",
			},
		},
	}
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "config.json"), cfgBytes, 0600); err != nil {
		t.Fatal(err)
	}

	ref := ContainerImageRef{
		Version:     ContainerImageRefVersion,
		Disposition: ImageDispositionDigest,
		Image:       "nginx:1",
		Digest:      pinRef,
	}
	refBytes, err := json.Marshal(ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, ContainerImageRefFile), refBytes, 0600); err != nil {
		t.Fatal(err)
	}

	// Write a minimal volume tar + volumes.json so we can verify zero volume mutation on refusal.
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	body := []byte("restored-data")
	if err := tw.WriteHeader(&tar.Header{Name: "app.txt", Mode: 0600, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	volArchive := "volume_0.tar"
	if err := os.WriteFile(filepath.Join(srcDir, volArchive), buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	manifest := []volumeManifestEntry{
		{Index: 0, Source: volDir, Destination: "/data", Archive: volArchive, BackedUp: true},
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "volumes.json"), manifestBytes, 0600); err != nil {
		t.Fatal(err)
	}
	return srcDir
}

func TestClassicRestore_DigestOnlyUsesLocalCacheAndUpdatesUnraidStatus(t *testing.T) {
	seed := `{"nginx:1":{"local":"stale-sha","remote":"new-sha","status":"false"}}`
	statusPath := withUpdateStatusPath458(t, &seed)
	volDir := t.TempDir()
	srcDir := writeClassicDigestFixture(t, volDir)

	r := newImageRegistry()
	r.tags["nginx:1"] = "new-image"
	r.tags[pinRef] = "old-image" // already present locally — offline cache hit
	var createdWith string
	r.containerCreate = func(_ context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
		createdWith = r.tags[o.Config.Image]
		return client.ContainerCreateResult{ID: "c-restored"}, nil
	}
	r.containerInspect = func(_ context.Context, id string) (client.ContainerInspectResult, error) {
		if id == "c-restored" {
			return client.ContainerInspectResult{
				Container: containertypes.InspectResponse{
					ID:    "c-restored",
					Image: "old-image",
				},
			}, nil
		}
		return client.ContainerInspectResult{}, errFake458
	}

	ctx := WithRestoreTrust(t.Context(), RestoreTrust{ArtifactTrusted: true})
	restoreDest := t.TempDir()
	item := BackupItem{
		Name:     "web",
		Settings: map[string]any{"restore_destination": restoreDest},
	}
	if err := (&ContainerHandler{cli: r}).Restore(ctx, item, srcDir, noopProgress); err != nil {
		t.Fatalf("Restore error = %v", err)
	}
	if createdWith != "old-image" {
		t.Fatalf("container created with image %q, want old-image", createdWith)
	}
	if len(r.pulled) != 0 {
		t.Fatalf("expected zero pulls on local digest cache hit, got %v", r.pulled)
	}

	// Volume extracted into restoreDest.
	gotFile, err := os.ReadFile(filepath.Join(restoreDest, filepath.Base(volDir), "app.txt"))
	if err != nil || string(gotFile) != "restored-data" {
		t.Fatalf("restored volume file = %q (err=%v), want restored-data", gotFile, err)
	}

	// Unraid update-status.json refreshed with backup-time digest.
	statusBytes, err := os.ReadFile(statusPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(statusBytes), pinDigest) {
		t.Fatalf("unraid update-status.json = %s, want refreshed digest %s", statusBytes, pinDigest)
	}
}

func TestClassicRestore_DigestOnlyPullsByDigestWhenNotCached(t *testing.T) {
	volDir := t.TempDir()
	srcDir := writeClassicDigestFixture(t, volDir)

	r := newImageRegistry()
	r.tags["nginx:1"] = "new-image"
	r.remote[pinRef] = "old-image"
	var createdWith string
	r.containerCreate = func(_ context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
		createdWith = r.tags[o.Config.Image]
		return client.ContainerCreateResult{ID: "c-pulled"}, nil
	}

	ctx := WithRestoreTrust(t.Context(), RestoreTrust{ArtifactTrusted: true})
	restoreDest := t.TempDir()
	item := BackupItem{
		Name:     "web",
		Settings: map[string]any{"restore_destination": restoreDest},
	}
	if err := (&ContainerHandler{cli: r}).Restore(ctx, item, srcDir, noopProgress); err != nil {
		t.Fatalf("Restore error = %v", err)
	}
	if createdWith != "old-image" {
		t.Fatalf("container created with %q, want old-image", createdWith)
	}
	if len(r.pulled) != 1 || r.pulled[0] != pinRef {
		t.Fatalf("pulled = %v, want [%s]", r.pulled, pinRef)
	}
}

func TestClassicRestore_DigestUnavailableRefusesBeforeMutationAndAllowsExplicitApproval(t *testing.T) {
	volDir := t.TempDir()
	srcDir := writeClassicDigestFixture(t, volDir)
	restoreDest := t.TempDir()
	markerPath := filepath.Join(restoreDest, filepath.Base(volDir), "app.txt")
	if err := os.MkdirAll(filepath.Dir(markerPath), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(markerPath, []byte("untouched-live-data"), 0600); err != nil {
		t.Fatal(err)
	}

	// 1. Without allow_unpinned_image: must fail with ErrRestoreNeedsApproval
	// BEFORE ApprovalsSettled, BEFORE Docker mutations, and BEFORE writing volumes.
	r := newImageRegistry()
	r.pullErr = errors.New("registry 404 manifest unknown")
	mutatedDocker := false
	r.containerCreate = func(context.Context, client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
		mutatedDocker = true
		return client.ContainerCreateResult{}, nil
	}
	r.containerStop = func(context.Context, string) (client.ContainerStopResult, error) {
		mutatedDocker = true
		return client.ContainerStopResult{}, nil
	}
	settled := false
	ctx := WithApprovalsSettled(WithRestoreTrust(t.Context(), RestoreTrust{ArtifactTrusted: true}), func() {
		settled = true
	})
	item := BackupItem{
		Name:     "web",
		Settings: map[string]any{"restore_destination": restoreDest},
	}
	err := (&ContainerHandler{cli: r}).Restore(ctx, item, srcDir, noopProgress)
	if !errors.Is(err, ErrRestoreNeedsApproval) {
		t.Fatalf("err = %v, want ErrRestoreNeedsApproval", err)
	}
	if settled {
		t.Fatal("ApprovalsSettled was called despite ErrRestoreNeedsApproval")
	}
	if mutatedDocker {
		t.Fatal("Docker was mutated despite ErrRestoreNeedsApproval")
	}
	gotMarker, _ := os.ReadFile(markerPath)
	if string(gotMarker) != "untouched-live-data" {
		t.Fatalf("workload marker modified on refusal: got %q", gotMarker)
	}

	// 2. With allow_unpinned_image: succeeds and pulls the tag ONCE (no double pull).
	r2 := newImageRegistry()
	r2.tags["nginx:1"] = "current-tag-image"
	r2.containerCreate = func(_ context.Context, _ client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
		return client.ContainerCreateResult{ID: "c-approved"}, nil
	}
	r2.imagePull = func(_ context.Context, ref string) (client.ImagePullResponse, error) {
		r2.pulled = append(r2.pulled, ref)
		if ref == pinRef {
			return nil, errors.New("manifest unknown")
		}
		return &fakePullResponse{Reader: strings.NewReader("")}, nil
	}
	ctxApproved := WithRestoreTrust(t.Context(), RestoreTrust{
		ArtifactTrusted:    true,
		AllowUnpinnedImage: true,
	})
	if err := (&ContainerHandler{cli: r2}).Restore(ctxApproved, item, srcDir, noopProgress); err != nil {
		t.Fatalf("approved restore error = %v", err)
	}
	var tagPulls int
	for _, p := range r2.pulled {
		if p == "nginx:1" {
			tagPulls++
		}
	}
	if tagPulls != 1 {
		t.Fatalf("expected exactly 1 tag pull on approved unpinned restore, got %d (%v)", tagPulls, r2.pulled)
	}
	gotRestored, _ := os.ReadFile(markerPath)
	if string(gotRestored) != "restored-data" {
		t.Fatalf("restored workload = %q, want restored-data", gotRestored)
	}
}

func TestClassicRestore_DigestOnlyRollsBackTagOnFailure(t *testing.T) {
	volDir := t.TempDir()
	srcDir := writeClassicDigestFixture(t, volDir)

	r := newImageRegistry()
	r.tags["nginx:1"] = "prior-image"
	r.tags[pinRef] = "old-image"
	r.containerCreate = func(context.Context, client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
		return client.ContainerCreateResult{}, errors.New("create exploded")
	}

	ctx := WithRestoreTrust(t.Context(), RestoreTrust{ArtifactTrusted: true})
	item := BackupItem{
		Name:     "web",
		Settings: map[string]any{"restore_destination": t.TempDir()},
	}
	err := (&ContainerHandler{cli: r}).Restore(ctx, item, srcDir, noopProgress)
	if err == nil {
		t.Fatal("expected Restore error when containerCreate fails")
	}
	if len(r.tagged) < 2 {
		t.Fatalf("expected pin + rollback ImageTag calls, got %+v", r.tagged)
	}
	if r.tags["nginx:1"] != "prior-image" {
		t.Fatalf("tag nginx:1 after failed restore = %q, want rolled back to prior-image", r.tags["nginx:1"])
	}
}

func TestClassicRestore_MalformedImageRefRejectedOfflineAndInDrill(t *testing.T) {
	volDir := t.TempDir()
	srcDir := writeClassicDigestFixture(t, volDir)
	if err := os.WriteFile(filepath.Join(srcDir, ContainerImageRefFile), []byte(`{"version":99,"disposition":"digest"}`), 0600); err != nil {
		t.Fatal(err)
	}

	r := newImageRegistry()
	ctx := WithIsolatedDrill(WithRestoreTrust(t.Context(), RestoreTrust{ArtifactTrusted: true}))
	item := BackupItem{
		Name:     "web",
		Settings: map[string]any{"restore_destination": t.TempDir()},
	}
	if err := (&ContainerHandler{cli: r}).Restore(ctx, item, srcDir, noopProgress); err == nil {
		t.Fatal("expected malformed image_ref.json to fail isolated drill restore")
	}
	if len(r.pulled) != 0 {
		t.Fatalf("isolated drill must never pull images, got %v", r.pulled)
	}
}

func TestClassicRestore_LegacyArchiveLoadsImageTarRegression(t *testing.T) {
	volDir := t.TempDir()
	srcDir := writeClassicDigestFixture(t, volDir)
	// Replace image_ref.json with a legacy image.tar archive.
	if err := os.Remove(filepath.Join(srcDir, ContainerImageRefFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "image.tar"), []byte("fake-image-tar"), 0600); err != nil {
		t.Fatal(err)
	}

	r := newImageRegistry()
	loaded := false
	r.imageLoad = func(_ context.Context, _ io.Reader) (client.ImageLoadResult, error) {
		loaded = true
		return io.NopCloser(strings.NewReader(`{"stream":"Loaded image: nginx:1\n"}`)), nil
	}
	r.containerCreate = func(_ context.Context, _ client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
		return client.ContainerCreateResult{ID: "c-legacy"}, nil
	}

	ctx := WithRestoreTrust(t.Context(), RestoreTrust{ArtifactTrusted: true})
	item := BackupItem{
		Name:     "web",
		Settings: map[string]any{"restore_destination": t.TempDir()},
	}
	if err := (&ContainerHandler{cli: r}).Restore(ctx, item, srcDir, noopProgress); err != nil {
		t.Fatalf("legacy archive Restore error = %v", err)
	}
	if !loaded {
		t.Fatal("expected legacy archive restore to call ImageLoad")
	}
}
