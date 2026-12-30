package engine

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	containertypes "github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
)

// A full-path glob selects files of the volume that it names, at the depth that it
// names (#1132).
func TestFullPathGlobExcludes(t *testing.T) {
	for _, tc := range []struct {
		glob, mount string
		out         []string // left out of the backup
		in          []string
	}{
		{"/data/cache/*", "/data", []string{"cache/a", "cache/sub"}, []string{"cache", "other/cache/a", "a"}},
		{"/data/cache/", "/data", []string{"cache", "cache/a"}, []string{"a"}},
		{"/data/*.log", "/data", []string{"a.log"}, []string{"sub/a.log", "a.txt"}},
		{"/data/*/tmp", "/data", []string{"a/tmp", "a/tmp/x"}, []string{"tmp", "a/b/tmp"}},
		{"/data/cache/*/", "/data", []string{"cache/a"}, []string{"cache"}},
		{"/data/cache/*", "/config", nil, []string{"cache/a", "a"}},
		{"/data/cache/*", "/data2", nil, []string{"cache/a"}},
		{"/data/cache/*", "/data/cache", []string{"a"}, nil},
		{"/data/cache/x*", "/data/cache/deep", nil, []string{"xa", "a"}},
		{"/data/cache/*", "/", []string{"data/cache/a"}, []string{"data/a"}},
		{"/da*/cache", "/data", []string{"cache", "cache/a"}, []string{"a"}},
		{"/data[1]/c*", "/data[1]", []string{"cache"}, []string{"a"}},
		// The [ is part of the name.
		{"/data/Backup [1]", "/data", []string{"Backup [1]", "Backup [1]/a"}, []string{"Backup 1", "a"}},
		{"/data/[x]/*.log", "/data", []string{"[x]/a.log"}, []string{"x/a.log"}},
		{`/data/\[x]/*`, "/data", []string{"[x]/a"}, []string{"x/a"}},
		// These worked as patterns for every volume before.
		{"/*.log", "/data", []string{"a.log", "sub/a.log"}, []string{"a.txt"}},
		{"/cache/*", "/config", []string{"cache/a"}, []string{"cache", "a"}},
		{"/**/*.log", "/config", []string{"sub/a.log"}, []string{"a.txt"}},
		{"*.log", "/data", []string{"a.log", "sub/a.log"}, []string{"a.txt"}},
		{"cache/*", "/data", []string{"cache/a"}, []string{"sub/cache/a"}},
	} {
		mapped := mapExclusionsToVolume([]string{tc.glob}, tc.mount)
		// The walk leaves out everything below a folder that is left out.
		excluded := func(rel string) bool {
			for p := rel; p != "."; p = filepath.Dir(p) {
				if shouldExcludePath(p, mapped) {
					return true
				}
			}
			return false
		}
		for _, rel := range tc.out {
			if !excluded(rel) {
				t.Errorf("%s keeps %s of %s (%q)", tc.glob, rel, tc.mount, mapped)
			}
		}
		for _, rel := range tc.in {
			if excluded(rel) {
				t.Errorf("%s leaves out %s of %s (%q)", tc.glob, rel, tc.mount, mapped)
			}
		}
	}
}

// A pattern that leaves out everything in every volume must not give an empty backup
// that looks complete.
func TestGlobForAWholeVolumeCountsAsExcluded(t *testing.T) {
	mounts := []containertypes.MountPoint{
		{Type: mounttypes.TypeBind, Source: "/mnt/user/a", Destination: "/data"},
		{Type: mounttypes.TypeBind, Source: "/mnt/user/b", Destination: "/config"},
	}
	for glob, want := range map[string]int{"/data/*": 1, "/*/*": 2, "/data/**": 1, "/data/*.log": 0, "/data/a/*": 0, "*.log": 0, "/config": 1} {
		if _, excluded := countExcludedMounts(mounts, []string{glob}); excluded != want {
			t.Errorf("%s: %d volumes excluded, want %d", glob, excluded, want)
		}
	}
}

func TestBackupLeavesOutAFullPathGlob(t *testing.T) {
	src := t.TempDir()
	for _, name := range []string{"keep.txt", "top.log", "cache/a", "cache/sub/b", "deep/cache/c", "deep/low.log"} {
		p := filepath.Join(src, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"deep/cache/c", "deep/low.log", "keep.txt"}
	settings := func() map[string]any {
		return map[string]any{"appdata_only": false, "id": "abc123", "exclude_paths": []string{"/data/cache/*", "/data/*.log", "/other/*"}}
	}
	h := &ContainerHandler{cli: chunkedMockWithVolume(t, src)}

	out := t.TempDir()
	if _, err := h.Backup(t.Context(), BackupItem{Name: "test", Type: "container", Settings: settings()}, out, noopProgress); err != nil {
		t.Fatal(err)
	}
	archive, err := findArchive(out, volumeArchiveBase(src))
	if err != nil {
		t.Fatal(err)
	}
	idx, err := readStagedList(archive + IndexSuffix)
	if err != nil {
		t.Fatal(err)
	}
	var classic []string
	for _, e := range idx.Files {
		if !e.IsDir {
			classic = append(classic, e.Path)
		}
	}
	slices.Sort(classic)
	if !slices.Equal(classic, want) {
		t.Errorf("classic backup has %v, want %v", classic, want)
	}

	repo := newChunkTestRepo(t)
	id, err := h.BackupChunked(t.Context(), BackupItem{Name: "test", Type: "container", Settings: settings()}, repo, nil, noopProgress)
	if err != nil {
		t.Fatal(err)
	}
	var chunked []string
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	m, err := repo.GetManifest(id)
	if err != nil {
		t.Fatal(err)
	}
	volume, err := repo.GetManifest(m.Files[containerVolPrefix+"/data"].Chunks[0])
	if err != nil {
		t.Fatal(err)
	}
	for name, e := range volume.Files {
		if e.Size >= 0 && !e.IsDir {
			chunked = append(chunked, name)
		}
	}
	slices.Sort(chunked)
	if !slices.Equal(chunked, want) {
		t.Errorf("deduplicated backup has %v, want %v", chunked, want)
	}
}
