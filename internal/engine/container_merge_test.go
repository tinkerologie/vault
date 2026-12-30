package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMergeContainerChainStagingOverlaysVolumes is the regression test for the
// classic-path half of issue #320. The full step's volume_0.tar holds old.txt;
// the differential step's volume_0.tar holds only new.txt. Merging must produce
// a single volume_0.tar containing BOTH, so the engine's ContainerHandler.Restore
// (which untars the merged archive once) restores the complete volume.
func TestMergeContainerChainStagingOverlaysVolumes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		setup      func(t *testing.T) (stepDirs []string, wantConfig string)
		wantVolume []string
	}{
		{
			name: "differential step's partial volume overlays the full step's",
			setup: func(t *testing.T) ([]string, string) {
				// Full step: old.txt only.
				fullDir := t.TempDir()
				fullVol := filepath.Join(fullDir, "volroot")
				if err := os.MkdirAll(fullVol, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(fullVol, "old.txt"), []byte("old"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := tarDirectory(context.Background(), fullVol, filepath.Join(fullDir, "volume_0.tar"), nil, CompressionNone); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(fullDir, "config.json"), []byte(`{"full":true}`), 0o600); err != nil {
					t.Fatal(err)
				}

				// Differential step: new.txt only.
				diffDir := t.TempDir()
				diffVol := filepath.Join(diffDir, "volroot")
				if err := os.MkdirAll(diffVol, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(diffVol, "new.txt"), []byte("new"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := tarDirectory(context.Background(), diffVol, filepath.Join(diffDir, "volume_0.tar"), nil, CompressionNone); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(diffDir, "config.json"), []byte(`{"diff":true}`), 0o600); err != nil {
					t.Fatal(err)
				}
				return []string{fullDir, diffDir}, `{"diff":true}`
			},
			wantVolume: []string{"old.txt", "new.txt"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stepDirs, wantConfig := tt.setup(t)
			outDir := t.TempDir()
			if err := MergeContainerChainStaging(context.Background(), stepDirs, outDir); err != nil {
				t.Fatalf("MergeContainerChainStaging() error = %v", err)
			}
			// config.json comes from the newest step.
			assertMergedFile(t, outDir, "config.json", wantConfig)
			assertMergedVolumeHas(t, outDir, tt.wantVolume...)
		})
	}
}

// TestMergeCopyFilePreservesMode verifies mergeCopyFile copies the source's
// permission bits rather than defaulting to 0644 (issue #320 review feedback).
func TestMergeCopyFilePreservesMode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		mode    os.FileMode
		content string
	}{
		{
			name:    "0600 source mode and content are copied",
			mode:    0o600,
			content: `{"a":1}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(src, []byte(tt.content), tt.mode); err != nil {
				t.Fatal(err)
			}

			dst := filepath.Join(t.TempDir(), "config.json")
			if err := mergeCopyFile(src, dst); err != nil {
				t.Fatalf("mergeCopyFile: %v", err)
			}

			info, err := os.Stat(dst)
			if err != nil {
				t.Fatalf("stat dst: %v", err)
			}
			if info.Mode().Perm() != tt.mode {
				t.Errorf("dst mode = %o, want %o", info.Mode().Perm(), tt.mode)
			}

			data, err := os.ReadFile(dst)
			if err != nil {
				t.Fatalf("read dst: %v", err)
			}
			if string(data) != tt.content {
				t.Errorf("dst content = %q, want %q", string(data), tt.content)
			}
		})
	}
}

// TestMergeContainerChainStagingSidecarsAndImage exercises the non-volume parts
// of MergeContainerChainStaging that the overlay regression test does not
// reach: plain sidecar files (config.json / template.xml / volumes.json)
// newest-step-wins, and image.tar located across steps regardless of its
// compression suffix (issue #320).
func TestMergeContainerChainStagingSidecarsAndImage(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(t *testing.T) (stepDirs []string, outDir string)
		verify func(t *testing.T, outDir string)
	}{
		{
			name: "all sidecars plus plain image copied, newest config wins",
			setup: func(t *testing.T) ([]string, string) {
				full := t.TempDir()
				diff := t.TempDir()
				for _, f := range []struct{ name, content string }{
					{"config.json", `{"full":true}`},
					{"template.xml", "<template/>"},
					{"volumes.json", `[]`}, // volumes.json is a top-level array of entries
					{"image.tar", "image-bytes"},
				} {
					if err := os.WriteFile(filepath.Join(full, f.name), []byte(f.content), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(diff, "config.json"), []byte(`{"diff":true}`), 0o600); err != nil {
					t.Fatal(err)
				}
				return []string{full, diff}, t.TempDir()
			},
			verify: func(t *testing.T, outDir string) {
				assertMergedFile(t, outDir, "config.json", `{"diff":true}`)
				assertMergedFile(t, outDir, "template.xml", "<template/>")
				assertMergedFile(t, outDir, "volumes.json", `[]`)
				assertMergedFile(t, outDir, "image.tar", "image-bytes")
			},
		},
		{
			name: "gzip-suffixed image archive located via findArchive",
			setup: func(t *testing.T) ([]string, string) {
				full := t.TempDir()
				if err := os.WriteFile(filepath.Join(full, "image.tar.gz"), []byte("gz-image-bytes"), 0o600); err != nil {
					t.Fatal(err)
				}
				return []string{full}, t.TempDir()
			},
			verify: func(t *testing.T, outDir string) {
				assertMergedFile(t, outDir, "image.tar.gz", "gz-image-bytes")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stepDirs, outDir := tt.setup(t)
			if err := MergeContainerChainStaging(context.Background(), stepDirs, outDir); err != nil {
				t.Fatalf("MergeContainerChainStaging() error = %v", err)
			}
			tt.verify(t, outDir)
		})
	}
}

// TestMergeContainerChainStagingVolumeOverlay exercises the volume-archive
// overlay across chain steps: compression-suffixed volumes (volume_0.tar.gz)
// are normalised to their plain base name before merging, and a step that
// omits a volume archive (unchanged) is skipped rather than failing the merge
// (issue #320).
func TestMergeContainerChainStagingVolumeOverlay(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(t *testing.T) (stepDirs []string, outDir string)
		verify func(t *testing.T, outDir string)
	}{
		{
			name: "gzip-suffixed volumes overlay oldest-first",
			setup: func(t *testing.T) ([]string, string) {
				full := t.TempDir()
				diff := t.TempDir()
				writeTestVolume(t, full, "volume_0.tar.gz", CompressionGzip, map[string]string{"old.txt": "old"})
				writeTestVolume(t, diff, "volume_0.tar.gz", CompressionGzip, map[string]string{"new.txt": "new"})
				return []string{full, diff}, t.TempDir()
			},
			verify: func(t *testing.T, outDir string) {
				assertMergedVolumeHas(t, outDir, "old.txt", "new.txt")
			},
		},
		{
			name: "middle step omitting the volume is skipped",
			setup: func(t *testing.T) ([]string, string) {
				full := t.TempDir()
				mid := t.TempDir()
				diff := t.TempDir()
				writeTestVolume(t, full, "volume_0.tar", CompressionNone, map[string]string{"old.txt": "old"})
				writeTestVolume(t, diff, "volume_0.tar", CompressionNone, map[string]string{"new.txt": "new"})
				return []string{full, mid, diff}, t.TempDir()
			},
			verify: func(t *testing.T, outDir string) {
				assertMergedVolumeHas(t, outDir, "old.txt", "new.txt")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stepDirs, outDir := tt.setup(t)
			if err := MergeContainerChainStaging(context.Background(), stepDirs, outDir); err != nil {
				t.Fatalf("MergeContainerChainStaging() error = %v", err)
			}
			tt.verify(t, outDir)
		})
	}
}

// TestMergeContainerChainStagingErrors exercises the error paths of
// MergeContainerChainStaging: merge-dir creation failure, a sidecar that
// cannot be copied, a corrupt volume archive, and an unreadable step dir.
func TestMergeContainerChainStagingErrors(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T) (stepDirs []string, outDir string)
		wantErr string
	}{
		{
			name: "out dir creation fails",
			setup: func(t *testing.T) ([]string, string) {
				blocker := filepath.Join(t.TempDir(), "file")
				if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				return []string{t.TempDir()}, filepath.Join(blocker, "sub", "dir")
			},
			wantErr: "creating merge dir",
		},
		{
			name: "sidecar copy fails",
			setup: func(t *testing.T) ([]string, string) {
				step := t.TempDir()
				if err := os.MkdirAll(filepath.Join(step, "config.json"), 0o755); err != nil {
					t.Fatal(err)
				}
				return []string{step}, t.TempDir()
			},
			wantErr: "merge sidecar config.json",
		},
		{
			name: "corrupt volume archive fails extraction",
			setup: func(t *testing.T) ([]string, string) {
				step := t.TempDir()
				if err := os.WriteFile(filepath.Join(step, "volume_0.tar"), []byte("this is not a tar archive"), 0o644); err != nil {
					t.Fatal(err)
				}
				return []string{step}, t.TempDir()
			},
			wantErr: "extracting volume_0.tar",
		},
		{
			name: "image archive copy fails",
			setup: func(t *testing.T) ([]string, string) {
				step := t.TempDir()
				if err := os.MkdirAll(filepath.Join(step, "image.tar"), 0o755); err != nil {
					t.Fatal(err)
				}
				return []string{step}, t.TempDir()
			},
			wantErr: "merge image archive",
		},
		{
			name: "inherited older image archive copy fails",
			setup: func(t *testing.T) ([]string, string) {
				full := t.TempDir()
				inc := t.TempDir()
				if err := os.MkdirAll(filepath.Join(full, "image.tar"), 0o755); err != nil {
					t.Fatal(err)
				}
				return []string{full, inc}, t.TempDir()
			},
			wantErr: "merge image archive",
		},
		{
			name: "image metadata copy fails",
			setup: func(t *testing.T) ([]string, string) {
				step := t.TempDir()
				out := t.TempDir()
				if err := os.WriteFile(filepath.Join(step, "image.tar"), []byte("img"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(step, "image_meta.json"), []byte(`{}`), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(out, "image_meta.json"), 0o755); err != nil {
					t.Fatal(err)
				}
				return []string{step}, out
			},
			wantErr: "merge image metadata",
		},
		{
			name: "image descriptor copy fails",
			setup: func(t *testing.T) ([]string, string) {
				step := t.TempDir()
				if err := os.MkdirAll(filepath.Join(step, ContainerImageRefFile), 0o755); err != nil {
					t.Fatal(err)
				}
				return []string{step}, t.TempDir()
			},
			wantErr: "merge image descriptor",
		},
		{
			name: "work dir creation fails",
			setup: func(t *testing.T) ([]string, string) {
				step := t.TempDir()
				writeTestVolume(t, step, "volume_0.tar", CompressionNone, map[string]string{"old.txt": "old"})
				out := t.TempDir()
				if err := os.WriteFile(filepath.Join(out, "volume_0.tar.merge"), []byte("blocker"), 0o600); err != nil {
					t.Fatal(err)
				}
				return []string{step}, out
			},
			wantErr: "creating work dir",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stepDirs, outDir := tt.setup(t)
			err := MergeContainerChainStaging(context.Background(), stepDirs, outDir)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %q, want it to contain %q", err.Error(), tt.wantErr)
			}
		})
	}
}

// TestMergeContainerChainStagingUnreadableStepDir verifies that a step
// directory that cannot be read is skipped (continue) rather than aborting the
// merge, while still merging the readable steps.
func TestMergeContainerChainStagingUnreadableStepDir(t *testing.T) {
	tests := []struct {
		name string
	}{
		{
			name: "unreadable step dir is skipped and readable steps still merge",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			full := t.TempDir()
			writeTestVolume(t, full, "volume_0.tar", CompressionNone, map[string]string{"old.txt": "old"})

			outDir := t.TempDir()
			err := MergeContainerChainStaging(context.Background(), []string{full, filepath.Join(t.TempDir(), "does-not-exist")}, outDir)
			if err != nil {
				t.Fatalf("MergeContainerChainStaging() error = %v", err)
			}
			assertMergedVolumeHas(t, outDir, "old.txt")
		})
	}
}

// TestMergeCopyFileErrors exercises the error branches of mergeCopyFile:
// a missing source, an unwritable destination, and a directory source (which
// fails during the copy and must clean up the partial destination).
func TestMergeCopyFileErrors(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T) (src, dst string)
		wantErr string
	}{
		{
			name: "missing source",
			setup: func(t *testing.T) (string, string) {
				return filepath.Join(t.TempDir(), "nope"), filepath.Join(t.TempDir(), "out")
			},
			wantErr: "no such file",
		},
		{
			name: "missing parent directory",
			setup: func(t *testing.T) (string, string) {
				src := filepath.Join(t.TempDir(), "src")
				if err := os.WriteFile(src, []byte("data"), 0o600); err != nil {
					t.Fatal(err)
				}
				return src, filepath.Join(t.TempDir(), "missing-parent", "out")
			},
			wantErr: "no such file",
		},
		{
			name: "source is a directory",
			setup: func(t *testing.T) (string, string) {
				return t.TempDir(), filepath.Join(t.TempDir(), "out")
			},
			wantErr: "is a directory",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src, dst := tt.setup(t)
			err := mergeCopyFile(src, dst)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %q, want it to contain %q", err.Error(), tt.wantErr)
			}
		})
	}
}

// writeTestVolume writes a volume archive (plain or gzip-compressed) into dir,
// containing the given name→content files, by tarring a fresh source dir.
func writeTestVolume(t *testing.T, dir, name, compression string, files map[string]string) {
	t.Helper()
	root := t.TempDir()
	for n, c := range files {
		if err := os.WriteFile(filepath.Join(root, n), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := tarDirectory(context.Background(), root, filepath.Join(dir, name), nil, compression); err != nil {
		t.Fatal(err)
	}
}

// assertMergedFile asserts that outDir/name exists with the exact content want.
func assertMergedFile(t *testing.T, outDir, name, want string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(outDir, name))
	if err != nil {
		t.Fatalf("read merged %s: %v", name, err)
	}
	if string(data) != want {
		t.Fatalf("merged %s = %q, want %q", name, string(data), want)
	}
}

// assertMergedVolumeHas extracts outDir/volume_0.tar and asserts every wanted
// file name is present in the merged archive.
func assertMergedVolumeHas(t *testing.T, outDir string, want ...string) {
	t.Helper()
	extract := t.TempDir()
	if err := untarDirectory(context.Background(), filepath.Join(outDir, "volume_0.tar"), extract); err != nil {
		t.Fatalf("untar merged volume: %v", err)
	}
	for _, name := range want {
		if _, err := os.Stat(filepath.Join(extract, name)); err != nil {
			t.Errorf("merged volume missing %s: %v", name, err)
		}
	}
}

// A Restore Drill merges only the selected paths of a classic container
// chain: unselected files are never unpacked, and a volume the selection
// names nothing in is skipped (#793 R2-2).
func TestMergeContainerChainStagingSelected(t *testing.T) {
	t.Parallel()
	step := func(files map[string]map[string]string) string {
		dir := t.TempDir()
		var vols []VolumeManifestEntry
		i := 0
		for dest, contents := range files {
			src := filepath.Join(dir, "src", strings.TrimPrefix(dest, "/"))
			for name, body := range contents {
				p := filepath.Join(src, name)
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			archive := fmt.Sprintf("volume_%d.tar", i)
			if err := tarDirectory(context.Background(), src, filepath.Join(dir, archive), nil, CompressionNone); err != nil {
				t.Fatal(err)
			}
			vols = append(vols, VolumeManifestEntry{Index: i, Source: "/mnt/cache/appdata" + dest, Destination: dest, BackedUp: true, Archive: archive})
			i++
		}
		data, _ := json.Marshal(vols)
		if err := os.WriteFile(filepath.Join(dir, "volumes.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	full := step(map[string]map[string]string{"/config": {"app.db": "v1", "big.bin": "lots", "sub/x.db-wal": "w"}})
	inc := step(map[string]map[string]string{"/config": {"app.db": "v2", "big.bin": "more"}})
	out := t.TempDir()
	if err := MergeContainerChainStagingSelected(context.Background(), []string{full, inc}, out,
		[]string{"/config/app.db", "/config/sub/x.db-wal"}); err != nil {
		t.Fatal(err)
	}
	merged := filepath.Join(out, volumeArchiveBase("/mnt/cache/appdata/config"))
	extract := t.TempDir()
	if err := untarDirectory(context.Background(), merged, extract); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(extract, "app.db")); err != nil || string(b) != "v2" {
		t.Fatalf("app.db = %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(extract, "sub", "x.db-wal")); err != nil {
		t.Fatalf("selected sidecar missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(extract, "big.bin")); !os.IsNotExist(err) {
		t.Fatalf("an unselected file was merged: %v", err)
	}

	// A selection naming nothing in the volume skips it.
	out2 := t.TempDir()
	if err := MergeContainerChainStagingSelected(context.Background(), []string{full, inc}, out2, []string{"/data/other.db"}); err != nil {
		t.Fatal(err)
	}
	extract2 := t.TempDir()
	if err := untarDirectory(context.Background(), filepath.Join(out2, volumeArchiveBase("/mnt/cache/appdata/config")), extract2); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(extract2); len(entries) != 0 {
		t.Fatalf("an unselected volume was merged: %v", entries)
	}
}

// A classic chain carries the newest step's Database Dump, its metadata and
// its replay marker together, and never an older step's (Greptile #854
// round 2).
func TestMergeContainerChainStagingCarriesTheNewestDatabaseDump(t *testing.T) {
	write := func(t *testing.T, dir string, files map[string]string) {
		t.Helper()
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Run("newest step's dump, metadata and marker", func(t *testing.T) {
		full, diff, out := t.TempDir(), t.TempDir(), t.TempDir()
		write(t, full, map[string]string{"image.tar": "img", MongoDumpFile: "old", DatabaseDumpMetaFile: "old-meta"})
		write(t, diff, map[string]string{MongoDumpFile + ".zst": "new", DatabaseDumpMetaFile: "new-meta", DatabaseReplayMarker: ""})
		if err := MergeContainerChainStaging(t.Context(), []string{full, diff}, out); err != nil {
			t.Fatal(err)
		}
		assertMergedFile(t, out, MongoDumpFile+".zst", "new")
		assertMergedFile(t, out, DatabaseDumpMetaFile, "new-meta")
		assertMergedFile(t, out, DatabaseReplayMarker, "")
		if _, err := os.Stat(filepath.Join(out, MongoDumpFile)); !os.IsNotExist(err) {
			t.Fatalf("an older step's dump was staged beside the newest: %v", err)
		}
	})
	t.Run("an older step's dump is not paired with newer volumes", func(t *testing.T) {
		full, diff, out := t.TempDir(), t.TempDir(), t.TempDir()
		write(t, full, map[string]string{"image.tar": "img", RedisDumpFile: "old", DatabaseDumpMetaFile: "old-meta", DatabaseReplayMarker: ""})
		write(t, diff, map[string]string{"config.json": "{}"})
		if err := MergeContainerChainStaging(t.Context(), []string{full, diff}, out); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{RedisDumpFile, DatabaseDumpMetaFile, DatabaseReplayMarker} {
			if _, err := os.Stat(filepath.Join(out, name)); !os.IsNotExist(err) {
				t.Fatalf("%s from an older step was staged: %v", name, err)
			}
		}
	})
}

// TestMergeContainerChainStagingDigestAndArchiveSources verifies the #875
// chain staging merge rules: the newest step holding either image_ref.json or
// image.tar* selects the merged image source without ever pairing a newer
// digest-only step with an older image.tar, while preserving legacy image.tar*
// (and image_meta.json) inheritance on older archive-only chains and keeping
// image_ref.json staged during selective Restore Drills.
func TestMergeContainerChainStagingDigestAndArchiveSources(t *testing.T) {
	t.Parallel()

	writeFiles := func(t *testing.T, dir string, files map[string]string) {
		t.Helper()
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}

	refA := `{"version":1,"disposition":"digest","image":"nginx:1.27","digest":"docker.io/library/nginx@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}`
	refB := `{"version":1,"disposition":"digest","image":"nginx:1.27","digest":"docker.io/library/nginx@sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"}`

	t.Run("newest step image_ref.json wins on digest-only chain", func(t *testing.T) {
		t.Parallel()
		full, inc, out := t.TempDir(), t.TempDir(), t.TempDir()
		writeFiles(t, full, map[string]string{"config.json": `{"step":1}`, ContainerImageRefFile: refA})
		writeFiles(t, inc, map[string]string{"config.json": `{"step":2}`, ContainerImageRefFile: refB})

		if err := MergeContainerChainStaging(context.Background(), []string{full, inc}, out); err != nil {
			t.Fatalf("MergeContainerChainStaging() error = %v", err)
		}
		assertMergedFile(t, out, ContainerImageRefFile, refB)
		if _, err := findArchive(out, "image.tar"); err == nil {
			t.Fatal("unexpected image.tar in digest-only merged output")
		}
	})

	t.Run("selective drill merge still stages newest image_ref.json for offline validation", func(t *testing.T) {
		t.Parallel()
		full, inc, out := t.TempDir(), t.TempDir(), t.TempDir()
		writeFiles(t, full, map[string]string{"config.json": `{"step":1}`, ContainerImageRefFile: refA})
		writeFiles(t, inc, map[string]string{"config.json": `{"step":2}`, ContainerImageRefFile: refB})

		if err := MergeContainerChainStagingSelected(context.Background(), []string{full, inc}, out, []string{"/config/app.db"}); err != nil {
			t.Fatalf("MergeContainerChainStagingSelected() error = %v", err)
		}
		assertMergedFile(t, out, ContainerImageRefFile, refB)
	})

	t.Run("newest image_ref.json stops walk and never inherits older image.tar", func(t *testing.T) {
		t.Parallel()
		full, inc, out := t.TempDir(), t.TempDir(), t.TempDir()
		writeFiles(t, full, map[string]string{"config.json": `{"step":1}`, "image.tar": "stale-archive", "image_meta.json": `{"image_tag":"nginx:1.26"}`})
		writeFiles(t, inc, map[string]string{"config.json": `{"step":2}`, ContainerImageRefFile: refB})

		if err := MergeContainerChainStaging(context.Background(), []string{full, inc}, out); err != nil {
			t.Fatalf("MergeContainerChainStaging() error = %v", err)
		}
		assertMergedFile(t, out, ContainerImageRefFile, refB)
		if _, err := os.Stat(filepath.Join(out, "image.tar")); !os.IsNotExist(err) {
			t.Fatalf("stale ancestor image.tar must not be inherited alongside image_ref.json: %v", err)
		}
		if _, err := os.Stat(filepath.Join(out, "image_meta.json")); !os.IsNotExist(err) {
			t.Fatalf("stale ancestor image_meta.json must not be inherited alongside image_ref.json: %v", err)
		}
	})

	t.Run("legacy archive chain inherits older image.tar.gz and image_meta.json on full merge", func(t *testing.T) {
		t.Parallel()
		full, inc, out := t.TempDir(), t.TempDir(), t.TempDir()
		writeFiles(t, full, map[string]string{
			"config.json":     `{"step":1}`,
			"image.tar.gz":    "compressed-archive",
			"image_meta.json": `{"image_tag":"nginx:1.27"}`,
		})
		writeFiles(t, inc, map[string]string{"config.json": `{"step":2}`})

		if err := MergeContainerChainStaging(context.Background(), []string{full, inc}, out); err != nil {
			t.Fatalf("MergeContainerChainStaging() error = %v", err)
		}
		assertMergedFile(t, out, "image.tar.gz", "compressed-archive")
		assertMergedFile(t, out, "image_meta.json", `{"image_tag":"nginx:1.27"}`)
		if _, err := os.Stat(filepath.Join(out, ContainerImageRefFile)); !os.IsNotExist(err) {
			t.Fatalf("unexpected %s in archive chain output: %v", ContainerImageRefFile, err)
		}
	})

	t.Run("selective drill merge omits archive image.tar and does not fall through to older image_ref.json", func(t *testing.T) {
		t.Parallel()
		full, inc, out := t.TempDir(), t.TempDir(), t.TempDir()
		writeFiles(t, full, map[string]string{"config.json": `{"step":1}`, ContainerImageRefFile: refA})
		writeFiles(t, inc, map[string]string{"config.json": `{"step":2}`, "image.tar": "archive-v2", "image_meta.json": `{"image_tag":"local:v2"}`})

		if err := MergeContainerChainStagingSelected(context.Background(), []string{full, inc}, out, []string{"/config/app.db"}); err != nil {
			t.Fatalf("MergeContainerChainStagingSelected() error = %v", err)
		}
		if _, err := os.Stat(filepath.Join(out, "image.tar")); !os.IsNotExist(err) {
			t.Fatalf("selective drill merge must omit image.tar: %v", err)
		}
		if _, err := os.Stat(filepath.Join(out, ContainerImageRefFile)); !os.IsNotExist(err) {
			t.Fatalf("selective drill merge must not inherit older image_ref.json behind newer image.tar: %v", err)
		}
	})

	t.Run("missing image_ref.json in latest step refuses instead of inheriting older descriptor", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name      string
			selection []string
		}{
			{"full_merge", nil},
			{"selective_drill_merge", []string{"/config/app.db"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				full, inc, out := t.TempDir(), t.TempDir(), t.TempDir()
				writeFiles(t, full, map[string]string{"config.json": `{"step":1}`, ContainerImageRefFile: refA})
				writeFiles(t, inc, map[string]string{"config.json": `{"step":2}`})

				err := MergeContainerChainStagingSelected(context.Background(), []string{full, inc}, out, tc.selection)
				if err == nil || !strings.Contains(err.Error(), ContainerImageRefFile) {
					t.Fatalf("MergeContainerChainStagingSelected() err = %v, want missing %s error", err, ContainerImageRefFile)
				}
				if _, statErr := os.Stat(filepath.Join(out, ContainerImageRefFile)); !os.IsNotExist(statErr) {
					t.Fatalf("must not copy older %s into merged output: %v", ContainerImageRefFile, statErr)
				}
			})
		}
	})
}

// A step that skipped a volume records no mode or owner of its root. The merge
// takes them from the step that last stored the volume, not from an older one,
// and leaves every other entry alone.
func TestMergeContainerChainStagingKeepsVolumeRoots(t *testing.T) {
	stored := func(source string, mode uint32, uid int) VolumeManifestEntry {
		return VolumeManifestEntry{Source: source, Destination: source, BackedUp: true, RootMode: mode, RootUID: uid, RootGID: 100}
	}
	skipped := func(source, reason string) VolumeManifestEntry {
		return VolumeManifestEntry{Source: source, Destination: source, SkipReason: reason}
	}
	steps := [][]VolumeManifestEntry{
		{stored("/a", 0o700, 1), stored("/b", 0o755, 99), stored("/c", 0o755, 99), stored("/legacy", 0, 0), skipped("/shared", "excluded"), stored("/shared", 0o770, 7)},
		{stored("/a", 0o2775, 99), skipped("/b", SkipReasonUnchanged), stored("/c", 0o755, 99), skipped("/legacy", SkipReasonUnchanged)},
		{skipped("/a", SkipReasonUnchanged), skipped("/b", SkipReasonUnchanged), skipped("/c", "excluded"), skipped("/legacy", SkipReasonUnchanged), skipped("/new", SkipReasonUnchanged), skipped("/shared", SkipReasonUnchanged), stored("/d", 0o711, 5)},
	}
	var dirs []string
	for _, entries := range steps {
		dir := t.TempDir()
		data, err := json.Marshal(entries)
		if err != nil {
			t.Fatal(err)
		}
		files := map[string]string{"volumes.json": string(data)}
		for _, e := range entries {
			if e.BackedUp {
				files[volumeArchiveBase(e.Source)] = "x"
			}
		}
		dirs = append(dirs, stageStep(t, dir, files))
	}
	out := t.TempDir()
	if err := MergeContainerChainStaging(t.Context(), dirs, out); err != nil {
		t.Fatal(err)
	}
	merged, _, err := readVolumeManifest(out)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range merged {
		got[e.Source] = fmt.Sprintf("%o %d:%d", e.RootMode, e.RootUID, e.RootGID)
	}
	want := map[string]string{"/a": "2775 99:100", "/b": "755 99:100", "/c": "0 0:0", "/legacy": "0 0:100", "/new": "0 0:0", "/d": "711 5:100", "/shared": "770 7:100"}
	if !maps.Equal(got, want) {
		t.Errorf("merged roots = %v, want %v", got, want)
	}
}

// Only the time of a volume root changed: the step that left the volume out has
// the new time, and the merge keeps it (#1093).
func TestMergedVolumeRootHasTheNewestTime(t *testing.T) {
	old, touched := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 2, 2, 0, 0, 0, 0, time.UTC)
	first, _ := json.Marshal([]VolumeManifestEntry{{Source: "/a", BackedUp: true, RootMode: 0o755, RootModTime: old}})
	for want, recorded := range map[time.Time]time.Time{touched: touched, old: {}} {
		newest, _ := json.Marshal([]VolumeManifestEntry{{Source: "/a", SkipReason: SkipReasonUnchanged, RootModTime: recorded}})
		merged, err := completeVolumeRoots(newest, [][]byte{first})
		if err != nil {
			t.Fatal(err)
		}
		var got []VolumeManifestEntry
		if err := json.Unmarshal(merged, &got); err != nil || !got[0].RootModTime.Equal(want) || got[0].RootMode != 0o755 {
			t.Errorf("root = %+v, %v, want the time %s", got, err, want)
		}
	}
}

// A damaged volumes.json in an older step stops the merge: the root's owner and
// mode would otherwise be lost without a word.
func TestMergeContainerChainStagingRefusesDamagedOlderManifest(t *testing.T) {
	older, newest := t.TempDir(), t.TempDir()
	for dir, content := range map[string]string{
		older:  `[{"source":`,
		newest: `[{"source":"/a","destination":"/a","skip_reason":"` + SkipReasonUnchanged + `"}]`,
	} {
		if err := os.WriteFile(filepath.Join(dir, "volumes.json"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	err := MergeContainerChainStaging(t.Context(), []string{older, newest}, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "earlier chain step") {
		t.Errorf("error = %v, want one about the damaged step", err)
	}
}
