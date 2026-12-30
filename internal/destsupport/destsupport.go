// Package destsupport says what each Destination type supports. Every other
// part of Vault asks this package instead of testing a Destination's type or
// deduplication flag, so that a new type is refused everywhere until its entry
// in table allows an action (ADR 0023).
//
// It imports nothing from Vault, so any package can use it. Callers that have a
// db.StorageDestination use its Check, Supports and Support methods.
package destsupport

import "fmt"

// Action is something that a Destination may support. Its value is the key in
// the "supports" object of the API.
type Action string

const (
	// Backup Item types a Job may store on the Destination.
	BackupContainers Action = "backup_container"
	BackupVMs        Action = "backup_vm"
	BackupFolders    Action = "backup_folder"
	BackupPlugins    Action = "backup_plugin"
	BackupFlash      Action = "backup_flash"
	BackupZFS        Action = "backup_zfs"

	// How a Job may use the Destination.
	Primary            Action = "primary"
	Secondary          Action = "secondary"
	IncrementalBackups Action = "incremental" // Backup Chains; without it each backup is full
	Streaming          Action = "streaming"   // capture straight into the Destination, without staging
	// Encryption is a Job encrypted with the Backup Passphrase. KeyfileEncryption
	// is a Destination that encrypts everything it gets with a keyfile of its
	// own. An encrypted Job needs one of the two, and in the second case the
	// keyfile must be there: deststore.CheckTarget decides.
	Encryption        Action = "encryption"
	KeyfileEncryption Action = "keyfile_encryption"

	// What an operator can do with its Restore Points.
	Restore       Action = "restore"
	Browse        Action = "browse"
	Verification  Action = "verification"
	RestoreDrills Action = "restore_drills"
	Mount         Action = "mount"
	Import        Action = "import"

	// Deletion. DeleteBackups covers retention and deleting a Restore Point or
	// a Job with its files. DeleteAllFiles is "Delete backup files" when the
	// Destination itself is deleted.
	DeleteBackups  Action = "delete_backups"
	DeleteAllFiles Action = "delete_all_files"
	OrphanCleanup  Action = "orphan_cleanup"

	// Other uses.
	DatabaseBackup Action = "database_backup"
	Replication    Action = "replication" // holds what a Replication Source delivers
	Recover        Action = "recover"     // the vault recover command
	Deduplication  Action = "deduplication"
	StageBeside    Action = "stage_beside" // staging folder beside the Destination
	// FileStorage is reading and writing files by path. storage.NewAdapter
	// refuses a type without it, whatever else the type supports.
	FileStorage Action = "file_storage"
)

// names completes "... Destinations do not support ...". It lists every Action.
var names = map[Action]string{
	BackupContainers:   "container backups",
	BackupVMs:          "VM backups",
	BackupFolders:      "folder backups",
	BackupPlugins:      "plugin backups",
	BackupFlash:        "Flash Drive Backups",
	BackupZFS:          "ZFS dataset backups",
	Primary:            "being the Primary Destination of a Job",
	Secondary:          "being a Secondary Destination of a Job",
	IncrementalBackups: "incremental and differential backups",
	Streaming:          "streaming a backup without staging",
	Encryption:         "Jobs encrypted with the Backup Passphrase",
	KeyfileEncryption:  "encryption with a keyfile of the Destination",
	Restore:            "restoring backups",
	Browse:             "browsing backup contents",
	Verification:       "Verification by Vault",
	RestoreDrills:      "Restore Drills",
	Mount:              "mounting a Restore Point",
	Import:             "importing backups",
	DeleteBackups:      "deleting backups",
	DeleteAllFiles:     "deleting backup files together with the Destination",
	OrphanCleanup:      "orphan cleanup",
	DatabaseBackup:     "Database Backups",
	Replication:        "holding the backups of a Replication Source",
	Recover:            "vault recover",
	Deduplication:      "deduplication",
	StageBeside:        "a staging folder beside the Destination",
	FileStorage:        "storing files by path",
}

// entry is one Destination type.
type entry struct {
	name string // shown to the operator
	// classic and deduplicated say what the type supports without and with
	// dedup_enabled. A type without deduplication leaves deduplicated out.
	classic      set
	deduplicated set
}

// table is the one place that says what a type supports. An action that is not
// listed is refused. For a type that supports only some actions, list them; a
// later feature is switched on by adding its line:
//
//	"example": {
//		name: "Example",
//		classic: set{
//			Primary:       true,
//			BackupFolders: true,
//			Restore:       true,
//		},
//	},
var table = map[string]entry{
	"local": {
		name:         "Local",
		classic:      allExcept(Deduplication, Streaming, Mount, KeyfileEncryption),
		deduplicated: allExcept(OrphanCleanup, KeyfileEncryption),
	},
	"sftp":   remoteFiles("SFTP"),
	"smb":    remoteFiles("SMB"),
	"nfs":    remoteFiles("NFS"),
	"webdav": remoteFiles("WebDAV"),
	"s3":     remoteFiles("S3"),
	"gdrive": remoteFiles("Google Drive"),
	// Proxmox Backup Server keeps snapshots, not files (ADR 0023).
	"pbs": {
		name: "Proxmox Backup Server",
		// Not in the first version (ADR 0023): VMs, ZFS datasets, Verification,
		// Restore Drills, mounts and Database Backups. The rest does not apply to
		// snapshots.
		classic: set{
			Primary:          true,
			Secondary:        true,
			BackupFolders:    true,
			BackupContainers: true,
			BackupPlugins:    true,
			BackupFlash:      true,
			Restore:          true,
			Browse:           true,
			Import:           true,
			// Whether Vault also applies Retention Policies is a setting of the
			// Destination: see deststore.AppliesRetention.
			DeleteBackups:     true,
			KeyfileEncryption: true,
		},
	},
}

// remoteFiles is a type that stores files by path on another machine.
func remoteFiles(name string) entry {
	return entry{
		name:         name,
		classic:      allExcept(Deduplication, Streaming, Mount, StageBeside, KeyfileEncryption),
		deduplicated: allExcept(OrphanCleanup, StageBeside, KeyfileEncryption),
	}
}

type set map[Action]bool

func allExcept(actions ...Action) set {
	s := make(set, len(names))
	for a := range names {
		s[a] = true
	}
	for _, a := range actions {
		delete(s, a)
	}
	return s
}

// UnsupportedError refuses an action that the Destination type does not
// support. Its message is safe to show to the caller.
type UnsupportedError struct {
	Type         string
	Deduplicated bool
	Action       Action
}

func (e *UnsupportedError) Error() string {
	name, action := TypeName(e.Type), names[e.Action]
	if action == "" {
		action = string(e.Action)
	}
	switch {
	case e.Action == Deduplication && Supports(e.Type, true, Deduplication):
		return fmt.Sprintf("This %s Destination does not use deduplication", name)
	case e.Deduplicated:
		return fmt.Sprintf("Deduplicated %s Destinations do not support %s", name, action)
	case Supports(e.Type, true, e.Action):
		return fmt.Sprintf("%s Destinations support %s only with deduplication", name, action)
	default:
		return fmt.Sprintf("%s Destinations do not support %s", name, action)
	}
}

// Check returns an *UnsupportedError when a Destination of this type does not
// support action. A type that is not in the table supports nothing.
func Check(destType string, deduplicated bool, action Action) error {
	if Supports(destType, deduplicated, action) {
		return nil
	}
	return &UnsupportedError{Type: destType, Deduplicated: deduplicated, Action: action}
}

// Supports reports whether Check would return nil.
func Supports(destType string, deduplicated bool, action Action) bool {
	if deduplicated {
		return table[destType].deduplicated[action]
	}
	return table[destType].classic[action]
}

// All returns the answer for every Action, as the API reports it.
func All(destType string, deduplicated bool) map[Action]bool {
	all := make(map[Action]bool, len(names))
	for a := range names {
		all[a] = Supports(destType, deduplicated, a)
	}
	return all
}

// Known reports whether the table has an entry for the type.
func Known(destType string) bool {
	_, ok := table[destType]
	return ok
}

// TypeName is the name of the type for messages.
func TypeName(destType string) string {
	if e, ok := table[destType]; ok {
		return e.name
	}
	return fmt.Sprintf("%q", destType)
}

// BackupAction returns the Action for storing a Backup Item. A Flash Drive item
// is a folder item. known is false for an item type that Vault does not have.
func BackupAction(itemType string, flash bool) (action Action, known bool) {
	switch itemType {
	case "container":
		return BackupContainers, true
	case "vm":
		return BackupVMs, true
	case "folder":
		if flash {
			return BackupFlash, true
		}
		return BackupFolders, true
	case "plugin":
		return BackupPlugins, true
	case "zfs":
		return BackupZFS, true
	}
	return "", false
}
