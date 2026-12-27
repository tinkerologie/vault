package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/contents"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// A drill fails when a step of the chain lost the archive of a volume, and says
// which volume, also when the volume has no database to test (#1078).
func TestDrillFailsWithoutTheArchiveOfAVolume(t *testing.T) {
	for name, tt := range map[string]struct {
		newest bool   // whose archive is gone: the last run's, or the full backup's
		volume string // the one that loses it
	}{
		"newest step":                         {true, "/config"},
		"unchanged volume in an older step":   {false, "/data"},
		"changed volume, archive of the full": {false, "/config"},
	} {
		t.Run(name, func(t *testing.T) {
			config, data := t.TempDir(), t.TempDir()
			writeSQLiteDB791(t, filepath.Join(config, "app.db"))
			note := filepath.Join(data, "note.txt")
			if err := os.WriteFile(note, []byte("unchanged"), 0o600); err != nil {
				t.Fatal(err)
			}
			old := time.Now().Add(-time.Hour)
			for _, p := range []string{note, data} {
				if err := os.Chtimes(p, old, old); err != nil {
					t.Fatal(err)
				}
			}
			fake := &fakeDockerForDrill{t: t, more: map[string]string{"/data": data}}
			backup, d := runSQLiteContainerChain(t, fake, config, false, "incremental", func() {
				if err := os.WriteFile(filepath.Join(config, "new.txt"), []byte("new"), 0o600); err != nil {
					t.Fatal(err)
				}
			})
			points, err := d.ListRestorePoints(backup.JobID)
			if err != nil || len(points) != 2 {
				t.Fatalf("points = %+v, %v", points, err)
			}
			rp, err := d.GetLastRestorePoint(backup.JobID)
			if err != nil || rp.BackupType != "incremental" {
				t.Fatalf("last point = %+v, %v", rp, err)
			}
			from := rp
			for _, p := range points {
				if !tt.newest && p.ID != rp.ID {
					from = p
				}
			}

			job, err := d.GetJob(rp.JobID)
			if err != nil {
				t.Fatal(err)
			}
			dest, err := d.GetStorageDestination(job.StorageDestID)
			if err != nil {
				t.Fatal(err)
			}
			var cfg struct{ Path string }
			if err := json.Unmarshal([]byte(dest.Config), &cfg); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(cfg.Path, from.StoragePath, "plex")
			body, err := os.ReadFile(filepath.Join(dir, "volumes.json"))
			if err != nil {
				t.Fatal(err)
			}
			var volumes []engine.VolumeManifestEntry
			if err := json.Unmarshal(body, &volumes); err != nil {
				t.Fatal(err)
			}
			removed := false
			for _, v := range volumes {
				if v.Destination == tt.volume && v.BackedUp {
					if err := os.Remove(filepath.Join(dir, v.Archive)); err != nil {
						t.Fatal(err)
					}
					removed = true
				}
			}
			if !removed {
				t.Fatalf("%s is not archived in %s", tt.volume, body)
			}

			fake.drilling.Store(true)
			if l, err := New(d, nil, make([]byte, 32)).ListForDrill(context.Background(), rp, "plex", "container"); !errors.Is(err, contents.ErrIncomplete) {
				t.Errorf("listed %s, %v; want ErrIncomplete", paths(l), err)
			}
			run, _ := drillRunStaged(t, d, backup)
			if run.Status != db.DrillStatusFailed || len(run.Items) != 1 {
				t.Fatalf("drill = %+v, want failed", run)
			}
			if said, _ := json.Marshal(run.Items[0]); !strings.Contains(string(said), "volume "+tt.volume) {
				t.Errorf("the drill does not name %s: %s", tt.volume, said)
			}
		})
	}
}
