package engine

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The merge does not pass over an archive that a step's volumes.json names
// (#1085).
func TestMergeRefusesAMissingRecordedArchive(t *testing.T) {
	const both = `[{"source":"/s/config","destination":"/config","backed_up":true,"archive":"volume_0.tar"},
		{"index":1,"source":"/s/data","destination":"/data","backed_up":true,"archive":"volume_1.tar"}]`
	const unchanged = `[{"source":"/s/config","destination":"/config","backed_up":false,"skip_reason":"unchanged since reference"},
		{"index":1,"source":"/s/data","destination":"/data","backed_up":false,"skip_reason":"unchanged since reference"}]`
	const excluded = `[{"source":"/s/config","destination":"/config","backed_up":false,"skip_reason":"matches exclusion pattern"},
		{"index":1,"source":"/s/data","destination":"/data","backed_up":false,"skip_reason":"unchanged since reference"}]`
	for _, tc := range []struct {
		name, newest string
		pick         []string
		unneeded     bool
		refused      bool
	}{
		{"needed", unchanged, nil, false, true},
		{"left out by the newest step", excluded, nil, false, false},
		{"another volume picked", unchanged, []string{"/data/x"}, false, false},
		{"nothing is taken from it", unchanged, nil, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			full, inc := filepath.Join(root, "full"), filepath.Join(root, "inc")
			for path, body := range map[string]string{
				filepath.Join(full, "volumes.json"): both, filepath.Join(full, "config.json"): "{}",
				filepath.Join(inc, "volumes.json"): tc.newest, filepath.Join(inc, "config.json"): "{}",
			} {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			src := filepath.Join(root, "src")
			if err := os.MkdirAll(src, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := tarDirectory(t.Context(), src, filepath.Join(full, "volume_1.tar"), nil, "none"); err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			if tc.unneeded {
				ctx = WithUnneededArchives(ctx, map[string]bool{filepath.Join(full, "volume_0.tar"): true})
			}
			pick := tc.pick
			if pick == nil {
				pick = []string{"/config/x", "/data/x"} // no image needed
			}
			err := MergeContainerChainStagingSelected(ctx, []string{full, inc}, filepath.Join(root, "out"), pick)
			if tc.refused != errors.Is(err, ErrVolumeArchiveMissing) || !tc.refused && err != nil {
				t.Fatalf("err = %v", err)
			}
			if tc.refused && (!strings.Contains(err.Error(), "/config") || !strings.Contains(err.Error(), "volume_0.tar")) {
				t.Errorf("%q does not name the volume and its archive", err)
			}
		})
	}
}
