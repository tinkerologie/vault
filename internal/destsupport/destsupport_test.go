package destsupport_test

import (
	"errors"
	"testing"

	"github.com/tinkerologie/vault/internal/destsupport"
)

var fileTypes = []string{"local", "sftp", "smb", "nfs", "webdav", "s3", "gdrive"}

// onlyDeduplicated, onlyClassic and onlyLocal are the features that not every
// Destination has. All others work on all types that store files.
var (
	onlyDeduplicated = []destsupport.Action{destsupport.Deduplication, destsupport.Streaming, destsupport.Mount}
	onlyClassic      = []destsupport.Action{destsupport.OrphanCleanup}
	onlyLocal        = []destsupport.Action{destsupport.StageBeside}
)

func TestFileDestinationsKeepWhatTheySupported(t *testing.T) {
	want := func(typ string, dedup bool, a destsupport.Action) bool {
		for _, x := range onlyDeduplicated {
			if a == x {
				return dedup
			}
		}
		for _, x := range onlyClassic {
			if a == x {
				return !dedup
			}
		}
		if a == destsupport.KeyfileEncryption {
			return false // only a server with its own encryption
		}
		for _, x := range onlyLocal {
			if a == x {
				return typ == "local"
			}
		}
		return true
	}
	for _, typ := range fileTypes {
		for _, dedup := range []bool{false, true} {
			for a, got := range destsupport.All(typ, dedup) {
				if got != want(typ, dedup, a) {
					t.Errorf("%s (dedup %v) %s = %v", typ, dedup, a, got)
				}
			}
		}
	}
}

func TestUnknownTypeSupportsNothing(t *testing.T) {
	all := destsupport.All("nothing", false)
	if len(all) < 20 {
		t.Fatalf("All lists %d actions", len(all))
	}
	for a := range all {
		err := destsupport.Check("nothing", false, a)
		var refused *destsupport.UnsupportedError
		if !errors.As(err, &refused) || refused.Type != "nothing" || refused.Action != a {
			t.Errorf("Check(%s) = %v", a, err)
		}
	}
	if destsupport.Check("local", false, "typo") == nil {
		t.Error("an action the table does not know must be refused")
	}
}

// The tickets of #1093 switch the actions on, one line here and in the table each.
func TestPBSSupports(t *testing.T) {
	if !destsupport.Known("pbs") {
		t.Fatal("pbs is not in the table")
	}
	supported := map[destsupport.Action]bool{
		destsupport.Primary:           true,
		destsupport.Secondary:         true,
		destsupport.BackupFolders:     true,
		destsupport.BackupPlugins:     true,
		destsupport.BackupFlash:       true,
		destsupport.BackupContainers:  true,
		destsupport.Restore:           true,
		destsupport.Browse:            true,
		destsupport.Import:            true,
		destsupport.KeyfileEncryption: true,
		destsupport.DeleteBackups:     true,
	}
	for _, dedup := range []bool{false, true} {
		for a, got := range destsupport.All("pbs", dedup) {
			if want := supported[a] && !dedup; got != want {
				t.Errorf("pbs (dedup %v) supports %s = %v", dedup, a, got)
			}
		}
	}
}

func TestRefusalNamesTypeAndAction(t *testing.T) {
	for _, tc := range []struct {
		typ    string
		dedup  bool
		action destsupport.Action
		want   string
	}{
		{"nothing", false, destsupport.RestoreDrills, `"nothing" Destinations do not support Restore Drills`},
		{"sftp", false, destsupport.Mount, "SFTP Destinations support mounting a Restore Point only with deduplication"},
		{"s3", false, destsupport.Deduplication, "This S3 Destination does not use deduplication"},
		{"pbs", false, destsupport.Deduplication, "Proxmox Backup Server Destinations do not support deduplication"},
		{"nothing", false, "typo", `"nothing" Destinations do not support typo`},
		{"s3", true, destsupport.OrphanCleanup, "Deduplicated S3 Destinations do not support orphan cleanup"},
	} {
		if err := destsupport.Check(tc.typ, tc.dedup, tc.action); err == nil || err.Error() != tc.want {
			t.Errorf("got %v, want %s", err, tc.want)
		}
	}
}

func TestBackupAction(t *testing.T) {
	for _, tc := range []struct {
		itemType string
		flash    bool
		want     destsupport.Action
		known    bool
	}{
		{"container", false, destsupport.BackupContainers, true},
		{"vm", false, destsupport.BackupVMs, true},
		{"zfs", false, destsupport.BackupZFS, true},
		{"plugin", false, destsupport.BackupPlugins, true},
		{"folder", false, destsupport.BackupFolders, true},
		{"folder", true, destsupport.BackupFlash, true},
		{"other", false, "", false},
	} {
		if got, known := destsupport.BackupAction(tc.itemType, tc.flash); got != tc.want || known != tc.known {
			t.Errorf("BackupAction(%s, %v) = %q, %v", tc.itemType, tc.flash, got, known)
		}
	}
}
