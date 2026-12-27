package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/contents"
	"github.com/tinkerologie/vault/internal/engine"
)

// A restore of a container's classic chain takes nothing from a deduplicated
// step. Vault starts a new chain after one. If a point still has such a step, it
// is not listed as if a restore brought back the files of that step.
func TestContainerChainAfterADeduplicatedRun(t *testing.T) {
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "old.txt"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := &fakeDockerForDrill{t: t}
	first, d := runSQLiteContainerChain(t, fake, src, true, "incremental", nil)
	job, err := d.GetJob(first.JobID)
	if err != nil {
		t.Fatal(err)
	}
	dest, err := d.GetStorageDestination(job.StorageDestID)
	if err != nil {
		t.Fatal(err)
	}
	dest.DedupEnabled = false
	if err := d.UpdateStorageDestination(dest); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "new.txt"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := New(d, nil, make([]byte, 32))
	r.RunJob(job.ID)
	rp, err := d.GetLastRestorePoint(job.ID)
	if err != nil || rp.BackupType != "full" {
		t.Fatalf("restore point = %+v, %v; want a new full backup", rp, err)
	}
	if _, deduplicated, err := rp.ItemManifest("plex"); deduplicated || err != nil {
		t.Fatalf("the second run is deduplicated: %v, %v", deduplicated, err)
	}
	points, err := d.ListRestorePoints(job.ID)
	if err != nil || len(points) != 2 {
		t.Fatalf("points = %+v, %v", points, err)
	}
	for _, p := range points {
		if p.ID != rp.ID {
			rp.BackupType, rp.ParentRestorePointID = "incremental", p.ID
		}
	}
	if rp.ID, err = d.CreateRestorePoint(rp); err != nil {
		t.Fatal(err)
	}
	// The daemon reads the first run's manifest only while the destination is a
	// deduplicated one.
	dest.DedupEnabled = true
	if err := d.UpdateStorageDestination(dest); err != nil {
		t.Fatal(err)
	}

	fake.drilling.Store(true)
	restored := func() string {
		t.Helper()
		out := t.TempDir()
		warnings := &engine.RestoreWarnings{}
		ctx := engine.WithRestoreWarnings(engine.WithIsolatedDrill(context.Background()), warnings)
		defer func() {
			if list := warnings.List(); len(list) != 1 || !strings.Contains(list[0], "is deduplicated, and nothing was restored from it") {
				t.Errorf("warnings = %q, want one about the deduplicated step", list)
			}
		}()
		if err := r.restoreItemChain(ctx, rp, "plex", "container", out, "", nil, false, restoreProgressReporter{}); err != nil {
			t.Logf("restore: %v", err)
		}
		names := ""
		for _, n := range []string{"new.txt", "old.txt"} {
			if _, err := os.Stat(filepath.Join(out, filepath.Base(src), n)); err == nil {
				names += "/config/" + n + ","
			}
		}
		return names
	}
	l, err := r.ListForDrill(context.Background(), rp, "plex", "container")
	if err != nil || paths(l)+"," != "/config/new.txt,/config/old.txt," {
		t.Errorf("listed %s, %v", paths(l), err)
	}
	if got := restored(); got != "/config/new.txt,/config/old.txt," {
		t.Errorf("restored %s", got)
	}

	// Without the volume in the classic run a restore lacks it.
	var cfg struct{ Path string }
	if err := json.Unmarshal([]byte(dest.Config), &cfg); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(cfg.Path, rp.StoragePath, "plex", "volumes.json")
	archives, err := filepath.Glob(filepath.Join(filepath.Dir(file), "volume_*"))
	if err != nil || len(archives) == 0 {
		t.Fatalf("archives = %v, %v", archives, err)
	}
	for _, a := range archives {
		if err := os.Remove(a); err != nil {
			t.Fatal(err)
		}
	}
	body, err := json.Marshal([]map[string]any{{"source": src, "destination": "/config", "backed_up": false, "skip_reason": engine.SkipReasonUnchanged}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if l, err := r.ListForDrill(context.Background(), rp, "plex", "container"); !errors.Is(err, contents.ErrIncomplete) {
		t.Errorf("listed %s, %v; want ErrIncomplete", paths(l), err)
	}
	if got := restored(); got != "" {
		t.Errorf("restored %s from the deduplicated run", got)
	}
}
