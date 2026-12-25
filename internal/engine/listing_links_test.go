//go:build unix

package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

// A chmod or chown leaves the modification time alone, and is a change all the
// same (#1020). The test cannot chown, so there the parent listing records
// another owner instead.
func TestContainerVolumeSeesModeAndOwnerChanges(t *testing.T) {
	reference := time.Now().Add(-time.Hour)
	mode := func(rel string, m os.FileMode) func(*testing.T, string) {
		return func(t *testing.T, root string) { chmodTest(t, filepath.Join(root, rel), m) }
	}
	for name, tc := range map[string]struct {
		change   func(t *testing.T, root string)
		wasOwned string
		changed  bool
	}{
		"nothing changed": {},
		"file mode":       {change: mode("file", 0o640), changed: true},
		"folder mode":     {change: mode("dir", 0o700), changed: true},
		"folder setgid":   {change: mode("dir", 0o755|os.ModeSetgid), changed: true},
		"volume root":     {change: mode(".", 0o750), changed: true},
		"file owner":      {wasOwned: "file", changed: true},
		"folder owner":    {wasOwned: "dir", changed: true},
		"link owner":      {wasOwned: "link", changed: true},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			linkFixture(t, root, map[string]string{"file": "file content", "dir": "dir", "dir/other": "file other", "link": "link file"})
			chmodTest(t, root, 0o755)
			ageTree(t, root, reference.Add(-2*time.Hour))
			info, err := os.Lstat(root)
			if err != nil {
				t.Fatal(err)
			}
			uid, gid := fileOwner(info)
			prev := append(parentListingWasOwned(t, root, tc.wasOwned), VolumeRootAccess(recordedMode(info), uid, gid)...)
			if tc.change != nil {
				tc.change(t, root)
			}

			mock := newClassicMock(t, false, root, time.Now().Add(-48*time.Hour).UTC().Format(time.RFC3339Nano))
			dest := t.TempDir()
			result, err := (&ContainerHandler{cli: mock}).Backup(t.Context(), classicUnchangedItem(root, reference, prev), dest, noopProgress)
			if err != nil {
				t.Fatal(err)
			}
			if unchanged, _ := result.Meta[MetaUnchanged].(bool); unchanged == tc.changed {
				t.Errorf("unchanged = %v, want %v", unchanged, !tc.changed)
			}
		})
	}
}

// parentListingWasOwned is parentListing of a run in which path had another
// owner.
func parentListingWasOwned(t *testing.T, root, path string) []string {
	t.Helper()
	archive := filepath.Join(t.TempDir(), "data.tar")
	if err := WriteEffectiveListing(root, archive, nil); err != nil {
		t.Fatal(err)
	}
	idx, ok := readStagedListing(archive)
	if !ok {
		t.Fatal("no listing")
	}
	for i, f := range idx.Files {
		if f.Path == path {
			other := *f.UID + 1
			idx.Files[i].UID = &other
		}
	}
	return ListingPaths(idx)
}

// Only what changed is archived again: a chmod of one file does not repeat the
// others, and a listing from before owners were recorded repeats none.
func TestFilteredArchiveTakesOnlyFilesWhoseModeOrOwnerChanged(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		root := t.TempDir()
		linkFixture(t, root, map[string]string{"changed": "file a", "chowned": "file b", "same": "file c", "db": "file d"})
		reference := time.Now().Add(-time.Hour)
		ageTree(t, root, reference.Add(-time.Hour))
		prev := parentListingWasOwned(t, root, "chowned")
		want := []string{"changed", "chowned"}
		if legacy {
			prev, want = parentListing(t, root, true), []string{"changed"}
		}
		// A database held as a snapshot is for the SQLite code to repeat.
		prev = append(prev, sqliteSnapshotListingMark+"db")
		chmodTest(t, filepath.Join(root, "changed"), 0o600)

		archive := filepath.Join(t.TempDir(), "data.tar")
		if err := tarDirectoryFilteredWithPrev(t, root, archive, reference, pathsToSet(prev)); err != nil {
			t.Fatal(err)
		}
		if err := WriteTarIndex(archive); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(archive + IndexSuffix)
		if err != nil {
			t.Fatal(err)
		}
		idx, err := ReadTarIndex(f)
		_ = f.Close()
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range idx.Files {
			if e.Path != "db" {
				got = append(got, e.Path)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("legacy %v: archived %v, want %v", legacy, got, want)
		}
	}
}

func tarDirectoryFilteredWithPrev(t *testing.T, root, archive string, since time.Time, prev map[string]struct{}) error {
	t.Helper()
	_, err := tarDirectoryFilteredReporting(t.Context(), root, archive, since, nil, CompressionNone, prev)
	return err
}

// The listing of an earlier release has no owners and only the permissions of a
// folder. Those are compared, and setgid does not make every folder differ.
func TestContainerVolumeSeesFolderModeAgainstEarlierRelease(t *testing.T) {
	reference := time.Now().Add(-time.Hour)
	for _, changed := range []bool{false, true} {
		root := t.TempDir()
		linkFixture(t, root, map[string]string{"dir": "dir", "shared": "dir", "file": "file f"})
		chmodTest(t, filepath.Join(root, "shared"), 0o775|os.ModeSetgid)
		ageTree(t, root, reference.Add(-time.Hour))
		prev := parentListing(t, root, true)
		for i, p := range prev {
			prev[i] = strings.Replace(p, "/2775/", "/0775/", 1)
		}
		if changed {
			chmodTest(t, filepath.Join(root, "dir"), 0o700)
		}
		got, err := pathChangedSinceWithPrev(t.Context(), root, reference, pathsToSet(prev))
		if err != nil || got != changed {
			t.Errorf("changed = %v, %v; want %v", got, err, changed)
		}
	}
}
