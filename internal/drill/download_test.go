package drill

import "testing"

func TestVolumeSelected(t *testing.T) {
	all := []string{"/config", "/config/cache", "/media", "/etc/app.conf"}
	for _, tc := range []struct {
		name      string
		selection []string
		dest      string
		allDests  []string
		want      bool
	}{
		{"empty selection selects everything", nil, "/media", all, true},
		{"empty destination never matches", []string{"/config/app.db"}, "", all, false},
		{"blank selection entry ignored", []string{"", "   "}, "/config", all, false},
		{"exact mount match", []string{"/config"}, "/config", all, true},
		{"file mount match", []string{"/etc/app.conf"}, "/etc/app.conf", all, true},
		{"ancestor directory selects nested mount", []string{"/config"}, "/config/cache", all, true},
		{"child path selects containing mount", []string{"/config/app.db"}, "/config", all, true},
		{"deepest nested mount owns path", []string{"/config/cache/tmp.db"}, "/config/cache", all, true},
		{"parent mount does not own nested mount path", []string{"/config/cache/tmp.db"}, "/config", all, false},
		{"sibling prefix does not match", []string{"/configuration/app.db"}, "/config", all, false},
		{"unselected volume skipped", []string{"/config/app.db"}, "/media", all, false},
		{"root mount owns unmatched path", []string{"/var/app.db"}, "/", []string{"/", "/config"}, true},
		{"root mount defers to deeper mount", []string{"/config/app.db"}, "/", []string{"/", "/config"}, false},
		{"empty allDests falls back to dest", []string{"/config/app.db"}, "/config", nil, true},
		{"windows separators normalised", []string{`\config\sub\app.db`}, "/config", all, true},
		{"blank entry in allDests ignored", []string{"/config/app.db"}, "/config", []string{"", "/config"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := VolumeSelected(tc.selection, tc.dest, tc.allDests); got != tc.want {
				t.Errorf("VolumeSelected(%v, %q, %v) = %v, want %v", tc.selection, tc.dest, tc.allDests, got, tc.want)
			}
		})
	}
}

func TestListingDownloadBytesFor(t *testing.T) {
	// Without DownloadSteps, falls back to DownloadBytes (clamped non-negative).
	if got := (Listing{DownloadBytes: 1234}).DownloadBytesFor([]string{"app.db"}); got != 1234 {
		t.Fatalf("fallback DownloadBytesFor = %d, want 1234", got)
	}
	if got := (Listing{DownloadBytes: -5}).DownloadBytesFor([]string{"app.db"}); got != 0 {
		t.Fatalf("negative DownloadBytesFor = %d, want 0", got)
	}

	step1 := StepDownload{
		BaseBytes:       500,
		AllDestinations: []string{"/config", "/media"},
		Volumes: []VolumeDownload{
			{Destinations: []string{"/config"}, Size: 1000},
			{Destinations: []string{"/media"}, Size: 9000000},
		},
	}
	step2 := StepDownload{
		BaseBytes:       300,
		AllDestinations: []string{"/config", "/media"},
		Volumes: []VolumeDownload{
			{Destinations: []string{"/config"}, Size: 200},
			{Destinations: []string{"/media"}, Size: 5000000},
		},
	}
	if got := step1.TotalBytes(); got != 9001500 {
		t.Fatalf("step1.TotalBytes = %d, want 9001500", got)
	}

	l := Listing{
		DownloadBytes: step1.TotalBytes() + step2.TotalBytes(),
		DownloadSteps: []StepDownload{step1, step2},
	}
	if got := l.DownloadBytesFor([]string{"/config/app.db"}); got != 500+1000+300+200 {
		t.Fatalf("DownloadBytesFor(/config/app.db) = %d, want %d", got, 2000)
	}
	if got := l.DownloadBytesFor([]string{"/media/movie.mkv"}); got != 500+9000000+300+5000000 {
		t.Fatalf("DownloadBytesFor(/media/movie.mkv) = %d, want %d", got, 14000800)
	}
	if got := l.DownloadBytesFor(nil); got != l.DownloadBytes {
		t.Fatalf("DownloadBytesFor(nil) = %d, want %d", got, l.DownloadBytes)
	}
	if got := l.DownloadBytesFor([]string{"", "   "}); got != 500+300 {
		t.Fatalf("DownloadBytesFor(blank) = %d, want %d", got, 800)
	}
	stepWithZero := StepDownload{
		BaseBytes:       100,
		AllDestinations: []string{"/config"},
		Volumes: []VolumeDownload{
			{Destinations: []string{"/config"}, Size: 0},
			{Destinations: []string{""}, Size: 50},
		},
	}
	if got := (Listing{DownloadSteps: []StepDownload{stepWithZero}}).DownloadBytesFor([]string{"/config/app.db"}); got != 100 {
		t.Fatalf("DownloadBytesFor(zero/empty vol) = %d, want 100", got)
	}
}

func TestListingChainMergeBytesFor(t *testing.T) {
	// Dedup / folder listings without DownloadSteps do not run container chain merge.
	if got := (Listing{DownloadBytes: 1234}).ChainMergeBytesFor([]string{"/config/app.db"}, 4096); got != 0 {
		t.Fatalf("no DownloadSteps ChainMergeBytesFor = %d, want 0", got)
	}

	const giB = 1024 * 1024 * 1024
	step1 := StepDownload{
		BaseBytes:       16*giB + 500, // e.g., 16 GiB database.sql + 500 B sidecars/unmapped
		MergeBytes:      500,          // selective merge skips database.sql
		AllDestinations: []string{"/config", "/media"},
		Volumes: []VolumeDownload{
			{Destinations: []string{"/config"}, Size: 1000},
			{Destinations: []string{"/media"}, Size: 9000000},
		},
	}
	step2 := StepDownload{
		BaseBytes:       16*giB + 300, // second step's 16 GiB database.sql + 300 B sidecars
		MergeBytes:      300,
		AllDestinations: []string{"/config", "/media"},
		Volumes: []VolumeDownload{
			{Destinations: []string{"/config"}, Size: 200},
			{Destinations: []string{"/media"}, Size: 5000000},
		},
	}

	// Single-step classic containers restore directly without stageContainerChainMerged.
	single := Listing{DownloadBytes: step1.TotalBytes(), DownloadSteps: []StepDownload{step1}}
	if got := single.ChainMergeBytesFor([]string{"/config/app.db"}, 4096); got != 0 {
		t.Fatalf("single-step ChainMergeBytesFor = %d, want 0", got)
	}

	// Multi-step classic container chains budget merged selected files + MergeBytes
	// only, excluding Database Dump files in BaseBytes, unselected volumes (/media),
	// and image.tar.
	multi := Listing{
		DownloadBytes: step1.TotalBytes() + step2.TotalBytes(),
		DownloadSteps: []StepDownload{step1, step2},
	}
	if got := multi.ChainMergeBytesFor([]string{"/config/app.db"}, 4096); got != 4096+500+300 {
		t.Fatalf("multi-step ChainMergeBytesFor(/config/app.db) = %d, want %d", got, 4896)
	}
	// Empty selection merges every downloaded archive.
	if got := multi.ChainMergeBytesFor(nil, 0); got != multi.DownloadBytes {
		t.Fatalf("multi-step ChainMergeBytesFor(nil) = %d, want %d", got, multi.DownloadBytes)
	}
	// Negative inputs are clamped non-negative.
	negSteps := Listing{DownloadSteps: []StepDownload{{MergeBytes: -10}, {MergeBytes: -20}}}
	if got := negSteps.ChainMergeBytesFor([]string{"/config/app.db"}, -5); got != 0 {
		t.Fatalf("negative ChainMergeBytesFor = %d, want 0", got)
	}
}

// Of an older step, one archive can serve several mounts of the last one, or none.
func TestDownloadBytesOfASharedArchive(t *testing.T) {
	l := Listing{DownloadSteps: []StepDownload{{
		AllDestinations: []string{"/config", "/again"},
		Volumes:         []VolumeDownload{{Destinations: []string{"/config", "/again"}, Size: 10}, {Size: 500}},
	}}}
	for pick, want := range map[string]int64{"/config/a": 10, "/again/a": 10, "/other/a": 0} {
		if got := l.DownloadBytesFor([]string{pick}); got != want {
			t.Errorf("%s: %d bytes, want %d", pick, got, want)
		}
	}
	if got := l.DownloadBytesFor(nil); got != 510 {
		t.Errorf("everything: %d bytes", got)
	}
}
