package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/bounded"
)

// stageStep writes the files of one chain step. A name that ends in ".tar" gets an
// archive with one file of that content.
func stageStep(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if strings.HasSuffix(name, ".tar") {
			src := t.TempDir()
			writeTestFileAt(t, filepath.Join(src, content), content)
			if err := tarDirectory(t.Context(), src, filepath.Join(dir, name), nil, CompressionNone); err != nil {
				t.Fatal(err)
			}
			continue
		}
		writeTestFileAt(t, filepath.Join(dir, name), content)
	}
	return dir
}

func writeTestFileAt(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The merge is the second barrier. It also stops a restore that the check of stored
// files did not see, such as an approved one (#1088).
func TestMergeRefusesAStepThatLostItsVolumeMap(t *testing.T) {
	config := `{"Mounts":[{"Type":"bind","Source":"/s/config","Destination":"/config"},{"Type":"bind","Source":"/s/data","Destination":"/data"}]}`
	mapped := `[{"index":0,"source":"/s/config","destination":"/config","backed_up":true,"archive":"volume_0.tar"},
		{"index":1,"source":"/s/data","destination":"/data","backed_up":true,"archive":"volume_1.tar"}]`
	unchanged := `[{"index":0,"source":"/s/config","destination":"/config","backed_up":false,"skip_reason":"` + SkipReasonUnchanged + `"},
		{"index":1,"source":"/s/data","destination":"/data","backed_up":false,"skip_reason":"` + SkipReasonUnchanged + `"}]`
	for _, tc := range []struct {
		name      string
		full, inc map[string]string
		unneeded  string // of the last step
		want      error
		text      []string
	}{
		{"after a step that has one", map[string]string{"config.json": config, "volumes.json": mapped, "volume_0.tar": "a", "volume_1.tar": "b"},
			map[string]string{"config.json": config}, "", ErrVolumeUnknown, []string{"step 2", "volumes.json"}},
		{"the caller knows that there was none", map[string]string{"config.json": config, "volumes.json": mapped, "volume_0.tar": "a", "volume_1.tar": "b"},
			map[string]string{"config.json": config}, "volumes.json", nil, nil},
		{"and a volume that a later step calls unchanged", map[string]string{"config.json": config, "volume_0.tar": "a"},
			map[string]string{"config.json": config, "volumes.json": unchanged}, "", ErrVolumeArchiveMissing, []string{"step 1", "/data"}},
		{"and an archive whose list is left", map[string]string{"config.json": config, "volume_0.tar": "a", "volume_1.tar.gz" + IndexSuffix: "{}"},
			map[string]string{"config.json": config}, "", ErrVolumeArchiveMissing, []string{"step 1", "/data", "volume_1.tar.gz"}},
		{"nothing is lost", map[string]string{"config.json": config, "volume_0.tar": "a", "volume_1.tar": "b"},
			map[string]string{"config.json": config, "volumes.json": unchanged}, "", nil, nil},
		{"nothing of the item was stored", map[string]string{},
			map[string]string{"config.json": config, "volumes.json": unchanged}, "", nil, nil},
		{"a damaged map", map[string]string{"config.json": config, "volumes.json": "{"},
			map[string]string{"config.json": config, "volumes.json": unchanged}, "", errors.New("any"), []string{"volumes.json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			full, inc := stageStep(t, filepath.Join(root, "full"), tc.full), stageStep(t, filepath.Join(root, "inc"), tc.inc)
			ctx := WithUnneededArchives(t.Context(), map[string]bool{filepath.Join(inc, tc.unneeded): tc.unneeded != ""})
			err := MergeContainerChainStaging(ctx, []string{full, inc}, filepath.Join(root, "out"))
			if (err == nil) != (tc.want == nil) || tc.text != nil && tc.name != "a damaged map" && !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			for _, text := range tc.text {
				if !strings.Contains(err.Error(), text) {
					t.Errorf("%q does not name %q", err, text)
				}
			}
			if err != nil && strings.Contains(err.Error(), root) {
				t.Errorf("%q names the staging folder", err)
			}
		})
	}
}

// The folder that took the place of a single file is stored in full, so nothing of
// the file belongs in it (#1084).
func TestMergeLeavesOutAFileThatAFolderReplaced(t *testing.T) {
	root := t.TempDir()
	entry := `[{"source":"/s/app","destination":"/app","backed_up":true,"archive":"volume_0.tar"%s}]`
	out := filepath.Join(root, "out")
	if err := MergeContainerChainStaging(t.Context(), []string{
		stageStep(t, filepath.Join(root, "a"), map[string]string{"volumes.json": fmt.Sprintf(entry, `,"is_file":true`), "volume_0.tar": "app"}),
		stageStep(t, filepath.Join(root, "b"), map[string]string{"volumes.json": fmt.Sprintf(entry, ""), "volume_0.tar": "first.txt"}),
		stageStep(t, filepath.Join(root, "c"), map[string]string{"volumes.json": fmt.Sprintf(entry, ""), "volume_0.tar": "second.txt"}),
	}, out); err != nil {
		t.Fatal(err)
	}
	dest := t.TempDir()
	if err := untarDirectory(t.Context(), filepath.Join(out, volumeArchiveBase("/s/app")), dest); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"app": false, "first.txt": true, "second.txt": true} {
		if _, err := os.Stat(filepath.Join(dest, name)); (err == nil) != want {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A step that recorded a single file ends what the merge reads, also when the
// archive of the file is gone: the folder before it is another one (#1088).
func TestMergeStopsAtASingleFileWhoseArchiveIsGone(t *testing.T) {
	entry := `[{"source":"/s/app","destination":"/app","backed_up":true,"archive":%q%s}]`
	stable := volumeArchiveBase("/s/app")
	for name, file := range map[string]string{"named": stable, "nameless": "", "by position": "volume_0.tar"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			out := filepath.Join(root, "out")
			if err := MergeContainerChainStaging(t.Context(), []string{
				stageStep(t, filepath.Join(root, "a"), map[string]string{"volumes.json": fmt.Sprintf(entry, stable, ""), stable: "old.txt"}),
				stageStep(t, filepath.Join(root, "b"), map[string]string{"volumes.json": fmt.Sprintf(entry, file, `,"is_file":true`)}),
				stageStep(t, filepath.Join(root, "c"), map[string]string{"volumes.json": fmt.Sprintf(entry, stable, ""), stable: "new.txt"}),
			}, out); err != nil {
				t.Fatal(err)
			}
			dest := t.TempDir()
			if err := untarDirectory(t.Context(), filepath.Join(out, stable), dest); err != nil {
				t.Fatal(err)
			}
			for name, want := range map[string]bool{"old.txt": false, "new.txt": true} {
				if _, err := os.Stat(filepath.Join(dest, name)); (err == nil) != want {
					t.Errorf("%s: %v", name, err)
				}
			}
		})
	}
}

// Stop ends the check, also with a volumes.json of many entries, and those do not
// take quadratic time.
func TestMergeCheckOfManyVolumesStops(t *testing.T) {
	volumes := make([]VolumeManifestEntry, 40_000)
	for i := range volumes {
		volumes[i] = VolumeManifestEntry{Index: i, Source: fmt.Sprintf("/s/%d", i), Destination: fmt.Sprintf("/d/%d", i), SkipReason: "matches exclusion pattern"}
	}
	volumes[len(volumes)-1].SkipReason = SkipReasonUnchanged
	raw, err := json.Marshal(volumes)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	step := stageStep(t, filepath.Join(root, "step"), map[string]string{"volumes.json": string(raw)})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := MergeContainerChainStaging(ctx, []string{step, step}, filepath.Join(root, "out")); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	finds := 0
	steps := []*VolumeStep{{Volumes: volumes}, {Volumes: volumes}}
	for i := range volumes {
		volumes[i].BackedUp, volumes[i].SkipReason = true, ""
	}
	if lost, err := LostVolumes(t.Context(), steps, func(int, int) bool { finds++; return true }); err != nil || len(lost) > 0 || finds != 2*len(volumes) {
		t.Errorf("lost %d, %v, looked for %d archives", len(lost), err, finds)
	}
}

// A small JSON file of a backup that is far too large is not loaded (#1088).
func TestStagedMetadataHasASizeLimit(t *testing.T) {
	for _, name := range []string{"volumes.json", "config.json", PluginMetaFile} {
		dir := t.TempDir()
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(f.Truncate(bounded.ManifestBytes+1), f.Close()); err != nil { // sparse
			t.Fatal(err)
		}
		if _, err := readStagedMeta(dir, name); !errors.Is(err, bounded.ErrTooLarge) {
			t.Errorf("%s: %v", name, err)
		}
		if name == PluginMetaFile {
			continue
		}
		whole := stageStep(t, t.TempDir(), map[string]string{"config.json": "{}"})
		if err := MergeContainerChainStaging(t.Context(), []string{dir, whole}, t.TempDir()); !errors.Is(err, bounded.ErrTooLarge) {
			t.Errorf("merge with %s: %v", name, err)
		}
	}
}
