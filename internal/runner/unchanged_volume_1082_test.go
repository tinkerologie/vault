package runner

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// A volume that an incremental skipped because nothing in it changed is still
// part of the Restore Point: a Restore Drill tests its database, and its files
// can be picked and restored (#1082).
func TestUnchangedVolumesOfAnIncrementalContainerBackup(t *testing.T) {
	config, data := t.TempDir(), t.TempDir()
	write := func(p, body string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-time.Hour)
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	writeSQLiteDB791(t, filepath.Join(config, "app.db"))
	writeSQLiteDB791(t, filepath.Join(data, "library.db"))
	// Without a write-ahead log the online backup leaves no files behind.
	lib, err := sql.Open("sqlite", filepath.Join(data, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.Exec("PRAGMA journal_mode=DELETE"); err != nil {
		t.Fatal(err)
	}
	if err := lib.Close(); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(data, "note.txt"), "unchanged")
	// The online backup of the first run opens the database, which touches the
	// folder.
	idle := func() {
		t.Helper()
		old := time.Now().Add(-time.Hour)
		for _, p := range []string{filepath.Join(data, "library.db"), data} {
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	idle()

	fake := &fakeDockerForDrill{t: t, more: map[string]string{"/data": data}}
	backup, d := runSQLiteContainerChain(t, fake, config, false, "incremental", func() {
		idle()
		if err := os.WriteFile(filepath.Join(config, "new.txt"), []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}
	})
	rp, err := d.GetLastRestorePoint(backup.JobID)
	if err != nil || rp.BackupType != "incremental" {
		t.Fatalf("restore point = %+v, %v", rp, err)
	}
	r := New(d, nil, make([]byte, 32))
	job, err := d.GetJob(rp.JobID)
	if err != nil {
		t.Fatal(err)
	}
	destination, err := d.GetStorageDestination(job.StorageDestID)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct{ Path string }
	if err := json.Unmarshal([]byte(destination.Config), &cfg); err != nil {
		t.Fatal(err)
	}
	stored, err := os.ReadFile(filepath.Join(cfg.Path, rp.StoragePath, "plex", "volumes.json"))
	if err != nil || strings.Count(string(stored), engine.SkipReasonUnchanged) != 1 {
		t.Fatalf("want /data skipped as unchanged: %s, %v", stored, err)
	}

	l, err := r.ListForDrill(context.Background(), rp, "plex", "container")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := paths(l), "/config/app.db*,/config/new.txt,/data/library.db*,/data/note.txt"; got != want {
		t.Errorf("listed %s, want %s", got, want)
	}

	fake.drilling.Store(true)
	dest := t.TempDir()
	picked := []string{"/data/note.txt"}
	if err := r.restoreItemChain(engine.WithIsolatedDrill(context.Background()), rp, "plex", "container", dest, "", picked, false, restoreProgressReporter{}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	// A volume is restored into a folder with the name of its source.
	if got, err := os.ReadFile(filepath.Join(dest, filepath.Base(data), "note.txt")); err != nil || string(got) != "unchanged" {
		t.Errorf("restored note.txt = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dest, filepath.Base(data), "library.db")); !os.IsNotExist(err) {
		t.Errorf("a file that was not picked was restored: %v", err)
	}

	run, staged := drillRunStaged(t, d, backup)
	if run.Status != db.DrillStatusPassed || len(run.Items) != 1 || !strings.Contains(run.Items[0].ProbeDetail, "2 of 2 SQLite databases passed") {
		t.Errorf("drill = %+v", run)
	}
	if !strings.Contains(strings.Join(staged, ","), "library.db") {
		t.Errorf("the drill restored %v, want library.db among them", staged)
	}
}

// A single-file mount that a chain step skipped as unchanged comes back as a
// file. That step does not record that the mount is one (#1082).
func TestUnchangedSingleFileMountIsRestoredAsAFile(t *testing.T) {
	ctrcovDockerDaemon(t)
	fx := newCtrcovRunnerFixture(t)
	const mount = `"source":"/mnt/user/appdata/app.conf","destination":"/etc/app.conf"`
	config := []byte(`{"Name":"/app","Config":{"Image":"fixture/app:backup"},"State":{"Running":true},` +
		`"Mounts":[{"Type":"bind","Source":"/mnt/user/appdata/app.conf","Destination":"/etc/app.conf"}]}`)
	base := fx.point(t, "full", "", 0, map[string][]byte{
		"config.json": config, "image.tar": []byte("fixture image"),
		"volume_0.tar": fldcovTar(t, []fldcovEntry{{name: "app.conf", body: "listen 80"}}),
		"volumes.json": []byte(`[{` + mount + `,"backed_up":true,"archive":"volume_0.tar","is_file":true}]`),
	})
	next := fx.point(t, "incr", "", base.Point.ID, map[string][]byte{
		"config.json":  config,
		"volumes.json": []byte(`[{` + mount + `,"backed_up":false,"skip_reason":"` + engine.SkipReasonUnchanged + `"}]`),
	})
	plan := fx.plan(base, next)
	out := t.TempDir()
	work, err := fx.r.ReviewContainerRestore(t.Context(), plan, out, "", false)
	if err != nil {
		t.Fatalf("review: %v", err)
	}
	if err := work.restore(t.Context(), fx.r, ctrcovApproved(plan, nil), "", restoreProgressReporter{}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(out, "app.conf")); err != nil || string(got) != "listen 80" {
		t.Errorf("restored app.conf = %q, %v", got, err)
	}
}
