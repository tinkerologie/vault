package runner

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/storage"
)

// Once a Backup Passphrase is set, the readable latest copy goes away, and
// nothing else in _vault does (#1047).
func TestEncryptedDatabaseBackupRemovesReadableLatest(t *testing.T) {
	r, database := a458Runner(t)
	root := t.TempDir()
	dest := a458LocalDest(t, database, "job destination", root)
	dir := filepath.Join(root, dbBackupBaseDir)
	snapshot := filepath.Join(t.TempDir(), "snapshot.db")
	if err := database.BackupToFile(t.Context(), snapshot); err != nil {
		t.Fatal(err)
	}
	if err := r.backupDatabaseToDest(t.Context(), dest, snapshot, "2026-11-12T01-00-00", ""); err != nil {
		t.Fatal(err)
	}
	keep := []string{"vault.db", "vault.db.latest.db.mine", "vault.db.2026-11-12T01-00-00.db"}
	for _, name := range keep[:2] {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.backupDatabaseToDest(t.Context(), dest, snapshot, "2026-11-13T01-00-00", "fixture-value"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "vault.db.latest.db")); !os.IsNotExist(err) {
		t.Errorf("readable latest copy is still there: %v", err)
	}
	for _, name := range keep {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s was removed: %v", name, err)
		}
	}
	if got, want := readDatabaseExport(t, filepath.Join(dir, "vault.db.latest.age"), "fixture-value"), readDatabaseExport(t, snapshot, ""); !bytes.Equal(got, want) {
		t.Error("the encrypted latest copy differs from the database")
	}
}

// corruptingAdapter returns other content than was stored.
type corruptingAdapter struct{ storage.Adapter }

func (corruptingAdapter) Read(string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("not an age file")), nil
}

type unreadableAdapter struct{ storage.Adapter }

func (unreadableAdapter) Read(string) (io.ReadCloser, error) {
	return nil, errors.New("connection lost")
}

func TestReadableLatestStaysWhenTheEncryptedCopyIsNotGood(t *testing.T) {
	root := t.TempDir()
	local, err := storage.NewAdapter("local", `{"path":"`+root+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(t.TempDir(), "snapshot.db")
	if err := os.WriteFile(snapshot, []byte("current"), 0o600); err != nil {
		t.Fatal(err)
	}
	readable := filepath.Join(root, readableLatestPath)
	encrypted := filepath.Join(dbBackupBaseDir, "vault.db.latest.age")
	if err := writeDBOnce(local, snapshot, readableLatestPath, ""); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "other.db")
	if err := os.WriteFile(other, []byte("an older database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeDBOnce(local, other, encrypted, "fixture-value"); err != nil {
		t.Fatal(err)
	}
	for name, adapter := range map[string]storage.Adapter{
		"corrupt": corruptingAdapter{local}, "unreadable": unreadableAdapter{local}, "different": local,
	} {
		if err := removeReadableLatest(adapter, snapshot, encrypted, "fixture-value"); err == nil {
			t.Errorf("%s: want an error", name)
		}
		if _, err := os.Stat(readable); err != nil {
			t.Fatalf("%s: the readable copy was removed: %v", name, err)
		}
	}
}
