package runner

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
)

// A file changes after Vault read it and before the run ends. The next step of the
// Backup Chain must have it (#1131). The test moves the end of the first run into
// the future instead of making a run that takes that long.
func TestChangeDuringTheParentRunIsInTheNextStep(t *testing.T) {
	for name, tc := range map[string]struct {
		chain   string
		withPBS bool // the run reads everything, and the step is derived from that
		older   bool // the parent is from a release that did not record the time
	}{
		"incremental":               {chain: "incremental"},
		"differential":              {chain: "differential"},
		"next to PBS":               {chain: "incremental", withPBS: true},
		"older parent":              {chain: "incremental", older: true},
		"older parent, next to PBS": {chain: "incremental", withPBS: true, older: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPBSFixture(t, pbstest.New(t), "docs")
			classic := f.addDest("classic", false, true)
			if !tc.withPBS {
				if err := f.d.SetJobDestinations(t.Context(), f.jobID, nil); err != nil {
					t.Fatal(err)
				}
			}
			job := f.job()
			job.BackupTypeChain = tc.chain
			if err := f.d.UpdateJob(job); err != nil {
				t.Fatal(err)
			}
			f.completed()
			parent := f.last(classic)
			if _, _, ok := parent.ItemReadFrom("docs"); !ok {
				t.Fatalf("the Restore Point does not say when it was read: %s", parent.Metadata)
			}
			if _, err := f.d.Exec(`UPDATE restore_points SET created_at = ? WHERE id = ?`, time.Now().Add(time.Hour).UTC(), parent.ID); err != nil {
				t.Fatal(err)
			}
			if tc.older {
				if _, err := f.d.Exec(`UPDATE restore_points SET metadata = json_remove(metadata, '$.item_read_from') WHERE id = ?`, parent.ID); err != nil {
					t.Fatal(err)
				}
			}
			f.write("docs/first.txt", "changed during the run")
			f.completed()
			if _, err := f.d.Exec(`UPDATE restore_points SET created_at = ? WHERE id = ?`, parent.CreatedAt.Add(-time.Minute), parent.ID); err != nil {
				t.Fatal(err)
			}
			step := f.last(classic)
			if step.ID == parent.ID || step.BackupType != tc.chain {
				t.Fatalf("the second Restore Point is #%d, %s", step.ID, step.BackupType)
			}
			f.restores(step, "docs")
		})
	}
}

func TestParentReferenceTime(t *testing.T) {
	end := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	start, read := end.Add(-time.Hour), end.Add(-30*time.Minute+123*time.Millisecond)
	meta := func(from time.Time) string {
		return `{"item_read_from":{"web":"` + from.Format(time.RFC3339Nano) + `"},"volumes_read_from":{"web":{"/a":"` + start.Format(time.RFC3339Nano) + `"}}}`
	}
	for name, tc := range map[string]struct {
		bt        backupTypeResult
		want      time.Time
		known     bool
		hasVolume bool
	}{
		"recorded":              {backupTypeResult{ParentRP: &db.RestorePoint{CreatedAt: end, Metadata: meta(read)}, parentStart: start}, read, true, true},
		"older release":         {backupTypeResult{ParentRP: &db.RestorePoint{CreatedAt: end}, parentStart: start}, start.Add(-2 * time.Second), true, false},
		"later than its point":  {backupTypeResult{ParentRP: &db.RestorePoint{CreatedAt: end, Metadata: meta(end.Add(time.Hour))}, parentStart: start}, start.Add(-2 * time.Second), true, false},
		"imported, without run": {backupTypeResult{ParentRP: &db.RestorePoint{CreatedAt: end, Metadata: `{`}}, end.Add(-2 * time.Second), false, false},
	} {
		since, volumes, known := tc.bt.changedSince("web")
		if !since.Equal(tc.want) || known != tc.known || (len(volumes) > 0) != tc.hasVolume {
			t.Errorf("%s: %v, %v, %v", name, since, volumes, known)
		}
		settings := map[string]any{}
		tc.bt.setChangedSince(settings, "container", "web")
		_, sqlite := settings[engine.SettingSQLiteChangedSince]
		_, hasVolume := settings[engine.SettingVolumesChangedSince]
		if settings["changed_since"] != tc.want.Format(time.RFC3339Nano) || sqlite != tc.known || hasVolume != tc.hasVolume {
			t.Errorf("%s: settings = %v", name, settings)
		}
	}
}

func TestReadStartOfItemsWithOneName(t *testing.T) {
	at := time.Date(2026, 12, 30, 10, 0, 0, 5000000, time.UTC)
	d := &fanoutDelivery{itemReadFrom: map[string]string{}, volumesReadFrom: map[string]map[string]string{}}
	note := func(itemType string, start engine.ReadStart) {
		d.noteReadStart(capturedItemEntry{dbItem: db.JobItem{ItemName: "web", ItemType: itemType}, readFrom: start})
	}
	note("vm", engine.ReadStart{Item: at.Add(-time.Hour)})
	note("folder", engine.ReadStart{})
	if len(d.itemReadFrom) != 0 {
		t.Errorf("recorded %v", d.itemReadFrom)
	}
	note("container", engine.ReadStart{Item: at, Volumes: map[string]time.Time{"/a": at.Add(-time.Minute)}})
	note("folder", engine.ReadStart{Item: at.Add(time.Minute)})
	if d.itemReadFrom["web"] != "2026-12-30T10:00:00.005Z" || d.volumesReadFrom["web"]["/a"] != "2026-12-30T09:59:00.005Z" {
		t.Errorf("recorded %v, %v", d.itemReadFrom, d.volumesReadFrom)
	}
}

// What a container writes while it stops is in the backup, so the stored time must
// not make the next run stop it again.
func TestContainerIsNotStoppedAgainForWhatItWroteAtTheStop(t *testing.T) {
	config := t.TempDir()
	write1084(t, filepath.Join(config, "a.txt"), "a", time.Hour)
	c := startChain1084(t, "incremental", config, nil)
	if _, err := c.d.Exec(`UPDATE job_items SET settings = json_remove(settings, '$.no_stop', '$.' || ?) WHERE job_id = ?`, engine.SettingSQLiteOnlineBackup, c.run.JobID); err != nil {
		t.Fatal(err)
	}
	var stops atomic.Int32
	docker := c.fake.serve("plex", config)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/stop"):
			stops.Add(1)
			write1084(t, filepath.Join(config, "last-words.txt"), "written while it stops", 0)
			time.Sleep(50 * time.Millisecond) // Docker answers after it cleaned up
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/start"):
			w.WriteHeader(http.StatusNoContent)
		default:
			docker.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))

	time.Sleep(20 * time.Millisecond)
	write1084(t, filepath.Join(config, "a.txt"), "changed", 0)
	rp := c.backup()
	c.wantArchived(rp, "/config", "a.txt,last-words.txt")
	if n := stops.Load(); n != 1 {
		t.Fatalf("%d stops, want 1", n)
	}
	for range 2 {
		rp = c.backup()
		c.wantArchived(rp, "/config", engine.SkipReasonUnchanged)
	}
	if n := stops.Load(); n != 1 {
		t.Errorf("%d stops, want 1", n)
	}
}
