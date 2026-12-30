package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/maintlock"
	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/pbsdest"
	"github.com/tinkerologie/vault/internal/safepath"
)

// Import from a PBS Destination (#1129). A new Vault finds the snapshots that
// earlier servers made, and records them as Restore Points.
//
// Everything in a snapshot is untrusted, because another server wrote it. The
// place of a snapshot comes from the listing of PBS, never from the manifest or
// from the client that asks for the import. An item counts only when its archive
// is in the snapshot.

const (
	// pbsReads is how many manifests are read, and held in memory, at a time.
	pbsReads = 16
	// maxPBSScan is how many snapshots one scan reads, the newest first.
	maxPBSScan = 5000
	// The limits of one manifest. Vault stays far below them.
	maxPBSManifest      = 8 << 20
	maxPBSManifestItems = 5000
	maxPBSName          = 1024
	// maxPBSScanItems is how many items of a backup a scan names.
	maxPBSScanItems = 20
)

// pbsImportTime bounds a scan and an import, below
// handlers.StorageImportWriteTimeout. What is not reached is reported, and the
// next request goes on from there. A variable for the tests.
var pbsImportTime = 90 * time.Second

// ErrImportRunning refuses a second import from Proxmox Backup Server.
var ErrImportRunning = errors.New("another import from Proxmox Backup Server is running. Try again when it is finished")

// ImportSourceError says why Proxmox Backup Server could not be asked for its
// backups. Its text is safe to show.
type ImportSourceError struct{ text string }

func (e *ImportSourceError) Error() string { return e.text }

const (
	pbsChanged  = "The manifest of this backup does not match its snapshot, or is not valid. It was changed or is damaged, so Vault does not import it."
	pbsNoRights = "Proxmox Backup Server lists this backup, but does not let this login read it. Give the login the role DatastoreReader on the datastore or namespace. For an API token, its user needs the role too."
	// pbsHidden explains an empty listing, which PBS also gives without an error
	// to a login that may not see what is there.
	pbsHidden = "Proxmox Backup Server hides the backups of another login without an error. If the earlier server used another login, give the login of this Destination the role DatastoreReader on the datastore or namespace (for an API token, its user needs the role too), or change the owner of the Backup Groups to this login (Datastore, Content, Change Owner). Then scan again. Also check the datastore and the namespace of the Destination."
)

// pbsBackup is one snapshot as an import sees it.
type pbsBackup struct {
	info pbs.SnapshotInfo
	// Exactly one of these says how the reading ended: refused, gone, unread, or
	// record for a backup that can be imported.
	refused *ImportOutcome
	gone    bool // the snapshot was deleted meanwhile
	unread  bool // the time ran out
	record  *db.PBSSnapshot

	manifest map[string]any // reduced to the items in record
	jobName  string
	jobID    int64 // on the server that made it
	missing  int   // items that the manifest names and the snapshot does not hold
}

func hasPBSManifest(s pbs.SnapshotInfo) bool {
	return s.Ref.Type == "host" && s.Finished() && slices.ContainsFunc(s.Files, func(f pbs.File) bool { return f.Name == pbsManifestBlob+".blob" })
}

// openPBSImport opens the Destination. A config that cannot be used, such as one
// whose secrets are sealed with another vault.key, is told to the operator.
func openPBSImport(dest db.StorageDestination) (*pbsdest.Destination, error) {
	if err := dest.Check(destsupport.Import); err != nil {
		return nil, err
	}
	server, err := pbsdest.Open(dest.Config)
	if err != nil {
		return nil, &ImportSourceError{redactStorageError(err.Error())}
	}
	return server, nil
}

// listPBSBackups lists the snapshots in the namespace of the Destination that
// have a Vault manifest, and counts the others.
func listPBSBackups(ctx context.Context, server *pbsdest.Destination) (backups []pbs.SnapshotInfo, others int, err error) {
	list, err := server.Client.ListSnapshots(ctx, pbs.Group{Namespace: server.Namespace})
	if err != nil {
		text := redactStorageError(server.Explain(err).Error())
		log.Printf("runner: listing the backups on Proxmox Backup Server: %s", text)
		return nil, 0, &ImportSourceError{text}
	}
	for _, s := range list {
		if hasPBSManifest(s) {
			backups = append(backups, s)
		} else {
			others++
		}
	}
	return backups, others, nil
}

// readPBSBackups reads the manifests of at most pbsReads snapshots.
func readPBSBackups(ctx context.Context, server *pbsdest.Destination, dest db.StorageDestination, infos []pbs.SnapshotInfo) []pbsBackup {
	backups := make([]pbsBackup, len(infos))
	var wg sync.WaitGroup
	for i, info := range infos {
		wg.Go(func() {
			b := &backups[i]
			b.info = info
			err := func() (err error) {
				// A panic here would end the daemon, and the content is untrusted.
				defer func() {
					if rec := recover(); rec != nil {
						log.Printf("runner: PANIC while reading the manifest of %s (recovered): %v", info.Ref, rec)
						err = fmt.Errorf("%w: reading it crashed", errManifestInvalid)
					}
				}()
				return b.read(ctx, server, dest)
			}()
			if err == nil {
				return
			}
			b.record, b.manifest = nil, nil
			switch {
			case ctx.Err() != nil:
				b.unread = true
				return
			case errors.Is(err, pbs.ErrSnapshotMissing), errors.Is(err, fs.ErrNotExist):
				b.gone = true
				return
			}
			b.refused = b.refusal(server, err)
			log.Printf("runner: import: %s is left out: %s", info.Ref, redactStorageError(err.Error()))
		})
	}
	wg.Wait()
	return backups
}

// refusal explains why a snapshot cannot be imported.
func (b *pbsBackup) refusal(server *pbsdest.Destination, err error) *ImportOutcome {
	name := b.jobName
	if name == "" { // the notes are only a hint, and need no key
		name = b.info.Ref.ID
		if notes := oneLine(b.info.Notes); notes != "" && len(notes) <= maxPBSName {
			name = notes
		}
	}
	o := &ImportOutcome{StoragePath: b.info.Ref.Name(), JobName: name}
	_, needsKey := errors.AsType[*pbs.KeyError](err)
	switch {
	case needsKey, errors.Is(err, pbs.ErrKeyfile), errors.Is(err, pbs.ErrKeyPassphrase):
		o.fail(ImportReasonLocked, server.Explain(err).Error())
	case errors.Is(err, errManifestUnsupported):
		o.failUnsupported()
	case errors.Is(err, pbs.ErrTampered), errors.Is(err, pbs.ErrDamaged), errors.Is(err, errManifestInvalid):
		o.fail(ImportReasonChanged, pbsChanged)
	case errors.Is(err, pbs.ErrOwner), errors.Is(err, pbs.ErrPermission):
		o.fail(ImportReasonStorageUnreadable, pbsNoRights)
	default:
		o.failManifest(errManifestUnreadable, false)
	}
	return o
}

// read fills b from the snapshot, or returns why it cannot be imported.
func (b *pbsBackup) read(ctx context.Context, server *pbsdest.Destination, dest db.StorageDestination) error {
	invalid := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{errManifestInvalid}, args...)...)
	}
	for _, f := range b.info.Files {
		if f.Name == pbsManifestBlob+".blob" && f.Size > maxPBSManifest {
			return invalid("it has %d bytes", f.Size)
		}
	}
	snapshot, err := server.Client.Look(ctx, b.info.Ref)
	if err != nil {
		return err
	}
	defer snapshot.Close()
	raw, err := snapshot.ReadBlob(ctx, pbsManifestBlob)
	if err != nil {
		return err
	}
	if len(raw) > maxPBSManifest {
		return invalid("it has %d bytes", len(raw))
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return invalid("%w", err)
	}
	if name, _ := m["job_name"].(string); goodPBSName(name) {
		b.jobName = name
	}
	if v, tooNew := db.ManifestVersionTooNew(m); tooNew {
		return fmt.Errorf("%w: manifest version %d", errManifestUnsupported, v)
	}
	record, found, err := db.RestorePoint{Metadata: string(raw)}.PBSSnapshot()
	switch {
	case errors.Is(err, db.ErrPBSSnapshotTooNew):
		return fmt.Errorf("%w: %w", errManifestUnsupported, err)
	case err != nil:
		return invalid("%w", err)
	case !found:
		return invalid("it names no snapshot")
	case b.jobName == "":
		return invalid("the Job name is not valid")
	case len(record.Items) > maxPBSManifestItems:
		return invalid("it has %d items", len(record.Items))
	case record.ServerName != "" && !goodPBSName(record.ServerName):
		return invalid("the server name is not valid")
	}
	if err := manifestUnsupportedImageFormat(m); err != nil {
		return fmt.Errorf("%w: %w", errManifestUnsupported, err)
	}

	// The listing says where the snapshot is. A manifest that names another one
	// was copied from there. Only the namespace can differ, after a sync job.
	ref := b.info.Ref
	jobID, _ := m["job_id"].(float64)
	if jobID < 1 || jobID > math.MaxInt32 || jobID != math.Trunc(jobID) {
		return invalid("the Job ID is not valid")
	}
	b.jobID = int64(jobID)
	if record.BackupID != ref.ID || record.BackupTime != ref.Time || ref.ID != fmt.Sprintf("%s-job-%d", record.ServerID, b.jobID) {
		return invalid("it is the manifest of another snapshot (%s, Job %d of %s)", pbsRef(record), b.jobID, record.ServerID)
	}
	record.Namespace, record.BackupType = ref.Namespace, ref.Type

	// The key that the snapshot really has. A restore compares it.
	fingerprint := snapshot.KeyFingerprint()
	if fingerprint != record.KeyFingerprint || fingerprint == "" && slices.ContainsFunc(b.info.Files, func(f pbs.File) bool { return f.CryptMode == "encrypt" }) {
		return invalid("the snapshot is not encrypted as it says")
	}

	unsupported, named := false, len(record.Items)
	record.Items = slices.DeleteFunc(record.Items, func(it db.PBSItem) bool {
		action, known := destsupport.BackupAction(it.Type, false)
		if !known || !dest.Supports(action) {
			unsupported = true
			return true
		}
		_, err := snapshot.ArchiveFiles(it.Archive)
		return err != nil
	})
	b.missing = named - len(record.Items)
	for _, it := range record.Items {
		if err := checkPBSItemName(it); err != nil {
			return invalid("the name of an item: %w", err)
		}
	}
	switch {
	case len(record.Items) == 0 && unsupported:
		return fmt.Errorf("%w: it has only item types that this Vault cannot restore from Proxmox Backup Server", errManifestUnsupported)
	case len(record.Items) == 0:
		return invalid("the snapshot holds none of its items")
	}
	b.record, b.manifest = &record, reducedPBSManifest(m, record)
	return nil
}

func goodPBSName(name string) bool {
	return strings.TrimSpace(name) != "" && len(name) <= maxPBSName && safepath.RejectControlChars(name) == nil
}

// checkPBSItemName refuses a name that would lead out of a folder. The name of a
// container or plugin is one part of a path.
func checkPBSItemName(it db.PBSItem) error {
	if !goodPBSName(it.Name) {
		return errors.New("it is empty, too long, or has control characters")
	}
	if it.Type == "folder" {
		if !filepath.IsLocal(strings.TrimLeft(it.Name, "/")) {
			return errors.New("it leads out of its folder")
		}
		return nil
	}
	if name, err := safepath.NormalizeComponent(it.Name); err != nil || name != it.Name {
		return errors.Join(errors.New("it is not a single name"), err)
	}
	return nil
}

// reducedPBSManifest returns what an import uses of a manifest: the settings of
// the Job, and what it says about the items that record has.
func reducedPBSManifest(m map[string]any, record db.PBSSnapshot) map[string]any {
	out := map[string]any{}
	for _, key := range []string{
		"job_name", "compression", "container_mode", "container_image_digest_only", "vm_mode", "notify_on", "verify_backup",
	} {
		if v, ok := m[key]; ok {
			out[key] = v
		}
	}
	for _, key := range []string{"retention_count", "retention_days"} {
		if v, ok := m[key].(float64); ok {
			out[key] = min(max(v, 0), 100_000)
		}
	}
	// A Job on Proxmox Backup Server only makes full backups. One that was
	// encrypted stays so: without a keyfile, Vault refuses to run it.
	out["backup_type_chain"], out["encryption"] = "full", "none"
	if m["encryption"] == "age" {
		out["encryption"] = "age"
	}

	listed, _ := m["items"].([]any)
	entries := map[[2]string]map[string]any{}
	for _, raw := range listed {
		entry, _ := raw.(map[string]any)
		name, _ := entry["name"].(string)
		itemType, _ := entry["type"].(string)
		entries[[2]string{itemType, name}] = entry
	}
	var items []any
	sizes, types := map[string]any{}, map[string]any{}
	for _, it := range record.Items {
		entry := map[string]any{"name": it.Name, "type": it.Type}
		if source := entries[[2]string{it.Type, it.Name}]; source != nil {
			entry["id"], _ = source["id"].(string)
			if settings, ok := source["settings"].(map[string]any); ok {
				entry["settings"] = settings
			}
		}
		items = append(items, entry)
		sizes[it.Name] = float64(it.Size)
		if _, shared := types[it.Name]; shared {
			types[it.Name] = "" // two types share the name
			delete(sizes, it.Name)
		} else {
			types[it.Name] = it.Type
		}
	}
	out["items"], out["item_sizes"], out["item_types"] = items, sizes, types
	for _, key := range []string{"item_image_formats", "item_image_digests", "flash_items"} {
		facts, _ := m[key].(map[string]any)
		kept := map[string]any{}
		for name, v := range facts {
			if _, ok := types[name]; ok {
				kept[name] = v
			}
		}
		if len(kept) > 0 {
			out[key] = kept
		}
	}
	return out
}

func (b *pbsBackup) size() (total int64) {
	for _, it := range b.record.Items {
		if total > math.MaxInt64-it.Size {
			return math.MaxInt64
		}
		total += it.Size
	}
	return total
}

// server names the Vault server that made the backup.
func (b *pbsBackup) server() string {
	if b.record.ServerName != "" {
		return b.record.ServerName
	}
	return b.record.ServerID
}

// pbsKnown is what Vault has recorded from one datastore.
type pbsKnown struct {
	snapshots map[pbs.Ref]bool
	jobOf     map[pbs.Group]int64
	notes     map[int64][]db.ImportNote // of imported points, by Job
}

// knownPBSBackups reads which snapshots on the datastore of dest have a Restore
// Point, also through another Destination.
func (r *Runner) knownPBSBackups(ctx context.Context, dest db.StorageDestination) (pbsKnown, error) {
	known := pbsKnown{map[pbs.Ref]bool{}, map[pbs.Group]int64{}, map[int64][]db.ImportNote{}}
	points, err := r.db.ListPBSRestorePoints(ctx)
	if err != nil {
		return known, err
	}
	dests, err := r.db.ListStorageDestinations()
	if err != nil {
		return known, fmt.Errorf("listing the destinations: %w", err)
	}
	same := map[int64]bool{}
	for _, d := range dests {
		same[d.ID] = d.ID == dest.ID || isPBS(d) && pbsdest.SameStore(d.Config, dest.Config)
	}
	for _, rp := range points {
		snap, _, _ := rp.PBSSnapshot()
		if !same[rp.StorageDestID] {
			continue
		}
		ref := pbsRef(snap)
		known.snapshots[ref], known.jobOf[ref.Group] = true, rp.JobID
		if note := rp.ImportNote(); note.Imported {
			known.notes[rp.JobID] = append(known.notes[rp.JobID], note)
		}
	}
	return known, nil
}

// scanPBS is ScanStorageManifestsContext for a PBS Destination.
func (r *Runner) scanPBS(ctx context.Context, dest db.StorageDestination) (ManifestScan, error) {
	server, err := openPBSImport(dest)
	if err != nil {
		return ManifestScan{}, err
	}
	defer func() { _ = server.Close() }()
	known, err := r.knownPBSBackups(ctx, dest)
	if err != nil {
		return ManifestScan{}, err
	}
	own, err := r.db.GetSetting(db.PBSServerIDSetting, "")
	if err != nil {
		return ManifestScan{}, fmt.Errorf("reading the server ID: %w", err)
	}
	limited, cancel := context.WithTimeout(ctx, pbsImportTime)
	defer cancel()
	list, others, err := listPBSBackups(limited, server)
	if err != nil {
		return ManifestScan{}, err
	}

	var scan ManifestScan
	total := len(list)
	list = slices.DeleteFunc(list, func(s pbs.SnapshotInfo) bool { return known.snapshots[s.Ref] })
	scan.AlreadyImported = total - len(list)
	slices.SortFunc(list, func(a, b pbs.SnapshotInfo) int {
		return cmpOr(b.Ref.Time-a.Ref.Time, int64(strings.Compare(a.Ref.ID, b.Ref.ID)))
	})
	left := max(0, len(list)-maxPBSScan)
	list = list[:len(list)-left]
	for batch := range slices.Chunk(list, pbsReads) {
		for _, b := range readPBSBackups(limited, server, dest, batch) {
			switch {
			case b.unread:
				left++
			case b.refused != nil:
				scan.Skipped = append(scan.Skipped, *b.refused)
			case b.record != nil:
				scan.Manifests = append(scan.Manifests, b.scanned(own))
			}
		}
		if err := ctx.Err(); err != nil {
			return ManifestScan{}, err
		}
	}
	switch {
	case left > 0:
		scan.Notice = fmt.Sprintf("Vault did not read %d more backup%s, because there are too many for one scan or the server is slow. Import these, then scan again: the next scan leaves out what Vault has.", left, plural(left))
	case len(scan.Manifests)+len(scan.Skipped) > 0:
	case scan.AlreadyImported > 0:
		scan.Notice = "Vault already has every backup that Proxmox Backup Server shows. If you miss some: " + pbsHidden
	case others > 0:
		scan.Notice = fmt.Sprintf("Proxmox Backup Server shows no backup of Vault, only %d of other programs. ", others) + pbsHidden
	default:
		scan.Notice = "Proxmox Backup Server shows no backup of Vault. " + pbsHidden
	}
	return scan, nil
}

func cmpOr(a, b int64) int {
	for _, v := range []int64{a, b} {
		if v != 0 {
			return int(max(-1, min(1, v)))
		}
	}
	return 0
}

// scanned is the entry of a backup in a scan. storage_path names it in an import.
func (b *pbsBackup) scanned(ownServerID string) map[string]any {
	items := []any{}
	for _, it := range b.record.Items[:min(len(b.record.Items), maxPBSScanItems)] {
		items = append(items, map[string]any{"name": it.Name, "type": it.Type})
	}
	encryption := "none"
	if b.record.KeyFingerprint != "" {
		encryption = db.EncryptionKeyfile
	}
	return map[string]any{
		"storage_path":  b.info.Ref.Name(),
		"job_name":      b.jobName,
		"job_id":        b.jobID,
		"server_id":     b.record.ServerID,
		"server_name":   b.server(),
		"this_server":   b.record.ServerID == ownServerID,
		"backup_type":   "full",
		"encryption":    encryption,
		"created_at":    time.Unix(b.info.Ref.Time, 0).UTC().Format(time.RFC3339),
		"size_bytes":    b.size(),
		"items":         items,
		"items_total":   len(b.record.Items),
		"items_missing": b.missing,
	}
}

// importFromPBS is ImportBackups for a PBS Destination. Of each entry it uses
// only the name of the snapshot, and reads the rest from the server again.
func (r *Runner) importFromPBS(ctx context.Context, destID int64, entries []map[string]any) (ImportResult, error) {
	if !r.pbsImport.TryLock() {
		return ImportResult{}, ErrImportRunning
	}
	defer r.pbsImport.Unlock()
	ctx, cancel := context.WithTimeout(ctx, pbsImportTime)
	defer cancel()
	// Nobody can remove the keyfile or delete the Destination meanwhile.
	release, err := maintlock.HoldDestinationContext(ctx, r.db, destID)
	if err != nil {
		return ImportResult{}, &ImportSourceError{"Another operation uses the Destination. Try again when it is finished."}
	}
	defer release()
	dest, err := r.db.GetStorageDestination(destID)
	if err != nil {
		return ImportResult{}, fmt.Errorf("reading the destination: %w", err)
	}
	server, err := openPBSImport(dest)
	if err != nil {
		return ImportResult{}, err
	}
	defer func() { _ = server.Close() }()
	known, err := r.knownPBSBackups(ctx, dest)
	if err != nil {
		return ImportResult{}, err
	}
	list, _, err := listPBSBackups(ctx, server)
	if err != nil {
		return ImportResult{}, err
	}
	listed := make(map[pbs.Ref]pbs.SnapshotInfo, len(list))
	for _, s := range list {
		listed[s.Ref] = s
	}

	result := newImportResult(entries)
	wanted := map[pbs.Ref][]*ImportOutcome{} // an entry can be there twice
	var infos []pbs.SnapshotInfo
	for i := range result.Outcomes {
		o := &result.Outcomes[i]
		ref, err := pbs.ParseName(server.Namespace, o.StoragePath)
		info, found := listed[ref]
		switch {
		case err != nil || !found:
			o.fail(ImportReasonNotVaultBackup, "Proxmox Backup Server shows no Vault backup with this name. It was deleted there, or this login may not see it.")
		case known.snapshots[ref]:
			o.succeed(ImportStatusAlreadyImported)
		case wanted[ref] != nil:
			wanted[ref] = append(wanted[ref], o)
		default:
			wanted[ref] = []*ImportOutcome{o}
			infos = append(infos, info)
		}
	}
	// The oldest first, so that the Restore Points get IDs in the order of their
	// backups.
	slices.SortFunc(infos, func(a, b pbs.SnapshotInfo) int {
		return cmpOr(a.Ref.Time-b.Ref.Time, int64(strings.Compare(a.Ref.ID, b.Ref.ID)))
	})
	jobs := pbsImportJobs{r: r, dest: dest, known: known, items: map[int64]map[[2]string]bool{}}
	for batch := range slices.Chunk(infos, pbsReads) {
		for _, b := range readPBSBackups(ctx, server, dest, batch) {
			outcomes := wanted[b.info.Ref]
			o := outcomes[0]
			switch {
			case b.unread:
				o.fail(ImportReasonNotReached, "The time for one import ran out before this backup. Import again to go on.")
			case b.gone:
				o.fail(ImportReasonNotVaultBackup, "This backup no longer exists on Proxmox Backup Server.")
			case b.refused != nil:
				o.fail(b.refused.Reason, b.refused.Message)
				o.JobName = b.refused.JobName
			default:
				o.JobName = b.jobName
				if err := jobs.record(&b, server.Location()); err != nil {
					log.Printf("runner: import: %s: %v", b.info.Ref, err)
				} else {
					o.succeed(ImportStatusImported)
				}
			}
			for _, twin := range outcomes[1:] {
				path := twin.StoragePath
				*twin = *o
				twin.StoragePath = path
				if o.Status == ImportStatusImported {
					twin.succeed(ImportStatusAlreadyImported)
				}
			}
		}
	}
	if imported := result.Count(ImportStatusImported); imported > 0 {
		r.scheduleSnapshotFlush()
		r.broadcast(map[string]any{"type": "import_completed", "imported": imported})
	}
	return result, nil
}

// pbsImportJobs finds or makes the Job of each imported backup.
type pbsImportJobs struct {
	r     *Runner
	dest  db.StorageDestination
	known pbsKnown
	// items holds, for each Job seen, the items that an import must not add. It is
	// nil for a Job that an import may not change.
	items map[int64]map[[2]string]bool
}

func (j *pbsImportJobs) record(b *pbsBackup, location string) error {
	job, err := j.jobFor(b)
	if err != nil {
		return err
	}
	if known := j.items[job.ID]; known != nil {
		j.r.addImportedJobItems(job, b.manifest, known)
	}
	done, failed := len(b.record.Items), b.missing
	at := time.Unix(b.info.Ref.Time, 0)
	rp := db.ImportedRestorePoint(b.manifest, db.ImportedRun{
		JobName: b.jobName, BackupType: "full", SizeBytes: b.size(), ItemsTotal: done, ItemsFailed: failed,
		CreatedJob: j.items[job.ID] != nil, PBS: b.record,
	})
	rp.JobID, rp.StorageDestID = job.ID, j.dest.ID
	_, err = j.r.db.CreateImportedPBSPoint(db.JobRun{
		JobID: job.ID, Status: db.JobRunStatusImported, BackupType: "full",
		ItemsTotal: done + failed, ItemsDone: done, ItemsFailed: failed, SizeBytes: b.size(),
	}, rp, at, location)
	return err
}

// jobFor returns the Job for a backup. It goes by the Backup Group, which names
// the server and its Job. A Job of this server that only has the same ID or the
// same name never gets the backups of another one.
func (j *pbsImportJobs) jobFor(b *pbsBackup) (db.Job, error) {
	d, group := j.r.db, b.info.Ref.Group
	if id, ok := j.known.jobOf[group]; ok {
		job, err := d.GetJob(id)
		if err != nil {
			return job, fmt.Errorf("reading job %d: %w", id, err)
		}
		if _, seen := j.items[id]; !seen {
			j.items[id] = nil
			if known, ok := j.r.importedJobItems(job, j.known.notes[id]); ok {
				j.items[id] = known
			}
		}
		return job, nil
	}
	own, err := d.GetSetting(db.PBSServerIDSetting, "")
	if err != nil {
		return db.Job{}, fmt.Errorf("reading the server ID: %w", err)
	}
	if own != "" && own == b.record.ServerID {
		job, err := d.GetJob(b.jobID)
		if err == nil && job.Name == b.jobName && job.UsesStorageDestination(j.dest.ID) {
			j.known.jobOf[group], j.items[job.ID] = job.ID, nil
			return job, nil
		}
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return job, fmt.Errorf("reading job %d: %w", b.jobID, err)
		}
	}
	name, err := j.freeName(b)
	if err != nil {
		return db.Job{}, err
	}
	job := importedJob(b.manifest, name, j.dest.ID)
	job.Description = fmt.Sprintf("Imported from Proxmox Backup Server: Job %q (ID %d) of the Vault server %s", b.jobName, b.jobID, b.server())
	if job.ID, err = d.CreateJob(job); err != nil {
		return job, fmt.Errorf("creating the job %q: %w", name, err)
	}
	if err := d.MarkJobUnsaved(job.ID); err != nil {
		log.Printf("runner: import: failed to mark job %q as unsaved: %v", name, err) // later imports then add no items to it
	}
	j.known.jobOf[group], j.items[job.ID] = job.ID, map[[2]string]bool{}
	return job, nil
}

// freeName returns the name of the imported Job, with the server when a Job here
// has the name already.
func (j *pbsImportJobs) freeName(b *pbsBackup) (string, error) {
	for n := range 1000 {
		name := b.jobName
		switch {
		case n == 1:
			name = fmt.Sprintf("%s (%s)", b.jobName, b.server())
		case n > 1:
			name = fmt.Sprintf("%s (%s %d)", b.jobName, b.server(), n)
		}
		if _, err := j.r.db.GetJobByName(name); errors.Is(err, db.ErrNotFound) {
			return name, nil
		} else if err != nil {
			return "", fmt.Errorf("looking for a job with the name %q: %w", name, err)
		}
	}
	return "", fmt.Errorf("no free name for the job %q", b.jobName)
}
