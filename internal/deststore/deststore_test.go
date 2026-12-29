package deststore_test

import (
	"errors"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/deststore"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/storage"
)

func wantRefusal(t *testing.T, err error, typ string, action destsupport.Action) {
	t.Helper()
	refused, ok := errors.AsType[*destsupport.UnsupportedError](err)
	if !ok || refused.Type != typ || refused.Action != action {
		t.Errorf("error = %v, want %q refused for %s", err, typ, action)
	}
}

func TestOpenRefusesWhatTheDestinationDoesNotSupport(t *testing.T) {
	local := db.StorageDestination{Type: "local", Config: `{"path":"` + t.TempDir() + `"}`}
	_, err := deststore.Open(local, destsupport.Mount)
	wantRefusal(t, err, "local", destsupport.Mount)

	_, err = deststore.Open(db.StorageDestination{Type: "nothing"}, destsupport.OrphanCleanup)
	wantRefusal(t, err, "nothing", destsupport.OrphanCleanup)

	adapter, err := deststore.Open(local, destsupport.OrphanCleanup)
	if err != nil {
		t.Fatal(err)
	}
	storage.CloseAdapter(adapter)
}

func TestCheckTarget(t *testing.T) {
	local, dedup := db.StorageDestination{Type: "local"}, db.StorageDestination{Type: "local", DedupEnabled: true}
	nothing := db.StorageDestination{Type: "nothing"}
	job := db.Job{Encryption: "age", BackupTypeChain: "incremental", AutoIncludeContainers: true}
	items := []db.JobItem{{ItemType: "folder"}, {ItemType: "vm"}, {ItemType: "other"}}
	for _, dest := range []db.StorageDestination{local, dedup} {
		for _, secondary := range []bool{false, true} {
			if err := deststore.CheckTarget(dest, secondary, job, items); err != nil {
				t.Error(err)
			}
		}
	}
	wantRefusal(t, deststore.CheckTarget(nothing, false, db.Job{}, nil), "nothing", destsupport.Primary)
	wantRefusal(t, deststore.CheckTarget(nothing, true, db.Job{}, nil), "nothing", destsupport.Secondary)
}

func TestCheckOptionsNeedsOneDestinationThatSupportsThem(t *testing.T) {
	local, nothing := db.StorageDestination{Type: "local"}, db.StorageDestination{Type: "nothing"}
	for action, job := range map[destsupport.Action]db.Job{
		destsupport.IncrementalBackups: {BackupTypeChain: "differential"},
		destsupport.Verification:       {VerifySchedule: "0 1 * * *"},
		destsupport.RestoreDrills:      {DrillSchedule: "0 1 * * *"},
	} {
		wantRefusal(t, deststore.CheckOptions(job, []db.StorageDestination{nothing}), "nothing", action)
		if err := deststore.CheckOptions(job, []db.StorageDestination{nothing, local}); err != nil {
			t.Error(err)
		}
	}
	if err := deststore.CheckOptions(db.Job{BackupTypeChain: "full"}, []db.StorageDestination{nothing}); err != nil {
		t.Error(err)
	}
}
