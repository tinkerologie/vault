package runner

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/ws"
)

// The Backup Passphrase supplied for a restore or a Verification opens a
// Deduplicated Destination that another server made (#1012).

const (
	suppliedPassphrase1012 = "supplied-only-1012"
	wrongPassphrase1012    = "not-the-one-1012"
)

// recovered1012 is a replacement server: its own Server Key, a new database
// into which one two-item Restore Point was imported, and no saved passphrase.
type recovered1012 struct {
	r          *Runner
	db         *db.DB
	events     *charEvents
	rp         db.RestorePoint
	storageDir string
}

func newRecovered1012(t *testing.T, key []byte) recovered1012 {
	t.Helper()
	storageDir := t.TempDir()

	owner, ownerDB, _ := newOutcomeRunner(t)
	owner.serverKey = testServerKey()
	if err := ownerDB.SetSetting("encryption_passphrase", suppliedPassphrase1012); err != nil {
		t.Fatal(err)
	}
	dest := makeDedupDest(t, ownerDB, storageDir)
	jobID, err := ownerDB.CreateJob(db.Job{Name: "original", StorageDestID: dest.ID, BackupTypeChain: "full", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"one", "two"} {
		src := t.TempDir()
		if err := os.WriteFile(filepath.Join(src, name+".txt"), []byte("content of "+name), 0o600); err != nil {
			t.Fatal(err)
		}
		settings, _ := json.Marshal(map[string]string{"path": src})
		if _, err := ownerDB.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: name, Settings: string(settings)}); err != nil {
			t.Fatal(err)
		}
	}
	owner.RunJob(jobID)
	if run := d458LatestRun(t, ownerDB, jobID); run.Status != "completed" {
		t.Fatalf("backup = %q (%s)", run.Status, run.Log)
	}

	database, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	hub := ws.NewHub()
	go hub.Run()
	t.Cleanup(hub.Stop)
	events := charCaptureEvents(t, hub)
	r := New(database, hub, key)
	newDest := makeDedupDest(t, database, storageDir)
	found, err := r.ScanStorageManifests(newDest, suppliedPassphrase1012)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := importCount(r, newDest.ID, found, suppliedPassphrase1012); err != nil || n != 1 {
		t.Fatalf("import = %d, %v; want 1", n, err)
	}
	jobs, err := database.ListJobs()
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs = %+v, %v", jobs, err)
	}
	rps, err := database.ListRestorePoints(jobs[0].ID)
	if err != nil || len(rps) != 1 {
		t.Fatalf("restore points = %+v, %v", rps, err)
	}
	return recovered1012{r: r, db: database, events: events, rp: rps[0], storageDir: storageDir}
}

// restore runs a tracked restore of both items and returns the run and what
// was written below the restore location.
func (f recovered1012) restore(t *testing.T, passphrase string) (db.JobRun, map[string]string) {
	t.Helper()
	out := t.TempDir()
	f.r.RunRestore(f.rp, []RestoreTarget{{Name: "one", Type: "folder"}, {Name: "two", Type: "folder"}}, out, passphrase)
	return latestRestoreRun(t, f.db, f.rp.JobID), tree1012(t, out)
}

func (f recovered1012) verify(t *testing.T, mode VerifyMode, passphrase string) db.VerifyRun {
	t.Helper()
	id, err := f.r.RunVerifyWithPassphrase(f.rp, mode, passphrase)
	if err != nil {
		t.Fatal(err)
	}
	return waitForVerifyCompletion(t, f.db, id, 30*time.Second)
}

// tree1012 maps every regular file below root to its content.
func tree1012(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		body, err := os.ReadFile(p) // #nosec G304 -- test path
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		files[rel] = string(body)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

var restoredTree1012 = map[string]string{"one/one.txt": "content of one", "two/two.txt": "content of two"}

func TestDedupRestoreUsesSuppliedPassphrase(t *testing.T) {
	f := newRecovered1012(t, otherServerKey())
	before := tree1012(t, f.storageDir)

	run, got := f.restore(t, suppliedPassphrase1012)
	if run.Status != "completed" || run.ItemsDone != 2 {
		t.Fatalf("restore = %q, %d items done; log: %s", run.Status, run.ItemsDone, run.Log)
	}
	if !maps.Equal(got, restoredTree1012) {
		t.Fatalf("restored %v, want %v", got, restoredTree1012)
	}
	if !maps.Equal(tree1012(t, f.storageDir), before) {
		t.Fatal("the restore changed the Destination")
	}
}

func TestDedupVerificationUsesSuppliedPassphrase(t *testing.T) {
	f := newRecovered1012(t, otherServerKey())
	before := tree1012(t, f.storageDir)

	for _, mode := range []VerifyMode{VerifyModeQuick, VerifyModeDeep} {
		run := f.verify(t, mode, suppliedPassphrase1012)
		if run.Status != "passed" || run.FilesChecked == 0 {
			t.Errorf("%s Verification = %q, %d checked: %s", mode, run.Status, run.FilesChecked, run.ErrorSummary)
		}
	}
	if !maps.Equal(tree1012(t, f.storageDir), before) {
		t.Fatal("the Verification changed the Destination")
	}
}

// A wrong path or an unmounted share must give an error, not a new repository.
func TestDedupRestoreNeverCreatesRepository(t *testing.T) {
	f := newRecovered1012(t, otherServerKey())
	if err := os.RemoveAll(f.storageDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(f.storageDir, 0o750); err != nil {
		t.Fatal(err)
	}

	run, got := f.restore(t, suppliedPassphrase1012)
	if run.Status != "failed" || len(got) != 0 {
		t.Fatalf("restore = %q and wrote %v, want failed and nothing", run.Status, got)
	}
	entries, err := os.ReadDir(f.storageDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("the restore created %v on an empty Destination", entries)
	}
}

// Each reason a Destination stays locked has its own error, for restores and
// for Verification, and none of them writes anything or shows a passphrase.
func TestDedupLockedDestinationErrors(t *testing.T) {
	reasons := []error{dedup.ErrPassphraseMismatch, dedup.ErrPassphraseRequired, dedup.ErrNoPassphraseEscrow}
	for _, tc := range []struct {
		name       string
		passphrase string
		saved      string
		noEscrow   bool
		want       error
		message    string
	}{
		{name: "wrong passphrase", passphrase: wrongPassphrase1012, want: dedup.ErrPassphraseMismatch, message: "Backup Passphrase is wrong"},
		{name: "wrong supplied and saved", passphrase: wrongPassphrase1012, saved: "saved-but-wrong-1012", want: dedup.ErrPassphraseMismatch, message: "Backup Passphrase is wrong"},
		{name: "no passphrase", want: dedup.ErrPassphraseRequired, message: "Enter the Backup Passphrase"},
		{name: "no recovery copy", passphrase: suppliedPassphrase1012, noEscrow: true, want: dedup.ErrNoPassphraseEscrow, message: "has no recovery copy"},
		{name: "no recovery copy, no passphrase", noEscrow: true, want: dedup.ErrNoPassphraseEscrow, message: "has no recovery copy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecovered1012(t, otherServerKey())
			if tc.noEscrow {
				if err := os.Remove(filepath.Join(f.storageDir, "_vault", "master.escrow.age")); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.db.SetSetting("encryption_passphrase", tc.saved); err != nil {
				t.Fatal(err)
			}
			before := tree1012(t, f.storageDir)

			out := t.TempDir()
			err := f.r.RestoreItem(f.rp, "one", "folder", out, tc.passphrase)
			for _, reason := range reasons {
				if errors.Is(err, reason) != errors.Is(tc.want, reason) {
					t.Errorf("errors.Is(%v, %v) = %v", err, reason, errors.Is(err, reason))
				}
			}
			if !errors.Is(err, dedup.ErrServerKeyMismatch) {
				t.Errorf("%v no longer matches ErrServerKeyMismatch", err)
			}
			if got := tree1012(t, out); len(got) != 0 {
				t.Errorf("a failed open wrote %v", got)
			}

			run, got := f.restore(t, tc.passphrase)
			if run.Status != "failed" || len(got) != 0 {
				t.Errorf("tracked restore = %q and wrote %v, want failed and nothing", run.Status, got)
			}
			messages := []string{run.Log}
			for _, mode := range []VerifyMode{VerifyModeQuick, VerifyModeDeep} {
				v := f.verify(t, mode, tc.passphrase)
				if v.Status != "failed" {
					t.Errorf("%s Verification = %q, want failed", mode, v.Status)
				}
				messages = append(messages, v.ErrorSummary)
			}
			for _, m := range messages {
				if !strings.Contains(m, tc.message) {
					t.Errorf("message %q does not say %q", m, tc.message)
				}
			}
			if !maps.Equal(tree1012(t, f.storageDir), before) {
				t.Error("a failed open changed the Destination")
			}
		})
	}
}

// With a matching Server Key the passphrase is irrelevant, as before.
func TestDedupMatchingServerKeyIgnoresPassphrase(t *testing.T) {
	f := newRecovered1012(t, testServerKey())
	before := tree1012(t, f.storageDir)
	for _, pass := range []string{"", wrongPassphrase1012, suppliedPassphrase1012} {
		if run, got := f.restore(t, pass); run.Status != "completed" || !maps.Equal(got, restoredTree1012) {
			t.Errorf("passphrase %q: restore = %q, wrote %v", pass, run.Status, got)
		}
		for _, mode := range []VerifyMode{VerifyModeQuick, VerifyModeDeep} {
			if v := f.verify(t, mode, pass); v.Status != "passed" {
				t.Errorf("passphrase %q: %s Verification = %q: %s", pass, mode, v.Status, v.ErrorSummary)
			}
		}
	}
	if !maps.Equal(tree1012(t, f.storageDir), before) {
		t.Fatal("the Destination changed")
	}
}

// The passphrase is in no log line, run record, progress event or error,
// whether it opens the Destination or not.
func TestDedupSuppliedPassphraseIsNotRecorded(t *testing.T) {
	var logs syncBuffer
	prev := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prev) })

	f := newRecovered1012(t, otherServerKey())
	var records []any
	for _, pass := range []string{suppliedPassphrase1012, wrongPassphrase1012} {
		run, _ := f.restore(t, pass)
		entries, err := f.db.ListRunLogEntries(t.Context(), run.ID, 0, 1000)
		if err != nil || len(entries) == 0 {
			t.Fatalf("run log = %d entries, %v", len(entries), err)
		}
		records = append(records, run, entries, f.verify(t, VerifyModeQuick, pass), f.verify(t, VerifyModeDeep, pass))
	}
	activity, err := f.db.ListActivityLogs(1000, "", 0)
	if err != nil || len(activity) == 0 {
		t.Fatalf("activity log = %d entries, %v", len(activity), err)
	}
	settleEvents(t, f.r, f.events)
	if f.events.count("item_restore_done") != 2 || f.events.count("item_restore_failed") != 2 {
		t.Fatal("the restore events were not captured")
	}
	f.events.mu.Lock()
	defer f.events.mu.Unlock()
	recorded, err := json.Marshal([]any{records, activity, f.events.events})
	if err != nil {
		t.Fatal(err)
	}
	for _, pass := range []string{suppliedPassphrase1012, wrongPassphrase1012} {
		if strings.Contains(string(recorded), pass) {
			t.Errorf("a run record or event contains the passphrase %q", pass)
		}
		if strings.Contains(logs.String(), pass) {
			t.Errorf("the log contains the passphrase %q", pass)
		}
	}
}
