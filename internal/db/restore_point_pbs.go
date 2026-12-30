package db

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
)

// pbsKey is where the metadata of a Restore Point and vault-manifest.json.blob
// name the snapshot. docs/pbs-snapshot-format.md describes it.
const pbsKey = "pbs"

// PBSSnapshotVersion is the newest version of PBSSnapshot that this Vault can
// read. Raise it only when an earlier Vault would restore a point wrongly.
const PBSSnapshotVersion = 1

// PBSSnapshot names the Proxmox Backup Server snapshot of a Restore Point, and
// the archive of each item in it.
type PBSSnapshot struct {
	Version int `json:"version"`
	// ServerID is the first part of the group name, and ServerName the hostname
	// of the Vault server at the time of the backup. Both are for the operator.
	ServerID   string `json:"server_id"`
	ServerName string `json:"server_name"`

	Namespace  string `json:"namespace"` // empty is the root namespace
	BackupType string `json:"backup_type"`
	BackupID   string `json:"backup_id"`
	BackupTime int64  `json:"backup_time"` // Unix seconds

	// KeyFingerprint names the PBS keyfile that encrypted the snapshot. It is
	// empty for a snapshot without encryption.
	KeyFingerprint string `json:"key_fingerprint,omitempty"`

	Items []PBSItem `json:"items"`
}

// PBSItem is one item of a snapshot. A name is unique only within its type.
type PBSItem struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Archive string `json:"archive"` // without the .mpxar.didx and .ppxar.didx suffixes
	Size    int64  `json:"size"`    // before deduplication and compression
}

// pbsName is what PBS accepts as a group or archive name.
var pbsName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)

// keyFingerprint is the form in which PBS shows the fingerprint of a keyfile.
var keyFingerprint = regexp.MustCompile(`^[0-9a-f]{2}(:[0-9a-f]{2}){31}$`)

// PBSSnapshot returns the snapshot that holds the Restore Point. found is false
// for a point that is not on a PBS Destination. The metadata can come from
// another server, so a record that is not complete is an error, never a point
// without a snapshot.
func (rp RestorePoint) PBSSnapshot() (snap PBSSnapshot, found bool, err error) {
	var meta map[string]json.RawMessage
	if rp.Metadata == "" || json.Unmarshal([]byte(rp.Metadata), &meta) != nil {
		return snap, false, nil
	}
	raw, found := meta[pbsKey]
	if !found {
		return snap, false, nil
	}
	if err := json.Unmarshal(raw, &snap); err != nil {
		return PBSSnapshot{}, true, fmt.Errorf("the record of the Proxmox Backup Server snapshot cannot be read: %w", err)
	}
	if err := snap.check(); err != nil {
		return PBSSnapshot{}, true, fmt.Errorf("the record of the Proxmox Backup Server snapshot is not valid: %w", err)
	}
	return snap, true, nil
}

func (s PBSSnapshot) check() error {
	switch {
	case s.Version > PBSSnapshotVersion:
		return fmt.Errorf("it has version %d, and this Vault reads up to version %d: update Vault", s.Version, PBSSnapshotVersion)
	case s.Version < 1:
		return errors.New("it has no version")
	case s.BackupType != "host":
		return fmt.Errorf("%q is not a backup type that Vault uses", s.BackupType)
	case !pbsName.MatchString(s.BackupID):
		return errors.New("the group name is not valid")
	case s.BackupTime <= 0:
		return errors.New("the backup time is not valid")
	case s.KeyFingerprint != "" && !keyFingerprint.MatchString(s.KeyFingerprint):
		return errors.New("the key fingerprint is not valid")
	}
	archives := map[string]bool{}
	for _, it := range s.Items {
		if it.Name == "" || it.Type == "" || it.Size < 0 || !pbsName.MatchString(it.Archive) || archives[it.Archive] {
			return fmt.Errorf("the entry of item %q is not valid", it.Name)
		}
		archives[it.Archive] = true
	}
	return nil
}

// Item finds an item. An empty itemType matches every type, but only when one
// item has the name.
func (s PBSSnapshot) Item(name, itemType string) (PBSItem, bool) {
	matches := slices.DeleteFunc(slices.Clone(s.Items), func(it PBSItem) bool {
		return it.Name != name || itemType != "" && it.Type != itemType
	})
	if len(matches) != 1 {
		return PBSItem{}, false
	}
	return matches[0], true
}

// NewestPBSBackupTime returns the time of the newest snapshot of a group that
// this database has a Restore Point for, or 0.
func (d *DB) NewestPBSBackupTime(jobID int64, namespace, backupID string) (int64, error) {
	points, err := d.ListRestorePoints(jobID)
	if err != nil {
		return 0, err
	}
	var newest int64
	for _, rp := range points {
		if snap, found, err := rp.PBSSnapshot(); found && err == nil && snap.Namespace == namespace && snap.BackupID == backupID {
			newest = max(newest, snap.BackupTime)
		}
	}
	return newest, nil
}
