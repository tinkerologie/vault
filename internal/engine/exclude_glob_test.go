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
func TestExcludesThatLeaveNothing(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "app.conf")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	folder := func(dest string) containertypes.MountPoint {
		return containertypes.MountPoint{Type: mounttypes.TypeBind, Source: dir, Destination: dest}
	}
	skipped := containertypes.MountPoint{Type: mounttypes.TypeBind, Source: "/etc/localtime", Destination: "/etc/localtime"}
	oneFile := containertypes.MountPoint{Type: mounttypes.TypeBind, Source: file, Destination: "/config"}
	type mounts = []containertypes.MountPoint
	for name, tc := range map[string]struct {
		mounts     mounts
		exclusions []string
		fails      bool
	}{
		"the only volume":             {mounts{folder("/config")}, []string{"/config/*"}, true},
		"two stars":                   {mounts{folder("/config")}, []string{"/config/**"}, true},
		"every volume":                {mounts{folder("/config"), folder("/data")}, []string{"/*/*"}, true},
		"glob and whole volume":       {mounts{folder("/config"), folder("/data")}, []string{"/config/*", "/data"}, true},
		"next to a skipped mount":     {mounts{folder("/config"), skipped}, []string{"/config/*"}, true},
		"another volume is left":      {mounts{folder("/config"), folder("/data")}, []string{"/config/*"}, false},
		"some files are left":         {mounts{folder("/config")}, []string{"/config/*.log", "/config/a/*"}, false},
		"a mounted file is not in it": {mounts{oneFile}, []string{"/config/*"}, false},
		// These worked before: the person excluded the volume, and the rest is skipped.
		"whole volume next to a skipped mount": {mounts{folder("/config"), skipped}, []string{"/config"}, false},
		"no volumes":                           {nil, []string{"/config/*"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			err := checkSomethingIsLeft("app", tc.mounts, mountsToRead(tc.mounts, tc.exclusions, nil, false, nil), tc.exclusions)
			if (err != nil) != tc.fails {
				t.Errorf("err = %v, want an error: %v", err, tc.fails)
			}
		})
	}
}

// The [ of a full path is part of the name for a whole mount too.
func TestExcludeOfAMountWithBrackets(t *testing.T) {
	for _, tc := range []struct {
		exclusion, mount string
		want             bool
	}{
		{"/config/Backup [1]", "/config/Backup [1]", true},
		{"/config/Backup [1]/", "/config/Backup [1]/deep", true},
		{"/config/Backup [1]", "/config/Backup 1", false},
		{"/config/*[1]", "/config/Backup [1]", true},
		{"/config/*[1]", "/config/Backup 1", false},
		{`/config/\[1]`, "/config/[1]", true},
		{"/config/*", "/config/sub", true},
		{"[ab].sock", "/run/a.sock", true},
	} {
		if got := shouldExcludeMount([]string{tc.exclusion}, tc.mount); got != tc.want {
			t.Errorf("%s for the mount %s: %v", tc.exclusion, tc.mount, got)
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
