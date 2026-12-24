//go:build unix

package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// ageTree gives everything below root, links included, the same old time.
func ageTree(t *testing.T, root string, at time.Time) {
	t.Helper()
	ts := unix.NsecToTimespec(at.UnixNano())
	err := filepath.WalkDir(root, func(p string, _ os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return unix.UtimesNanoAt(unix.AT_FDCWD, p, []unix.Timespec{ts, ts}, unix.AT_SYMLINK_NOFOLLOW)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// parentListing backs up root's effective listing and reads it back as the
// next run does. legacy gives it the shape of releases that marked no links.
func parentListing(t *testing.T, root string, legacy bool) []string {
	t.Helper()
	archive := filepath.Join(t.TempDir(), "data.tar")
	if err := WriteEffectiveListing(root, archive, nil); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(archive + ListingSuffix)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	idx, err := ReadTarIndex(f)
	if err != nil {
		t.Fatal(err)
	}
	if legacy {
		var old struct {
			Version int `json:"version"`
			Files   []struct {
				Path    string `json:"path"`
				Size    int64  `json:"size"`
				Mode    string `json:"mode"`
				ModTime string `json:"modtime"`
				IsDir   bool   `json:"is_dir,omitempty"`
			} `json:"files"`
		}
		body, err := os.ReadFile(archive + ListingSuffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(body, &old); err != nil {
			t.Fatal(err)
		}
		if body, err = json.Marshal(old); err != nil {
			t.Fatal(err)
		}
		idx = TarIndex{}
		if err := json.Unmarshal(body, &idx); err != nil {
			t.Fatal(err)
		}
	}
	return ListingPaths(idx)
}

// A volume counts as unchanged only while each path is still what the parent
// recorded: a file, or a link.
func TestContainerVolumeSeesFileAndLinkSwaps(t *testing.T) {
	reference := time.Now().Add(-time.Hour)
	for name, tc := range map[string]struct {
		change  func(root string) error
		changed bool
	}{
		"nothing changed": {change: func(string) error { return nil }},
		"file in place of a link": {changed: true, change: func(root string) error {
			p := filepath.Join(root, "link")
			if err := os.Remove(p); err != nil {
				return err
			}
			return os.WriteFile(p, []byte("now a file"), 0o600)
		}},
		"link in place of a file": {changed: true, change: func(root string) error {
			p := filepath.Join(root, "file")
			if err := os.Remove(p); err != nil {
				return err
			}
			return os.Symlink("elsewhere", p)
		}},
	} {
		for _, legacy := range []bool{false, true} {
			t.Run(name+map[bool]string{true: "/earlier release", false: "/this release"}[legacy], func(t *testing.T) {
				root := t.TempDir()
				if err := os.WriteFile(filepath.Join(root, "file"), []byte("content"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("file", filepath.Join(root, "link")); err != nil {
					t.Fatal(err)
				}
				ageTree(t, root, reference.Add(-2*time.Hour))
				prev := parentListing(t, root, legacy)
				if err := tc.change(root); err != nil {
					t.Fatal(err)
				}
				ageTree(t, root, reference.Add(-2*time.Hour))

				mock := newClassicMock(t, false, root, time.Now().Add(-48*time.Hour).UTC().Format(time.RFC3339Nano))
				result, err := (&ContainerHandler{cli: mock}).Backup(t.Context(), classicUnchangedItem(root, reference, prev), t.TempDir(), noopProgress)
				if err != nil {
					t.Fatal(err)
				}
				if unchanged, _ := result.Meta[MetaUnchanged].(bool); unchanged == tc.changed {
					t.Errorf("unchanged = %v, want %v", unchanged, !tc.changed)
				}
			})
		}
	}
}
