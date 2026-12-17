package engine

import (
	"archive/tar"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSimpleTarFile(t *testing.T, tarPath, fileName, content string) {
	t.Helper()
	f, err := os.Create(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	hdr := &tar.Header{
		Name: fileName,
		Mode: 0o600,
		Size: int64(len(content)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func stageDrillContainerDir(t *testing.T, configImage string, imageRef []byte, writeImageRef bool) (sourceDir, mountSource string) {
	t.Helper()
	sourceDir = t.TempDir()
	mountSource = filepath.Join(t.TempDir(), "appdata")
	if err := os.MkdirAll(mountSource, 0o750); err != nil {
		t.Fatal(err)
	}
	cfg := ctrcovConfig(t, "/app", configImage, true, nil, ctrcovMount{
		Type: "bind", Source: mountSource, Destination: "/config",
	})
	archiveName := volumeArchiveBase(mountSource)
	vols, err := json.Marshal([]volumeManifestEntry{{
		Index: 0, Source: mountSource, Destination: "/config", BackedUp: true, Archive: archiveName,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sourceDir, "config.json"), cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sourceDir, "volumes.json"), vols, 0o600); err != nil {
		t.Fatal(err)
	}
	writeSimpleTarFile(t, filepath.Join(sourceDir, archiveName), "settings.conf", "hello=world\n")
	if writeImageRef {
		if err := os.WriteFile(filepath.Join(sourceDir, ContainerImageRefFile), imageRef, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return sourceDir, mountSource
}

func TestContainerRestore_IsolatedDrillDigestOnlyOffline(t *testing.T) {
	// nil Docker client guarantees zero Docker/registry calls during isolated drills.
	h := &ContainerHandler{cli: nil}
	noopProgress := func(string, int, string) {}

	t.Run("valid_digest_only_extracts_workload_offline", func(t *testing.T) {
		ref := reviewImageRefBytes(t, "nginx:1.27", reviewDigest1)
		sourceDir, _ := stageDrillContainerDir(t, "nginx:1.27", ref, true)
		sandbox := t.TempDir()
		ctx := WithIsolatedDrill(t.Context())
		item := BackupItem{
			Name:     "app",
			Type:     "container",
			Settings: map[string]any{"restore_destination": sandbox},
		}
		if err := h.Restore(ctx, item, sourceDir, noopProgress); err != nil {
			t.Fatalf("valid isolated drill failed: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(sandbox, "appdata", "settings.conf"))
		if err != nil || string(got) != "hello=world\n" {
			t.Fatalf("extracted settings.conf = (%q, %v), want hello=world", string(got), err)
		}
	})

	t.Run("corrupt_or_empty_image_ref_fails_drill", func(t *testing.T) {
		for name, payload := range map[string][]byte{
			"empty":    {},
			"bad_json": []byte(`{bad`),
			"bad_ver":  []byte(`{"version":2,"disposition":"digest","image":"nginx:1.27","digest":"` + reviewDigest1 + `"}`),
			"bad_dig":  []byte(`{"version":1,"disposition":"digest","image":"nginx:1.27","digest":"nginx:1.27"}`),
		} {
			t.Run(name, func(t *testing.T) {
				sourceDir, _ := stageDrillContainerDir(t, "nginx:1.27", payload, true)
				sandbox := t.TempDir()
				ctx := WithIsolatedDrill(t.Context())
				item := BackupItem{Name: "app", Type: "container", Settings: map[string]any{"restore_destination": sandbox}}
				err := h.Restore(ctx, item, sourceDir, noopProgress)
				if err == nil || !strings.Contains(err.Error(), ContainerImageRefFile) {
					t.Fatalf("%s: err = %v, want image_ref.json error", name, err)
				}
				if entries, _ := os.ReadDir(sandbox); len(entries) != 0 {
					t.Fatalf("%s: sandbox was mutated on error: %v", name, entries)
				}
			})
		}
	})

	t.Run("repo_mismatch_between_image_ref_and_config_fails_drill", func(t *testing.T) {
		ref := reviewImageRefBytes(t, "redis:7", reviewOther)
		sourceDir, _ := stageDrillContainerDir(t, "nginx:1.27", ref, true)
		sandbox := t.TempDir()
		ctx := WithIsolatedDrill(t.Context())
		item := BackupItem{Name: "app", Type: "container", Settings: map[string]any{"restore_destination": sandbox}}
		err := h.Restore(ctx, item, sourceDir, noopProgress)
		if err == nil || !strings.Contains(err.Error(), ContainerImageRefFile) {
			t.Fatalf("repo mismatch err = %v, want image_ref.json mismatch error", err)
		}
		if entries, _ := os.ReadDir(sandbox); len(entries) != 0 {
			t.Fatalf("sandbox mutated on mismatch: %v", entries)
		}
	})

	t.Run("missing_image_ref_when_digest_only_flagged_fails_drill", func(t *testing.T) {
		sourceDir, _ := stageDrillContainerDir(t, "nginx:1.27", nil, false)
		sandbox := t.TempDir()
		ctx := WithIsolatedDrill(t.Context())
		item := BackupItem{
			Name: "app",
			Type: "container",
			Settings: map[string]any{
				"restore_destination":           sandbox,
				SettingContainerImageDigestOnly: true,
			},
		}
		err := h.Restore(ctx, item, sourceDir, noopProgress)
		if err == nil || !strings.Contains(err.Error(), ContainerImageRefFile) {
			t.Fatalf("missing image_ref.json err = %v, want error", err)
		}
	})

	t.Run("legacy_archive_drill_without_image_tar_or_ref_succeeds", func(t *testing.T) {
		sourceDir, _ := stageDrillContainerDir(t, "nginx:1.27", nil, false)
		sandbox := t.TempDir()
		ctx := WithIsolatedDrill(t.Context())
		item := BackupItem{Name: "app", Type: "container", Settings: map[string]any{"restore_destination": sandbox}}
		if err := h.Restore(ctx, item, sourceDir, noopProgress); err != nil {
			t.Fatalf("legacy archive isolated drill failed: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(sandbox, "appdata", "settings.conf"))
		if err != nil || string(got) != "hello=world\n" {
			t.Fatalf("extracted settings.conf = (%q, %v)", string(got), err)
		}
	})
}
