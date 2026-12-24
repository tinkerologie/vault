package runner

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
)

// A link named like a database is listed as a link on either kind of
// Destination, and the drill checks only the real database.
func TestSQLiteRestoreDrillIgnoresLinks(t *testing.T) {
	for _, tc := range []struct {
		itemType   string
		dedupStore bool
	}{{"folder", true}, {"container", true}, {"folder", false}, {"container", false}} {
		itemType := tc.itemType
		t.Run(fmt.Sprintf("%s/dedup=%v", itemType, tc.dedupStore), func(t *testing.T) {
			src := t.TempDir()
			writeSQLiteDB791(t, filepath.Join(src, "app.db"))
			if err := os.Mkdir(filepath.Join(src, "sub"), 0o750); err != nil {
				t.Fatal(err)
			}
			mustSymlink(t, "app.db", filepath.Join(src, "linked.db"))
			mustSymlink(t, "/nowhere/gone.sqlite", filepath.Join(src, "gone.sqlite"))
			mustSymlink(t, "../app.db", filepath.Join(src, "sub", "up.db"))

			var backup db.JobRun
			var d *db.DB
			fake := &fakeDockerForDrill{t: t}
			item, prefix := "appdata", ""
			if itemType == "container" {
				item, prefix = "plex", "/config/"
				backup, d = runSQLiteContainerJob(t, fake, src, tc.dedupStore)
			} else {
				backup, d = runSQLiteFolderJob791(t, src, tc.dedupStore)
			}
			rp, err := d.GetLastRestorePoint(backup.JobID)
			if err != nil {
				t.Fatal(err)
			}
			l, err := New(d, nil, make([]byte, 32)).ListForDrill(context.Background(), rp, item, itemType)
			if err != nil {
				t.Fatal(err)
			}
			got, want := map[string]bool{}, map[string]bool{}
			for _, f := range l.Files {
				if !f.IsDir {
					got[f.Path] = f.IsSymlink
				}
			}
			for p, isLink := range map[string]bool{"app.db": false, "linked.db": true, "gone.sqlite": true, "sub/up.db": true} {
				want[prefix+p] = isLink
			}
			if !maps.Equal(got, want) {
				t.Errorf("listed (path: is a link) = %v, want %v", got, want)
			}

			fake.drilling.Store(true)
			run, staged := drillRunStaged(t, d, backup)
			if run.Status != db.DrillStatusPassed || len(run.Items) != 1 || !strings.Contains(run.Items[0].ProbeDetail, "1 of 1 SQLite database passed") {
				t.Errorf("drill = %+v", run)
			}
			if len(staged) != 1 || filepath.Base(staged[0]) != "app.db" {
				t.Errorf("restored %v, want only app.db", staged)
			}
		})
	}
}

func TestDrillListingRefusesHostileLinkRecords(t *testing.T) {
	hostile := dedup.Manifest{Links: map[string]dedup.ManifestLink{"../app.db": {Target: "x"}}}
	get := func(dedup.ID) (dedup.Manifest, error) { return hostile, nil }
	container := dedup.Manifest{Files: map[string]dedup.ManifestEntry{"__vol__/config": {Size: 1, Chunks: []dedup.ID{{1}}}}}
	for itemType, m := range map[string]dedup.Manifest{"folder": hostile, "container": container} {
		if files, err := drillManifestFiles(itemType, m, get); !errors.Is(err, dedup.ErrInvalidLinks) {
			t.Errorf("%s: listed %v, %v, want a refusal", itemType, files, err)
		}
	}
}
