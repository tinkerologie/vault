package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// A classic differential merged with its base full carries the full's archive
// for every mount. When the newer step recorded a mount as deliberately
// skipped (non-appdata, protected path, excluded), restoring that point must
// not extract the older archive over live data. An "unchanged since
// reference" skip still restores from the base full (issue #742 review).
func TestContainerRestoreHonoursDeliberateSkips742(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		reason      string
		wantRestore bool
	}{
		{"non-appdata path", false},
		{systemPathSkipReason, false},
		{"matches exclusion pattern", false},
		{"unchanged since reference", true},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			t.Parallel()
			fx := newRestoreFixture458(t, false)
			manifestPath := filepath.Join(fx.sourceDir, "volumes.json")
			raw, err := os.ReadFile(manifestPath)
			if err != nil {
				t.Fatal(err)
			}
			var entries []volumeManifestEntry
			if err := json.Unmarshal(raw, &entries); err != nil {
				t.Fatal(err)
			}
			// The newest step's verdict for /config; its archive stays on disk,
			// as it does after MergeContainerChainStaging.
			for i := range entries {
				if entries[i].Destination == "/config" {
					entries[i].BackedUp = false
					entries[i].SkipReason = tc.reason
					entries[i].Archive = ""
				}
			}
			data, err := json.Marshal(entries)
			if err != nil {
				t.Fatal(err)
			}
			writeFile458(t, manifestPath, string(data))

			f, d := newRestoreDaemon458()
			d.existing = false
			h := &ContainerHandler{cli: f}
			dest := t.TempDir()
			item := BackupItem{Name: "app", Settings: map[string]any{"restore_destination": dest}}
			if err := h.Restore(sameServerRestore(t), item, fx.sourceDir, noopProgress); err != nil {
				t.Fatalf("Restore: %v", err)
			}
			normDest, err := normalizeRestorePath(dest)
			if err != nil {
				t.Fatal(err)
			}
			_, statErr := os.Stat(filepath.Join(normDest, filepath.Base(fx.volDir), "a.txt"))
			if restored := statErr == nil; restored != tc.wantRestore {
				t.Errorf("/config restored = %v, want %v", restored, tc.wantRestore)
			}
			if got := readFile458(t, filepath.Join(normDest, "appvol", "v.txt")); got != "volume" {
				t.Errorf("named volume restored to %q", got)
			}
		})
	}
}

// The restore review must agree with Restore: a mount the newest step skipped
// on purpose is reported as configuration only, even though the base full's
// archive is still in the chain (issue #742 review).
func TestReviewClassicChainDeliberateSkipIsConfigurationOnly742(t *testing.T) {
	dir := t.TempDir()
	config := ctrcovConfig(t, "/app", "nginx:1", false, nil, ctrcovMount{Type: "bind", Source: dir, Destination: "/config"})
	base := ContainerBackupMetadata{
		Inspect: config,
		Volumes: ctrcovJSON(t, []volumeManifestEntry{{Index: 0, Source: dir, Destination: "/config", BackedUp: true, Archive: "volume_0.tar"}}),
		Files:   []string{"image.tar", "volume_0.tar"},
	}
	for _, tc := range []struct {
		reason string
		want   string
	}{
		{"non-appdata path", "configuration_only"},
		{skipReasonUnchanged, "merge"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			diff := ContainerBackupMetadata{
				Volumes: ctrcovJSON(t, []volumeManifestEntry{{Index: 0, Source: dir, Destination: "/config", BackedUp: false, SkipReason: tc.reason}}),
			}
			h := &ContainerHandler{cli: &fakeDocker458{}}
			review, err := h.ReviewClassicRestore(trustedCtrcovContext(t), BackupItem{Name: "app"}, []ContainerBackupMetadata{base, diff}, "", false)
			if err != nil {
				t.Fatalf("ReviewClassicRestore: %v", err)
			}
			if len(review.Effects.Volumes) != 1 || review.Effects.Volumes[0].WriteMode != tc.want {
				t.Fatalf("effects = %+v, want write mode %q", review.Effects.Volumes, tc.want)
			}
		})
	}
}

// One host source bound at two destinations, only one of them excluded: the
// skip belongs to that destination alone, and the other must still restore
// (issue #742 review).
func TestDeliberatelySkippedMatchesDestination742(t *testing.T) {
	t.Parallel()
	manifest := []volumeManifestEntry{
		{Index: 0, Source: "/mnt/cache/appdata/app", Destination: "/cache", BackedUp: false, SkipReason: "matches exclusion pattern"},
		{Index: 1, Source: "/mnt/cache/appdata/app", Destination: "/config", BackedUp: true, Archive: "volume_x.tar"},
		{Index: 2, Source: "/mnt/user/data", Destination: "/data", BackedUp: false, SkipReason: skipReasonUnchanged},
		{Index: 3, Source: "/mnt/user/old", BackedUp: false, SkipReason: "non-appdata path"},
	}
	for _, tc := range []struct {
		source, dest string
		want         bool
	}{
		{"/mnt/cache/appdata/app", "/cache", true},
		{"/mnt/cache/appdata/app", "/config", false},
		{"/mnt/cache/appdata/app", "/config/", false},
		{"/mnt/user/data", "/data", false},
		{"/mnt/user/old", "/old", false}, // no destination recorded: not provably this mount's skip
		{"/mnt/user/new", "/new", false},
	} {
		if got := deliberatelySkipped(manifest, tc.source, tc.dest); got != tc.want {
			t.Errorf("deliberatelySkipped(%s -> %s) = %v, want %v", tc.source, tc.dest, got, tc.want)
		}
	}
}

func TestContainerRestoreSharedSourceOneExcluded742(t *testing.T) {
	t.Parallel()
	fx := newRestoreFixture458(t, false)
	manifestPath := filepath.Join(fx.sourceDir, "volumes.json")
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var entries []volumeManifestEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatal(err)
	}
	// Prepend an excluded entry for the same source at another destination,
	// so a source-only lookup finds it first.
	entries = append([]volumeManifestEntry{{Index: 9, Source: fx.volDir, Destination: "/cache", BackedUp: false, SkipReason: "matches exclusion pattern"}}, entries...)
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	writeFile458(t, manifestPath, string(data))

	f, d := newRestoreDaemon458()
	d.existing = false
	h := &ContainerHandler{cli: f}
	dest := t.TempDir()
	item := BackupItem{Name: "app", Settings: map[string]any{"restore_destination": dest}}
	if err := h.Restore(sameServerRestore(t), item, fx.sourceDir, noopProgress); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	normDest, err := normalizeRestorePath(dest)
	if err != nil {
		t.Fatal(err)
	}
	if got := readFile458(t, filepath.Join(normDest, filepath.Base(fx.volDir), "a.txt")); got != "alpha" {
		t.Errorf("/config a.txt = %q, want restored", got)
	}
}
