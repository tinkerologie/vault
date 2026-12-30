package runner

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
	"github.com/tinkerologie/vault/internal/pbsdest"
)

// setKeyfile stores a config with this keyfile, or without one, past Destination
// Intake: as in a database from another server.
func (f *pbsFixture) setKeyfile(file, passphrase string) {
	f.t.Helper()
	var cfg pbsdest.PBSConfig
	if err := json.Unmarshal([]byte(f.dest.Config), &cfg); err != nil {
		f.t.Fatal(err)
	}
	cfg.EncryptionKey, cfg.EncryptionKeyPassphrase = file, passphrase
	raw, _ := json.Marshal(cfg)
	checked, err := pbsdest.CheckConfig(string(raw), "")
	if err != nil {
		f.t.Fatal(err)
	}
	f.dest.Config = checked
	if err := f.d.UpdateStorageDestination(f.dest); err != nil {
		f.t.Fatal(err)
	}
}

func (f *pbsFixture) encryptJob() {
	f.t.Helper()
	if _, err := f.d.Exec("UPDATE jobs SET encryption = 'age' WHERE id = ?", f.jobID); err != nil {
		f.t.Fatal(err)
	}
}

func TestPBSEncryptedBackupAndRestore(t *testing.T) {
	f := newPBSFixture(t, pbsServer(t), "docs")
	file, fingerprint := pbstest.Keyfile(t, "scrypt", "pass")
	f.setKeyfile(file, "pass")
	f.encryptJob() // no Backup Passphrase is set: it is not used here
	run := f.run()
	if run.Status != "completed" {
		t.Fatalf("run = %+v\n%s", run, f.runLog(run.ID))
	}
	if log := f.runLog(run.ID); strings.Contains(log, `"kdf`) || !strings.Contains(log, fingerprint) {
		t.Errorf("run log = %s", log)
	}
	rp := f.points()[0]
	snapshot, _, err := rp.PBSSnapshot()
	if err != nil || snapshot.KeyFingerprint != fingerprint {
		t.Fatalf("record = %+v, %v", snapshot, err)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(rp.Metadata), &meta); err != nil || meta["encryption"] != db.EncryptionKeyfile {
		t.Errorf("encryption = %v, %v", meta["encryption"], err)
	}
	list, _ := f.group()
	files, err := f.client.Files(t.Context(), list[0].Ref)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if file.CryptMode != "encrypt" && file.Name != "index.json.blob" {
			t.Errorf("%s has the mode %q", file.Name, file.CryptMode)
		}
	}

	job, err := f.d.GetJob(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	attempt := func(name string, status, detail string) {
		t.Helper()
		var got PreflightCheck
		for _, c := range f.r.PreflightRestore(t.Context(), job, rp, PreflightRestoreOptions{Items: []string{"docs"}, ItemTypes: map[string]string{"docs": "folder"}, Destination: t.TempDir()}).Checks {
			if c.ID == "decryptable" {
				got = c
			}
		}
		if got.Status != status || !strings.Contains(got.Detail, detail) || got.Code != "" {
			t.Errorf("%s: check = %+v", name, got)
		}
		dest := filepath.Join(t.TempDir(), "restored")
		err := f.r.RestoreItem(rp, "docs", "folder", dest, "")
		if status == "ok" {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			return
		}
		if err == nil || !strings.Contains(err.Error(), detail) {
			t.Errorf("%s: restore: %v", name, err)
		}
		if _, err := os.Stat(dest); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: the restore touched the target: %v", name, err)
		}
	}
	attempt("right keyfile", "ok", "PBS keyfile")
	other, _ := pbstest.Keyfile(t, "none", "")
	f.setKeyfile(other, "")
	attempt("wrong keyfile", "fail", "It needs the keyfile with the fingerprint "+fingerprint)
	f.setKeyfile("", "")
	attempt("no keyfile", "fail", "has no PBS keyfile")
}

// A keyfile encrypts what every Job stores, also a Job that does not ask for it.
func TestPBSKeyfileEncryptsEveryJob(t *testing.T) {
	f := newPBSFixture(t, pbsServer(t), "docs")
	file, fingerprint := pbstest.Keyfile(t, "none", "")
	f.setKeyfile(file, "")
	if run := f.run(); run.Status != "completed" {
		t.Fatalf("run = %+v\n%s", run, f.runLog(run.ID))
	}
	if s, _, err := f.points()[0].PBSSnapshot(); err != nil || s.KeyFingerprint != fingerprint {
		t.Errorf("record = %+v, %v", s, err)
	}
}

// Job Intake refuses this combination, but the database can hold it. Nothing is
// sent, and there is no retry.
func TestPBSEncryptedJobWithoutKeyfileFails(t *testing.T) {
	f := newPBSFixture(t, pbsServer(t), "docs")
	f.encryptJob()
	run := f.run()
	if len(run.Destinations) != 1 || run.Destinations[0].Status != "failed" || run.RetryNextAt != nil ||
		!strings.Contains(run.Destinations[0].Error, "has no PBS keyfile") {
		t.Errorf("run = %+v\n%s", run, f.runLog(run.ID))
	}
	if len(f.points()) != 0 {
		t.Error("the run made a Restore Point")
	}
	id, _ := f.d.GetSetting(db.PBSServerIDSetting, "")
	if list, _ := f.client.ListSnapshots(t.Context(), pbs.Group{ID: id + "-job-1"}); len(list) != 0 {
		t.Errorf("snapshots = %v", list)
	}
}

// The keyfile goes away after the run has checked its Destinations.
func TestPBSStartChecksTheKeyfileAgain(t *testing.T) {
	f := newPBSFixture(t, pbsServer(t), "docs")
	file, _ := pbstest.Keyfile(t, "none", "")
	f.setKeyfile(file, "")
	stale := f.dest
	f.setKeyfile("", "")
	f.encryptJob()
	job, err := f.d.GetJob(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	target := &fanoutTarget{dest: stale, pbs: &pbsDelivery{}}
	err = f.r.startPBSSnapshot(t.Context(), job, 0, target)
	if target.pbs.backup != nil {
		target.pbs.backup.Close()
		t.Error("a backup session is open")
	}
	if err == nil || !strings.Contains(err.Error(), "has no PBS keyfile") {
		t.Errorf("error = %v", err)
	}
}
