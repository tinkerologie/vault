package destinations

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/deststore"
	"github.com/tinkerologie/vault/internal/maintlock"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
)

func pbsConfig(changes map[string]string) string {
	cfg := map[string]string{
		"host": "pbs.example", "datastore": "store", "token_id": "vault@pbs!unraid", "token_secret": "s",
	}
	for k, v := range changes {
		cfg[k] = v
	}
	raw, _ := json.Marshal(cfg)
	return string(raw)
}

func encryptedJob(name string, dest int64) db.Job {
	return db.Job{Name: name, Enabled: true, BackupTypeChain: "full", StorageDestID: dest, Encryption: "age"}
}

func fingerprintOf(t *testing.T, d *db.DB, id int64) string {
	t.Helper()
	dest, err := d.GetStorageDestination(id)
	if err != nil {
		t.Fatal(err)
	}
	return deststore.KeyFingerprint(dest)
}

func TestKeyfileStaysWhileSomethingNeedsIt(t *testing.T) {
	i, d, _ := newIntake(t)
	intake := newJobIntake(i, d)
	file, fingerprint := pbstest.Keyfile(t, "scrypt", "pass")
	otherFile, otherPrint := pbstest.Keyfile(t, "none", "")
	dest := create(t, i, db.StorageDestination{Name: "pbs", Type: "pbs", Config: pbsConfig(nil)})

	update := func(changes map[string]string) error {
		_, _, err := i.Update(dest.ID, Change{Config: new(pbsConfig(changes))})
		return err
	}
	keep := map[string]string{"encryption_key": credentials.RedactionMarker, "encryption_key_passphrase": credentials.RedactionMarker, "token_secret": credentials.RedactionMarker}
	refused := func(what string, jobs, points int) {
		t.Helper()
		for how, changes := range map[string]map[string]string{"remove": nil, "replace": {"encryption_key": otherFile}} {
			inUse, ok := errors.AsType[*KeyfileInUseError](update(changes))
			if !ok || len(inUse.Jobs) != jobs || inUse.RestorePoints != points || !strings.Contains(inUse.Error(), "add a second Proxmox Backup Server Destination") {
				t.Errorf("%s, %s: %+v", what, how, inUse)
			}
		}
		if got := fingerprintOf(t, d, dest.ID); got != fingerprint {
			t.Fatalf("%s: the keyfile is now %q", what, got)
		}
	}

	if _, _, err := intake.Create(encryptedJob("early", dest.ID), nil); err == nil || !strings.Contains(err.Error(), "Import a keyfile") {
		t.Errorf("an encrypted Job without a keyfile: %v", err)
	}
	wantInvalid(t, update(map[string]string{"encryption_key": file, "encryption_key_passphrase": "wrong"}), "config", "passphrase")

	// Without a use it can be imported, replaced, removed and imported again.
	for _, changes := range []map[string]string{
		{"encryption_key": otherFile}, {"encryption_key": file, "encryption_key_passphrase": "pass"}, nil,
		{"encryption_key": file, "encryption_key_passphrase": "pass"},
	} {
		if err := update(changes); err != nil {
			t.Fatal(err)
		}
	}

	job, _, err := intake.Create(encryptedJob("Documents", dest.ID), nil)
	if err != nil {
		t.Fatal(err)
	}
	refused("an encrypted Job", 1, 0)

	run, err := d.CreateJobRun(db.JobRun{JobID: job.ID, Status: "completed", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	point := func(fingerprint string) {
		t.Helper()
		meta := fmt.Sprintf(`{"pbs":{"key_fingerprint":%q}}`, fingerprint)
		if fingerprint == "" {
			meta = "not JSON"
		}
		if _, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: run, JobID: job.ID, BackupType: "full", StorageDestID: dest.ID, Metadata: meta}); err != nil {
			t.Fatal(err)
		}
	}
	point(fingerprint)
	point("") // an old one does not count, and does no harm
	refused("a Job and a Restore Point", 1, 1)

	// Encryption is off, but the Restore Point is still encrypted.
	job.Encryption = "none"
	if _, _, err := intake.Update(job.ID, job, nil); err != nil {
		t.Fatal(err)
	}
	refused("a Restore Point", 0, 1)

	// Everything else can change, and so can the way the same key is stored.
	keep["host"], keep["token_secret"] = "new.example", "typed"
	if err := update(keep); err != nil {
		t.Errorf("another host: %v", err)
	}
	if _, _, err := i.Update(dest.ID, Change{Name: new("renamed")}); err != nil {
		t.Errorf("rename: %v", err)
	}
	if got := fingerprintOf(t, d, dest.ID); got != fingerprint {
		t.Errorf("the keyfile is now %q", got)
	}

	// A backup is running, and records its Restore Point at the end.
	release := maintlock.HoldDestination(d, dest.ID)
	if err := update(nil); !errors.Is(err, ErrBusy) {
		t.Errorf("during a backup: %v", err)
	}
	release()

	// A second Destination on the same server takes another keyfile.
	second := create(t, i, db.StorageDestination{Name: "second", Type: "pbs", Config: pbsConfig(map[string]string{"encryption_key": otherFile})})
	if got := fingerprintOf(t, d, second.ID); got != otherPrint {
		t.Errorf("second keyfile = %q", got)
	}
}

func TestKeyfileInUseNamesTheFirstJobs(t *testing.T) {
	err := &KeyfileInUseError{Jobs: []string{"a", "b", "c", "d", "e", "f", "g"}}
	if got := err.Error(); !strings.Contains(got, `"e" and 2 more`) || strings.Contains(got, `"f"`) {
		t.Errorf("error = %s", got)
	}
}

// Either the Job is refused or the keyfile stays, whoever is first.
func TestEncryptedJobRacesWithKeyfileRemoval(t *testing.T) {
	i, d, _ := newIntake(t)
	intake := newJobIntake(i, d)
	file, _ := pbstest.Keyfile(t, "none", "")
	for n := range 25 {
		name := fmt.Sprintf("race %d", n)
		dest := create(t, i, db.StorageDestination{Name: name, Type: "pbs", Config: pbsConfig(map[string]string{"encryption_key": file, "namespace": fmt.Sprintf("n%d", n)})})
		var jobErr, destErr error
		var wg sync.WaitGroup
		wg.Go(func() { _, _, jobErr = intake.Create(encryptedJob(name, dest.ID), nil) })
		wg.Go(func() { _, _, destErr = i.Update(dest.ID, Change{Config: new(pbsConfig(nil))}) })
		wg.Wait()
		if (jobErr == nil) == (destErr == nil) {
			t.Fatalf("Job: %v, keyfile removal: %v", jobErr, destErr)
		}
		if has := fingerprintOf(t, d, dest.ID) != ""; has != (jobErr == nil) {
			t.Fatalf("keyfile %v, Job: %v", has, jobErr)
		}
	}
}
