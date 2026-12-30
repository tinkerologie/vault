package deststore

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/storage"
)

// CheckTarget names only the first refusal, so the needs of a Job are checked
// one by one here: each of them is refused by itself, whatever the tickets of
// #1093 switch on before it.
func TestPBSRefusesEachNeedOfAJob(t *testing.T) {
	flashItem := db.JobItem{ItemType: "folder", ItemID: "flash", ItemName: "Flash Drive", Settings: `{"path":"/boot","preset":"flash"}`}
	job := db.Job{Encryption: "age", AutoIncludeContainers: true}
	items := []db.JobItem{
		{ItemType: "container"}, {ItemType: "vm"}, {ItemType: "folder"}, {ItemType: "plugin"}, {ItemType: "zfs"}, flashItem,
		{ItemType: "container", Settings: `{"skip_backup":true,"group":"db"}`}, // stopped and started only
		{ItemType: "other"},
	}
	want := []destsupport.Action{
		destsupport.Primary, destsupport.BackupContainers,
		destsupport.BackupContainers, destsupport.BackupVMs, destsupport.BackupFolders, destsupport.BackupPlugins,
		destsupport.BackupZFS, destsupport.BackupFlash,
	}
	if got := targetNeeds(false, job, items); !slices.Equal(got, want) {
		t.Fatalf("needs = %v, want %v", got, want)
	}
	if got := targetNeeds(true, db.Job{}, nil); !slices.Equal(got, []destsupport.Action{destsupport.Secondary}) {
		t.Errorf("needs of a Secondary = %v", got)
	}
	pbs := db.StorageDestination{Type: "pbs"}
	for _, action := range append(want, destsupport.Streaming, destsupport.FileStorage) {
		if action == destsupport.Primary || action == destsupport.BackupFolders || action == destsupport.BackupContainers {
			continue
		}
		refused(t, pbs.Check(action), action)
	}
	if err := CheckTarget(pbs, false, db.Job{}, []db.JobItem{{ItemType: "folder"}, {ItemType: "container"}}); err != nil {
		t.Errorf("a Job with a folder and a container: %v", err)
	}
	refused(t, CheckTarget(pbs, false, job, items), destsupport.BackupVMs)
	refused(t, CheckTarget(pbs, false, db.Job{}, items), destsupport.BackupVMs)
	refused(t, CheckTarget(pbs, false, db.Job{}, []db.JobItem{{ItemType: "folder"}, flashItem}), destsupport.BackupFlash)
	// Next to other Destinations it refuses the same.
	if err := CheckTarget(pbs, true, db.Job{}, []db.JobItem{{ItemType: "folder"}}); err != nil {
		t.Errorf("a Secondary for a folder: %v", err)
	}
	refused(t, CheckTarget(pbs, true, job, items), destsupport.BackupVMs)
	refused(t, CheckTarget(pbs, true, db.Job{}, []db.JobItem{{ItemType: "folder"}, {ItemType: "vm"}}), destsupport.BackupVMs)
	refused(t, CheckTarget(pbs, true, db.Job{}, []db.JobItem{{ItemType: "folder"}, {ItemType: "zfs"}}), destsupport.BackupZFS)
	for action, job := range map[destsupport.Action]db.Job{
		destsupport.IncrementalBackups: {BackupTypeChain: "incremental"},
		destsupport.Verification:       {VerifySchedule: "0 1 * * *"},
		destsupport.RestoreDrills:      {DrillSchedule: "0 1 * * *"},
	} {
		refused(t, CheckOptions(job, []db.StorageDestination{pbs}), action)
	}
}

// An encrypted Job needs the Backup Passphrase or a keyfile of the Destination
// (#1126).
func TestEncryptedJobNeedsEncryptionOnTheDestination(t *testing.T) {
	job := db.Job{Encryption: "age"}
	const config = `{"host":"pbs.example","encryption_key":"{}","encryption_key_fingerprint":"aa"}`
	for name, dest := range map[string]db.StorageDestination{
		"file storage":       {Type: "local"},
		"PBS with a keyfile": {Type: "pbs", Config: config},
	} {
		if err := CheckTarget(dest, false, job, nil); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	bare := db.StorageDestination{Name: "Backup Server", Type: "pbs", Config: `{"host":"pbs.example"}`}
	err := CheckTarget(bare, false, job, nil)
	refused(t, err, destsupport.Encryption)
	if missing, ok := errors.AsType[*KeyfileMissingError](err); !ok || !strings.Contains(missing.Error(), `"Backup Server" has no PBS keyfile`) {
		t.Errorf("without a keyfile: %v", err)
	}
	refusedType(t, CheckEncryption(db.StorageDestination{Type: "nothing"}, job), "nothing", destsupport.Encryption)
	if err := CheckTarget(bare, false, db.Job{Encryption: "none"}, nil); err != nil {
		t.Errorf("a Job without encryption: %v", err)
	}
	if got := KeyFingerprint(db.StorageDestination{Type: "pbs", Config: config}); got != "aa" {
		t.Errorf("fingerprint = %q", got)
	}
	if got := KeyFingerprint(db.StorageDestination{Type: "local", Config: config}); got != "" {
		t.Errorf("a local Destination has the key %q", got)
	}
}

// No code can reach a PBS Destination as file storage.
func TestPBSIsNotFileStorage(t *testing.T) {
	const config = `{"host":"pbs.example","datastore":"store","token_id":"vault@pbs!unraid","token_secret":"s"}`
	_, err := storage.NewAdapter("pbs", config)
	refused(t, err, destsupport.FileStorage)
	dest := db.StorageDestination{Type: "pbs", Config: config}
	_, err = Open(dest, destsupport.FileStorage)
	refused(t, err, destsupport.FileStorage)

	conn, err := Connect(dest)
	if err != nil {
		t.Fatal(err)
	}
	if _, isFiles := conn.(storage.Adapter); isFiles {
		t.Error("the connection of a PBS Destination is a storage adapter")
	}
	Close(conn)
}

func TestConnectAndCheckConfig(t *testing.T) {
	local := db.StorageDestination{Type: "local", Config: `{"path":"` + t.TempDir() + `"}`}
	conn, err := Connect(local)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.TestConnection(); err != nil {
		t.Error(err)
	}
	Close(conn)
	if out, err := CheckConfig(local, ""); err != nil || out != local.Config {
		t.Error(out, err)
	}
	for _, bad := range []db.StorageDestination{{Type: "pbs", Config: `{}`}, {Type: "local", Config: `{}`}} {
		if conn, err := Connect(bad); err == nil || conn != nil {
			t.Errorf("Connect(%s) = %v, %v", bad.Type, conn, err)
		}
		if _, err := CheckConfig(bad, ""); err == nil {
			t.Errorf("CheckConfig accepted an empty %s config", bad.Type)
		}
	}
	_, err = Connect(db.StorageDestination{Type: "nothing"})
	refusedType(t, err, "nothing", destsupport.FileStorage)
}

func refused(t *testing.T, err error, action destsupport.Action) {
	t.Helper()
	refusedType(t, err, "pbs", action)
}

func refusedType(t *testing.T, err error, typ string, action destsupport.Action) {
	t.Helper()
	got, ok := errors.AsType[*destsupport.UnsupportedError](err)
	if !ok || got.Type != typ || got.Action != action {
		t.Errorf("error = %v, want %s refused for %s", err, typ, action)
	}
}
