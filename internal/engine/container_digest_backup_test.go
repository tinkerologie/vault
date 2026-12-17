package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	containertypes "github.com/moby/moby/api/types/container"
	imagetypes "github.com/moby/moby/api/types/image"
	mounttypes "github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
	"github.com/tinkerologie/vault/internal/dedup"
)

func testContainerWithVolume(t *testing.T, imageTag, imageID string) containertypes.InspectResponse {
	t.Helper()
	volDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(volDir, "data.txt"), []byte("payload"), 0600); err != nil {
		t.Fatal(err)
	}
	c := dbContainer458(false, false)
	c.ID = "cid-digest"
	c.Name = "/web"
	c.Image = imageID
	c.Config.Image = imageTag
	c.Mounts = []containertypes.MountPoint{
		{Type: mounttypes.TypeBind, Source: volDir, Destination: "/data"},
	}
	return c
}

func TestContainerBackup_DigestOnlyProvesRunningImageAndOmitsArchive(t *testing.T) {
	withTestTemplatesDir(t)
	c := testContainerWithVolume(t, "nginx:1.27", "sha256:running-id")
	f := backupFake458(c)
	f.containerInspect = func(_ context.Context, _ string) (client.ContainerInspectResult, error) {
		return client.ContainerInspectResult{Container: c}, nil
	}
	var inspectedRefs []string
	f.imageInspect = func(_ context.Context, ref string) (client.ImageInspectResult, error) {
		inspectedRefs = append(inspectedRefs, ref)
		if ref == "sha256:running-id" {
			return client.ImageInspectResult{
				InspectResponse: imagetypes.InspectResponse{
					ID:          "sha256:running-id",
					RepoDigests: []string{"nginx@" + testDigestA},
				},
			}, nil
		}
		return client.ImageInspectResult{
			InspectResponse: imagetypes.InspectResponse{
				ID:          "sha256:newer-tag-id",
				RepoDigests: []string{"nginx@" + testDigestB},
			},
		}, nil
	}
	imageSaved := false
	f.imageSave = func(_ context.Context, _ []string) (client.ImageSaveResult, error) {
		imageSaved = true
		return io.NopCloser(bytes.NewReader([]byte("tar"))), nil
	}

	destDir := t.TempDir()
	item := BackupItem{
		Type:        "container",
		Name:        "web",
		Compression: "none",
		Settings: map[string]any{
			"id":                            c.ID,
			"no_stop":                       true,
			"appdata_only":                  false,
			SettingContainerImageDigestOnly: true,
		},
	}

	res, err := (&ContainerHandler{cli: f}).Backup(t.Context(), item, destDir, noopProgress)
	if err != nil {
		t.Fatalf("Backup error = %v", err)
	}
	if imageSaved {
		t.Fatal("ImageSave was called on digest-only backup, want omitted")
	}
	if _, err := findArchive(destDir, "image.tar"); err == nil {
		t.Fatal("image.tar was written on digest-only backup, want omitted")
	}
	if len(inspectedRefs) != 1 || inspectedRefs[0] != "sha256:running-id" {
		t.Fatalf("inspectedRefs = %v, want [sha256:running-id]", inspectedRefs)
	}

	rawRef, err := os.ReadFile(filepath.Join(destDir, ContainerImageRefFile))
	if err != nil {
		t.Fatalf("reading %s: %v", ContainerImageRefFile, err)
	}
	parsed, err := ParseContainerImageRef(rawRef)
	if err != nil {
		t.Fatalf("ParseContainerImageRef: %v", err)
	}
	wantDigest := "docker.io/library/nginx@" + testDigestA
	if parsed.Image != "nginx:1.27" || parsed.Digest != wantDigest {
		t.Fatalf("parsed image_ref.json = %+v, want image=nginx:1.27 digest=%s", parsed, wantDigest)
	}
	if got := res.Meta[MetaContainerImageFormat]; got != ImageFormatDigest {
		t.Fatalf("Meta[%s] = %v, want %q", MetaContainerImageFormat, got, ImageFormatDigest)
	}
	if got := res.Meta[MetaContainerImageDigest]; got != wantDigest {
		t.Fatalf("Meta[%s] = %v, want %q", MetaContainerImageDigest, got, wantDigest)
	}
	if warn, _ := res.Meta[MetaContainerImageFallback].(string); warn != "" {
		t.Fatalf("unexpected fallback warning: %q", warn)
	}

	var sawImageRef bool
	for _, fi := range res.Files {
		if fi.Name == ContainerImageRefFile {
			sawImageRef = true
		}
	}
	if !sawImageRef {
		t.Fatalf("result.Files missing %s: %+v", ContainerImageRefFile, res.Files)
	}
}

func TestContainerBackup_DigestOnlyFallsBackToArchiveWhenDigestless(t *testing.T) {
	withTestTemplatesDir(t)
	c := testContainerWithVolume(t, "my-local-app:dev", "sha256:local-only")
	f := backupFake458(c)
	f.containerInspect = func(_ context.Context, _ string) (client.ContainerInspectResult, error) {
		return client.ContainerInspectResult{Container: c}, nil
	}
	f.imageInspect = func(_ context.Context, _ string) (client.ImageInspectResult, error) {
		return client.ImageInspectResult{
			InspectResponse: imagetypes.InspectResponse{
				ID:          "sha256:local-only",
				RepoDigests: nil,
			},
		}, nil
	}
	imageSaved := false
	f.imageSave = func(_ context.Context, _ []string) (client.ImageSaveResult, error) {
		imageSaved = true
		return io.NopCloser(bytes.NewReader([]byte("fake-image-tar"))), nil
	}

	destDir := t.TempDir()
	item := BackupItem{
		Type:        "container",
		Name:        "localapp",
		Compression: "none",
		Settings: map[string]any{
			"id":                            c.ID,
			"no_stop":                       true,
			"appdata_only":                  false,
			SettingContainerImageDigestOnly: true,
		},
	}

	res, err := (&ContainerHandler{cli: f}).Backup(t.Context(), item, destDir, noopProgress)
	if err != nil {
		t.Fatalf("Backup error = %v", err)
	}
	if !imageSaved {
		t.Fatal("ImageSave was NOT called on local digest-less fallback")
	}
	if _, err := findArchive(destDir, "image.tar"); err != nil {
		t.Fatalf("expected image.tar on fallback: %v", err)
	}
	if _, err := os.Stat(filepath.Join(destDir, ContainerImageRefFile)); !os.IsNotExist(err) {
		t.Fatalf("expected no %s on archive fallback, stat err = %v", ContainerImageRefFile, err)
	}
	if got := res.Meta[MetaContainerImageFormat]; got != ImageFormatArchive {
		t.Fatalf("Meta[%s] = %v, want %q", MetaContainerImageFormat, got, ImageFormatArchive)
	}
	if warn, _ := res.Meta[MetaContainerImageFallback].(string); warn == "" {
		t.Fatal("expected non-empty fallback warning in result.Meta")
	}
}

func TestContainerBackup_LegacyDefaultSavesArchive(t *testing.T) {
	withTestTemplatesDir(t)
	c := testContainerWithVolume(t, "nginx:1.27", "sha256:running-id")
	f := backupFake458(c)
	f.containerInspect = func(_ context.Context, _ string) (client.ContainerInspectResult, error) {
		return client.ContainerInspectResult{Container: c}, nil
	}
	imageSaved := false
	f.imageSave = func(_ context.Context, _ []string) (client.ImageSaveResult, error) {
		imageSaved = true
		return io.NopCloser(bytes.NewReader([]byte("legacy-tar"))), nil
	}

	destDir := t.TempDir()
	item := BackupItem{
		Type:        "container",
		Name:        "web",
		Compression: "none",
		Settings: map[string]any{
			"id":      c.ID,
			"no_stop": true,
		},
	}

	res, err := (&ContainerHandler{cli: f}).Backup(t.Context(), item, destDir, noopProgress)
	if err != nil {
		t.Fatalf("Backup error = %v", err)
	}
	if !imageSaved {
		t.Fatal("expected legacy default backup to call ImageSave")
	}
	if got := res.Meta[MetaContainerImageFormat]; got != ImageFormatArchive {
		t.Fatalf("Meta[%s] = %v, want %q", MetaContainerImageFormat, got, ImageFormatArchive)
	}
	if _, err := os.Stat(filepath.Join(destDir, ContainerImageRefFile)); !os.IsNotExist(err) {
		t.Fatalf("expected no %s on legacy archive backup", ContainerImageRefFile)
	}
}

func TestChunkStagedContainer_SynthesizesImageMetaFromImageRef(t *testing.T) {
	stagedDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(stagedDir, "config.json"), []byte(`{"Name":"/web","Config":{"Image":"nginx:1.27"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	ref := ContainerImageRef{
		Version:     ContainerImageRefVersion,
		Disposition: ImageDispositionDigest,
		Image:       "nginx:1.27",
		Digest:      "docker.io/library/nginx@" + testDigestA,
	}
	refBytes, _ := json.Marshal(ref)
	if err := os.WriteFile(filepath.Join(stagedDir, ContainerImageRefFile), refBytes, 0600); err != nil {
		t.Fatal(err)
	}

	repo, _, cleanup := dedup.NewTestRepoForEngine(t)
	t.Cleanup(cleanup)

	manifestID, err := ChunkStagedItem(t.Context(), BackupItem{Type: "container", Name: "web"}, stagedDir, repo, nil, StagedChunkOptions{}, noopProgress)
	if err != nil {
		t.Fatalf("ChunkStagedItem error = %v", err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatalf("repo.Flush: %v", err)
	}
	m, err := repo.GetManifest(manifestID)
	if err != nil {
		t.Fatalf("GetManifest: %v", err)
	}
	entry, ok := m.Files[containerImageMetaKey]
	if !ok || len(entry.Chunks) == 0 {
		t.Fatalf("dedup manifest missing %s when staged dir had %s", containerImageMetaKey, ContainerImageRefFile)
	}
	rawMeta, err := repo.Get(entry.Chunks[0])
	if err != nil {
		t.Fatalf("repo.Get(%s): %v", containerImageMetaKey, err)
	}
	var got imageMeta
	if err := json.Unmarshal(rawMeta, &got); err != nil {
		t.Fatalf("unmarshal synthesized imageMeta: %v", err)
	}
	if got.ImageTag != "nginx:1.27" || len(got.RepoDigests) != 1 || got.RepoDigests[0] != ref.Digest {
		t.Fatalf("synthesized imageMeta = %+v, want tag=nginx:1.27 digest=%s", got, ref.Digest)
	}

	// Malformed image_ref.json must fail chunkStagedContainer rather than silently dropping __image_meta.
	badDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(badDir, "config.json"), []byte(`{"Name":"/web","Config":{"Image":"nginx:1.27"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badDir, ContainerImageRefFile), []byte(`{"version":99}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ChunkStagedItem(t.Context(), BackupItem{Type: "container", Name: "web"}, badDir, repo, nil, StagedChunkOptions{}, noopProgress); err == nil {
		t.Fatal("expected malformed image_ref.json to fail ChunkStagedItem")
	}
}

func TestContainerBackup_DigestOnlyIncrementalImageOnlyChangeAndUnchanged(t *testing.T) {
	withTestTemplatesDir(t)

	changedSince := time.Now().Add(-1 * time.Hour).UTC()
	stale := time.Now().Add(-3 * time.Hour)
	oldCreated := time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339Nano)

	makeStaleContainer := func(t *testing.T, digest string) (containertypes.InspectResponse, *fakeDocker458, string) {
		t.Helper()
		volDir := t.TempDir()
		p := filepath.Join(volDir, "data.txt")
		if err := os.WriteFile(p, []byte("unchanged"), 0600); err != nil {
			t.Fatal(err)
		}
		for _, target := range []string{p, volDir} {
			if err := os.Chtimes(target, stale, stale); err != nil {
				t.Fatal(err)
			}
		}
		c := dbContainer458(false, false)
		c.ID = "cid-inc"
		c.Name = "/web"
		c.Created = oldCreated
		c.Image = "sha256:running-id"
		c.Config.Image = "nginx:1.27"
		c.Mounts = []containertypes.MountPoint{
			{Type: mounttypes.TypeBind, Source: volDir, Destination: "/data"},
		}
		f := backupFake458(c)
		f.containerInspect = func(_ context.Context, _ string) (client.ContainerInspectResult, error) {
			return client.ContainerInspectResult{Container: c}, nil
		}
		f.imageInspect = func(_ context.Context, _ string) (client.ImageInspectResult, error) {
			return client.ImageInspectResult{
				InspectResponse: imagetypes.InspectResponse{
					ID:          c.Image,
					RepoDigests: []string{"nginx@" + digest},
				},
			}, nil
		}
		return c, f, volDir
	}

	t.Run("image-only digest change counts as changed content even when volumes are unchanged", func(t *testing.T) {
		c, f, volDir := makeStaleContainer(t, testDigestB)
		destDir := t.TempDir()
		item := BackupItem{
			Type:        "container",
			Name:        "web",
			Compression: "none",
			Settings: map[string]any{
				"id":                            c.ID,
				"no_stop":                       true,
				"appdata_only":                  false,
				"changed_since":                 changedSince.Format(time.RFC3339),
				"prev_volume_listing_paths":     map[string][]string{volDir: {"data.txt"}},
				SettingContainerImageDigestOnly: true,
				SettingPrevImageDigest:          "docker.io/library/nginx@" + testDigestA,
			},
		}

		res, err := (&ContainerHandler{cli: f}).Backup(t.Context(), item, destDir, noopProgress)
		if err != nil {
			t.Fatalf("Backup error = %v", err)
		}
		if unchanged, _ := res.Meta[MetaUnchanged].(bool); unchanged {
			t.Fatalf("Meta[%q] = true on image-only digest change, want false/unset", MetaUnchanged)
		}
		wantDigest := "docker.io/library/nginx@" + testDigestB
		if got := res.Meta[MetaContainerImageDigest]; got != wantDigest {
			t.Fatalf("Meta[%s] = %v, want %q", MetaContainerImageDigest, got, wantDigest)
		}
		rawRef, err := os.ReadFile(filepath.Join(destDir, ContainerImageRefFile))
		if err != nil {
			t.Fatalf("reading %s: %v", ContainerImageRefFile, err)
		}
		ref, err := ParseContainerImageRef(rawRef)
		if err != nil || ref.Digest != wantDigest {
			t.Fatalf("parsed image_ref.json = %+v (err=%v), want digest %s", ref, err, wantDigest)
		}
	})

	t.Run("same digest with unchanged volumes still writes image_ref.json and marks unchanged", func(t *testing.T) {
		for _, prev := range []string{
			"docker.io/library/nginx@" + testDigestA,
			"nginx@" + testDigestA, // short canonical form must normalize to same digest
		} {
			c, f, volDir := makeStaleContainer(t, testDigestA)
			destDir := t.TempDir()
			item := BackupItem{
				Type:        "container",
				Name:        "web",
				Compression: "none",
				Settings: map[string]any{
					"id":                            c.ID,
					"no_stop":                       true,
					"appdata_only":                  false,
					"changed_since":                 changedSince.Format(time.RFC3339),
					"prev_volume_listing_paths":     map[string][]string{volDir: {"data.txt"}},
					SettingContainerImageDigestOnly: true,
					SettingPrevImageDigest:          prev,
				},
			}

			res, err := (&ContainerHandler{cli: f}).Backup(t.Context(), item, destDir, noopProgress)
			if err != nil {
				t.Fatalf("Backup(prev=%q) error = %v", prev, err)
			}
			if unchanged, _ := res.Meta[MetaUnchanged].(bool); !unchanged {
				t.Fatalf("Backup(prev=%q): Meta[%q] = %v, want true", prev, MetaUnchanged, res.Meta[MetaUnchanged])
			}
			if _, err := os.Stat(filepath.Join(destDir, ContainerImageRefFile)); err != nil {
				t.Fatalf("Backup(prev=%q): expected %s to be written on every step: %v", prev, ContainerImageRefFile, err)
			}
		}
	})
}

func TestContainerBackup_ArchiveNilConfigReturnsError(t *testing.T) {
	withTestTemplatesDir(t)

	c := dbContainer458(false, false)
	c.ID = "cid-nil-config"
	c.Name = "/nilcfg"
	c.Config = nil
	f := backupFake458(c)
	f.containerInspect = func(_ context.Context, _ string) (client.ContainerInspectResult, error) {
		return client.ContainerInspectResult{Container: c}, nil
	}

	item := BackupItem{
		Type:        "container",
		Name:        "nilcfg",
		Compression: "none",
		Settings: map[string]any{
			"id":           c.ID,
			"no_stop":      true,
			"appdata_only": false,
		},
	}
	_, err := (&ContainerHandler{cli: f}).Backup(t.Context(), item, t.TempDir(), noopProgress)
	if err == nil || !strings.Contains(err.Error(), "saving image") {
		t.Fatalf("Backup with nil Config err = %v, want clear saving image error", err)
	}
}
