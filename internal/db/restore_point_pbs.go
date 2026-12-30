package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"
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
	// Checksum is what identifies the content of the archive, so that nobody can
	// replace it. Empty is not known.
	Checksum string `json:"checksum,omitempty"`
}

// ErrPBSSnapshotTooNew refuses the record of a snapshot that a newer Vault made.
var ErrPBSSnapshotTooNew = errors.New("a newer Vault made this record")

// pbsName is what PBS accepts as a group or archive name.
var pbsName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)

// archiveChecksum is one SHA-256, or two for an archive in two parts.
var archiveChecksum = regexp.MustCompile(`^([0-9a-f]{64}(\+[0-9a-f]{64})?)?$`)

func validPBSName(name string) bool { return len(name) <= 255 && pbsName.MatchString(name) }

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

// SameSnapshot reports whether both name one snapshot of a datastore.
func (s PBSSnapshot) SameSnapshot(other PBSSnapshot) bool {
	return s.Namespace == other.Namespace && s.BackupType == other.BackupType &&
		s.BackupID == other.BackupID && s.BackupTime == other.BackupTime
}

func (s PBSSnapshot) check() error {
	switch {
	case s.Version > PBSSnapshotVersion:
		return fmt.Errorf("%w: it has version %d, and this Vault reads up to version %d: update Vault", ErrPBSSnapshotTooNew, s.Version, PBSSnapshotVersion)
	case s.Version < 1:
		return errors.New("it has no version")
	case s.BackupType != "host":
		return fmt.Errorf("%q is not a backup type that Vault uses", s.BackupType)
	case s.ServerID != "" && !validPBSName(s.ServerID):
		return errors.New("the server ID is not valid")
	case !validPBSName(s.BackupID):
		return errors.New("the group name is not valid")
	case s.BackupTime <= 0:
		return errors.New("the backup time is not valid")
	case s.KeyFingerprint != "" && !keyFingerprint.MatchString(s.KeyFingerprint):
		return errors.New("the key fingerprint is not valid")
	}
	archives, names := map[string]bool{}, map[[2]string]bool{}
	for _, it := range s.Items {
		key := [2]string{it.Type, it.Name}
		if it.Name == "" || it.Type == "" || it.Size < 0 || !validPBSName(it.Archive) || archives[it.Archive] || names[key] || !archiveChecksum.MatchString(it.Checksum) {
			return fmt.Errorf("the entry of item %q is not valid", it.Name)
		}
		archives[it.Archive], names[key] = true, true
	}
	return nil
}

// ContentKnown reports whether a changed snapshot would be noticed: it is
// encrypted and signed, or the record has the checksum of every archive.
func (s PBSSnapshot) ContentKnown() bool {
	return s.KeyFingerprint != "" || !slices.ContainsFunc(s.Items, func(it PBSItem) bool { return it.Checksum == "" })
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
func (d *DB) NewestPBSBackupTime(ctx context.Context, jobID int64, namespace, backupID string) (int64, error) {
	points, err := d.listPBSPoints(ctx, `rp.job_id = ?`, jobID)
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

// SetPBSAvailability records what Vault saw when it looked for the snapshot of a
// Restore Point: why it was not found, or an empty reason and where it was.
func (d *DB) SetPBSAvailability(ctx context.Context, id int64, reason, seenOn string) error {
	_, err := d.ExecContext(ctx, "UPDATE restore_points SET unavailable_reason = ?, pbs_seen_on = ? WHERE id = ?", reason, seenOn, id)
	if err != nil {
		return fmt.Errorf("recording the availability of restore point %d: %w", id, err)
	}
	return nil
}

// ListPBSRestorePointsNaming returns every Restore Point, of any Job and on any
// Destination, whose record names the snapshot of snap.
func (d *DB) ListPBSRestorePointsNaming(ctx context.Context, snap PBSSnapshot) ([]RestorePoint, error) {
	points, err := d.listPBSPoints(ctx, `instr(rp.metadata, ?) > 0`, snap.BackupID)
	return slices.DeleteFunc(points, func(rp RestorePoint) bool {
		other, _, _ := rp.PBSSnapshot()
		return !other.SameSnapshot(snap)
	}), err
}

// ListPBSRestorePoints returns the Restore Points of every Job whose record names
// a PBS snapshot, on any Destination.
func (d *DB) ListPBSRestorePoints(ctx context.Context) ([]RestorePoint, error) {
	return d.listPBSPoints(ctx, `instr(rp.metadata, '"pbs"') > 0`)
}

// listPBSPoints returns the Restore Points that where selects and whose record
// names a PBS snapshot, with only that part of their metadata and without the
// items. Such a point has no storage path.
func (d *DB) listPBSPoints(ctx context.Context, where string, args ...any) ([]RestorePoint, error) {
	return queryPBSPoints(ctx, d, where, args...)
}

// pbsFacts is the part of the metadata that says where a snapshot is and whether
// it was imported. The rest can be a megabyte.
const pbsFacts = `CASE WHEN json_valid(rp.metadata) AND json_type(rp.metadata, '$.pbs') IS NOT NULL
	THEN json_object('pbs', json_remove(rp.metadata->'$.pbs', '$.items'), 'imported', rp.metadata->'$.imported', 'import_created_job', rp.metadata->'$.import_created_job')
	ELSE '' END`

func queryPBSPoints(ctx context.Context, q jobSQL, where string, args ...any) ([]RestorePoint, error) {
	points, err := queryPointsWithoutPath(ctx, q, where, args...)
	return slices.DeleteFunc(points, func(rp RestorePoint) bool {
		_, found, err := rp.PBSSnapshot()
		return !found || err != nil
	}), err
}

// queryPointsWithoutPath is queryPBSPoints, with the points whose record of the
// snapshot is missing or cannot be read.
func queryPointsWithoutPath(ctx context.Context, q jobSQL, where string, args ...any) ([]RestorePoint, error) {
	rows, err := q.QueryContext(ctx, selectRestorePointID+pbsFacts+selectRestorePointRest+` WHERE rp.storage_path = '' AND `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("listing the restore points on Proxmox Backup Server: %w", err)
	}
	defer rows.Close()
	var points []RestorePoint
	for rows.Next() {
		rp, err := scanRestorePoint(rows)
		if err != nil {
			return nil, fmt.Errorf("listing the restore points on Proxmox Backup Server: %w", err)
		}
		points = append(points, rp)
	}
	return points, rows.Err()
}

// ImportedFromPBS reports whether the Restore Point was imported from a PBS
// Destination. Its snapshot can belong to another Vault server that still runs,
// so retention never deletes it. The answer is right for the points of
// ListRestorePointsForRetention too.
func (rp RestorePoint) ImportedFromPBS() bool {
	if rp.StoragePath != "" { // the usual case, without reading the metadata
		return false
	}
	_, found, _ := rp.PBSSnapshot()
	imported, _ := rp.Imported()
	return found && imported
}

// ErrPBSPointExists refuses a second Restore Point for one snapshot.
var ErrPBSPointExists = errors.New("the snapshot has a restore point already")

// ImportedPBSBackup is one imported backup, and the Job it belongs to.
type ImportedPBSBackup struct {
	Job   Job       // created when it has no ID
	Items []JobItem // added to the Job
	Run   JobRun
	Point RestorePoint
	At    time.Time // of the backup
	// SeenOn is where the snapshot was found.
	SeenOn string
	// SameStore are the Destinations on that datastore. The caller knows their
	// Restore Points up to the ID KnownUpTo.
	SameStore  []int64
	KnownUpTo  int64
	Coordinate PBSSnapshot
}

// CreateImportedPBSPoint records an imported backup completely, or nothing of it.
// It returns the IDs of the Job and the Restore Point.
func (d *DB) CreateImportedPBSPoint(ctx context.Context, in ImportedPBSBackup) (jobID, id int64, err error) {
	fail := func(err error) (int64, int64, error) {
		return 0, 0, fmt.Errorf("recording an imported backup: %w", err)
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fail(err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after a successful Commit is a no-op
	// A Backup Run can have recorded its snapshot since the caller looked.
	there, err := pbsPointsOf(ctx, tx, in.Coordinate, in.SameStore, in.KnownUpTo)
	if err != nil {
		return fail(err)
	}
	if len(there) > 0 {
		return fail(ErrPBSPointExists)
	}
	jobID = in.Job.ID
	if jobID == 0 {
		if jobID, err = insertJob(ctx, tx, in.Job); err != nil {
			return fail(err)
		}
		if err := markJobUnsaved(ctx, tx, jobID); err != nil {
			return fail(err)
		}
	}
	for _, item := range in.Items {
		item.JobID = jobID
		if _, err := insertJobItem(ctx, tx, item); err != nil {
			return fail(fmt.Errorf("item %q: %w", item.ItemName, err))
		}
	}
	in.Run.JobID, in.Point.JobID = jobID, jobID
	if in.Point.JobRunID, err = insertImportedJobRun(ctx, tx, in.Run, in.At); err != nil {
		return fail(err)
	}
	if id, err = insertRestorePoint(ctx, tx, in.Point); err != nil {
		return fail(err)
	}
	if _, err = tx.ExecContext(ctx, "UPDATE restore_points SET created_at = ?, pbs_seen_on = ? WHERE id = ?", in.At.UTC().Format(time.DateTime), in.SeenOn, id); err != nil {
		return fail(err)
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	return jobID, id, nil
}

// pbsPointsOf returns the Restore Points of one snapshot on some Destinations,
// with an ID above after.
func pbsPointsOf(ctx context.Context, q jobSQL, snap PBSSnapshot, destIDs []int64, after int64) ([]RestorePoint, error) {
	points, err := queryPBSPoints(ctx, q, `rp.id > ? AND instr(rp.metadata, ?) > 0`, after, snap.BackupID)
	return slices.DeleteFunc(points, func(rp RestorePoint) bool {
		other, _, _ := rp.PBSSnapshot()
		return !other.SameSnapshot(snap) || !slices.Contains(destIDs, rp.StorageDestID)
	}), err
}

// CreatePBSRestorePoint records the snapshot that a Backup Run made. An import
// can have recorded it already, between the commit of the snapshot and this call.
// The point of the run then takes its place, because retention would never delete
// an imported one.
func (d *DB) CreatePBSRestorePoint(ctx context.Context, rp RestorePoint) (id int64, err error) {
	fail := func(err error) (int64, error) { return 0, fmt.Errorf("recording the snapshot: %w", err) }
	snap, _, err := rp.PBSSnapshot()
	if err != nil {
		return fail(err)
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fail(err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after a successful Commit is a no-op
	imported, err := pbsPointsOf(ctx, tx, snap, []int64{rp.StorageDestID}, 0)
	if err != nil {
		return fail(err)
	}
	for _, old := range imported {
		if !old.ImportedFromPBS() {
			continue
		}
		// The run of an imported point has no other one.
		if _, err := tx.ExecContext(ctx, "DELETE FROM job_runs WHERE id = ? AND status = ?", old.JobRunID, JobRunStatusImported); err != nil {
			return fail(err)
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM restore_points WHERE id = ?", old.ID); err != nil {
			return fail(err)
		}
	}
	if id, err = insertRestorePoint(ctx, tx, rp); err != nil {
		return fail(err)
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	return id, nil
}

// ImportedPBSItems returns the type and name of each item that imports from PBS
// brought to a Job. createdJob is true when an import made the Job.
func (d *DB) ImportedPBSItems(ctx context.Context, jobID int64) (items [][2]string, createdJob bool, err error) {
	fail := func(err error) ([][2]string, bool, error) {
		return nil, false, fmt.Errorf("listing the imported items of job %d: %w", jobID, err)
	}
	rows, err := d.QueryContext(ctx, `SELECT DISTINCT COALESCE(rp.metadata->>'$.import_created_job', 0),
			COALESCE(item.value->>'$.type', ''), COALESCE(item.value->>'$.name', '')
		FROM (SELECT CASE WHEN json_valid(metadata) THEN metadata ELSE '{}' END AS metadata
			FROM restore_points WHERE job_id = ? AND storage_path = '') rp,
			json_each(rp.metadata, '$.manifest_items') item
		WHERE rp.metadata->>'$.imported' = 1`, jobID)
	if err != nil {
		return fail(err)
	}
	defer rows.Close()
	for rows.Next() {
		var created bool
		var item [2]string
		if err := rows.Scan(&created, &item[0], &item[1]); err != nil {
			return fail(err)
		}
		createdJob = createdJob || created
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return fail(err)
	}
	return items, createdJob, nil
}

// ReattachPBSJob gives a Job whose Destination was deleted to destID, with its
// Restore Points that were last seen on location, where destID is too.
func (d *DB) ReattachPBSJob(ctx context.Context, jobID, destID int64, location string) error {
	fail := func(err error) error { return fmt.Errorf("attaching job %d to destination %d: %w", jobID, destID, err) }
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fail(err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after a successful Commit is a no-op
	if _, err := tx.ExecContext(ctx, "UPDATE jobs SET storage_dest_id = ? WHERE id = ? AND storage_dest_id IS NULL", destID, jobID); err != nil {
		return fail(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE restore_points SET storage_dest_id = ?
		WHERE job_id = ? AND storage_path = '' AND pbs_seen_on = ? AND storage_dest_id NOT IN (SELECT id FROM storage_destinations)`, destID, jobID, location); err != nil {
		return fail(err)
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	return nil
}

// ListJobsWithRestorePointsOn returns the Jobs that have Restore Points on a
// Destination, in ascending order.
func (d *DB) ListJobsWithRestorePointsOn(ctx context.Context, destID int64) ([]int64, error) {
	rows, err := d.QueryContext(ctx, `SELECT DISTINCT rp.job_id FROM restore_points rp
		LEFT JOIN jobs j ON j.id = rp.job_id
		WHERE COALESCE(NULLIF(rp.storage_dest_id, 0), j.storage_dest_id, 0) = ? ORDER BY rp.job_id`, destID)
	if err != nil {
		return nil, fmt.Errorf("listing the jobs with restore points on destination %d: %w", destID, err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("listing the jobs with restore points on destination %d: %w", destID, err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
