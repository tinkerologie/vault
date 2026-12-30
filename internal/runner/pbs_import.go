package runner

import (
	"cmp"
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

	"github.com/tinkerologie/vault/internal/bounded"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/flash"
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
	// maxPBSScan is how many snapshots one scan reads. The next scan can go on
	// from there.
	maxPBSScan = 1000
	// The limits of one manifest. Vault stays far below them. Only one manifest
	// above smallPBSManifest is read at a time.
	maxPBSManifest       = 8 << 20
	smallPBSManifest     = 1 << 20
	maxPBSManifestValues = 100_000
	maxPBSManifestItems  = 5000
	maxPBSName           = 1024
	// The limits of what the database keeps: the settings of one item, one
	// Restore Point, and everything from one import.
	maxPBSSettings = 64 << 10
	maxPBSPoint    = 1 << 20
	maxPBSImport   = 64 << 20
	// maxPBSClock is how far the clock of another server may be ahead.
	maxPBSClock = 24 * time.Hour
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
	pbsFuture   = "This backup says that it is from the future (%s). The clock of the server that made it was wrong, or somebody changed the time. Vault does not import it, because it would count as the newest backup until then."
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

	manifest map[string]any // reduced to the items in record, see reduced
	stored   int            // the size of what the database would keep
	// unsigned is true when the Destination has a keyfile and the snapshot was
	// made without one. Anybody who can write to the datastore could have made it.
	unsigned bool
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
			// Quoted and cut, because the text can come from the snapshot.
			log.Printf("runner: import: %s is left out: %.500q", info.Ref, redactStorageError(err.Error()))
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
	case errors.Is(err, errPBSFuture):
		o.fail(ImportReasonFuture, fmt.Sprintf(pbsFuture, time.Unix(b.info.Ref.Time, 0).UTC().Format(time.DateTime)+" UTC"))
	case errors.Is(err, pbs.ErrTampered), errors.Is(err, pbs.ErrDamaged), errors.Is(err, errManifestInvalid), errors.Is(err, bounded.ErrTooLarge):
		o.fail(ImportReasonChanged, pbsChanged)
	case errors.Is(err, pbs.ErrOwner), errors.Is(err, pbs.ErrPermission):
		o.fail(ImportReasonStorageUnreadable, pbsNoRights)
	default:
		o.failManifest(errManifestUnreadable, false)
	}
	return o
}

var errPBSFuture = errors.New("its time is in the future")

// bigPBSManifest lets one manifest above smallPBSManifest be in memory at a time.
var bigPBSManifest sync.Mutex

// pbsManifest is what an import reads of vault-manifest.json.
type pbsManifest struct {
	Version any     `json:"version"`
	JobID   float64 `json:"job_id"`
	JobName string  `json:"job_name"`

	Encryption      string   `json:"encryption"`
	Compression     string   `json:"compression"`
	ContainerMode   string   `json:"container_mode"`
	VMMode          string   `json:"vm_mode"`
	NotifyOn        string   `json:"notify_on"`
	RetentionCount  *float64 `json:"retention_count"`
	RetentionDays   *float64 `json:"retention_days"`
	VerifyBackup    *bool    `json:"verify_backup"`
	ImageDigestOnly bool     `json:"container_image_digest_only"`

	Items []struct {
		Name     string                     `json:"name"`
		Type     string                     `json:"type"`
		ID       string                     `json:"id"`
		Settings map[string]json.RawMessage `json:"settings"`
	} `json:"items"`
	ImageFormats any                     `json:"item_image_formats"`
	ImageDigests map[string]string       `json:"item_image_digests"`
	FlashItems   map[string]db.FlashItem `json:"flash_items"`
	PBS          json.RawMessage         `json:"pbs"`
}

// readPBSManifest downloads the manifest of a snapshot within the limits.
func readPBSManifest(ctx context.Context, snapshot *pbs.Snapshot) (*pbsManifest, error) {
	raw, err := snapshot.ReadBlob(ctx, pbsManifestBlob, smallPBSManifest)
	if errors.Is(err, bounded.ErrTooLarge) {
		bigPBSManifest.Lock()
		defer bigPBSManifest.Unlock()
		raw, err = snapshot.ReadBlob(ctx, pbsManifestBlob, maxPBSManifest)
	}
	if err != nil {
		return nil, err
	}
	if err := bounded.CheckJSON(raw, maxPBSManifestValues); err != nil {
		return nil, err
	}
	m := new(pbsManifest)
	err = json.Unmarshal(raw, m)
	// A newer Vault can have changed the type of a field, so its version comes first.
	if v, tooNew := db.ManifestVersionTooNew(map[string]any{"version": m.Version}); tooNew {
		return nil, fmt.Errorf("%w: manifest version %d", errManifestUnsupported, v)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errManifestInvalid, err)
	}
	return m, nil
}

// read fills b from the snapshot, or returns why it cannot be imported.
func (b *pbsBackup) read(ctx context.Context, server *pbsdest.Destination, dest db.StorageDestination) error {
	invalid := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{errManifestInvalid}, args...)...)
	}
	ref := b.info.Ref
	if time.Unix(ref.Time, 0).After(time.Now().Add(maxPBSClock)) {
		return errPBSFuture
	}
	snapshot, err := server.Client.Look(ctx, ref)
	if err != nil {
		return err
	}
	defer snapshot.Close()
	m, err := readPBSManifest(ctx, snapshot)
	if err != nil {
		return err
	}
	if goodPBSName(m.JobName) {
		b.jobName = m.JobName
	}
	if len(m.PBS) == 0 {
		return invalid("it names no snapshot")
	}
	record, _, err := db.RestorePoint{Metadata: `{"pbs":` + string(m.PBS) + `}`}.PBSSnapshot()
	switch {
	case errors.Is(err, db.ErrPBSSnapshotTooNew):
		return fmt.Errorf("%w: %w", errManifestUnsupported, err)
	case err != nil:
		return invalid("%w", err)
	case b.jobName == "":
		return invalid("the Job name is not valid")
	case len(record.Items) > maxPBSManifestItems:
		return invalid("it has %d items", len(record.Items))
	case record.ServerName != "" && !goodPBSName(record.ServerName):
		return invalid("the server name is not valid")
	}
	if err := manifestUnsupportedImageFormat(map[string]any{"item_image_formats": m.ImageFormats}); err != nil {
		return fmt.Errorf("%w: %w", errManifestUnsupported, err)
	}

	// The listing says where the snapshot is. A manifest that names another one
	// was copied from there. Only the namespace can differ, after a sync job.
	if m.JobID < 1 || m.JobID > math.MaxInt32 || m.JobID != math.Trunc(m.JobID) {
		return invalid("the Job ID is not valid")
	}
	b.jobID = int64(m.JobID)
	if record.BackupID != ref.ID || record.BackupTime != ref.Time || ref.ID != fmt.Sprintf("%s-job-%d", record.ServerID, b.jobID) {
		return invalid("it is the manifest of another snapshot (%s, Job %d of %q)", pbsRef(record), b.jobID, record.ServerID)
	}
	record.Namespace, record.BackupType = ref.Namespace, ref.Type

	// The key that the snapshot really has. A restore compares it.
	fingerprint := snapshot.KeyFingerprint()
	if fingerprint != record.KeyFingerprint || fingerprint == "" && slices.ContainsFunc(b.info.Files, func(f pbs.File) bool { return f.CryptMode == "encrypt" }) {
		return invalid("the snapshot is not encrypted as it says")
	}
	if fingerprint == "" {
		key, err := server.Client.KeyFingerprint()
		if err != nil {
			return err
		}
		b.unsigned = key != ""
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
	b.record, b.manifest = &record, m.reduced(record)
	b.stored = len(b.point(false).Metadata)
	if b.stored > maxPBSPoint {
		return invalid("its item list has %d bytes", b.stored)
	}
	return nil
}

func goodPBSName(name string) bool {
	return strings.TrimSpace(name) != "" && len(name) <= maxPBSName && safepath.RejectControlChars(name) == nil &&
		!strings.ContainsFunc(name, changesDirection)
}

// changesDirection finds the marks that make a text read as another one, such as
// U+202E, which turns the rest around.
func changesDirection(c rune) bool {
	return c >= '\u202a' && c <= '\u202e' || c >= '\u2066' && c <= '\u2069'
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

// pbsItemSettings are the settings that a restore, or the next backup of the
// imported Job, needs. Others stay out: a manifest is only a claim, and must not
// make Vault update a container or connect to an address.
var pbsItemSettings = []string{
	"path", "preset", flash.SettingScope, flash.SettingIncludeLogs, "exclude_paths",
	"included_mounts", "excluded_mounts", "label_exclusions_enabled", "recommended_exclusions",
	"database_dump", engine.SettingSQLiteOnlineBackup, "no_stop", "stop_timeout_seconds", "snapshot_resume",
}

// reduced returns what an import uses of a manifest: the settings of the Job, and
// what it says about the items that record has. Its form is that of manifest.json.
func (m *pbsManifest) reduced(record db.PBSSnapshot) map[string]any {
	// A Job on Proxmox Backup Server only makes full backups. One that was
	// encrypted stays so: without a keyfile, Vault refuses to run it.
	out := map[string]any{
		"job_name": m.JobName, "backup_type_chain": "full", "encryption": "none",
		"container_image_digest_only": m.ImageDigestOnly, "verify_backup": m.VerifyBackup == nil || *m.VerifyBackup,
	}
	if m.Encryption == "age" {
		out["encryption"] = "age"
	}
	for key, value := range map[string]string{
		"compression": m.Compression, "container_mode": m.ContainerMode, "vm_mode": m.VMMode, "notify_on": m.NotifyOn,
	} {
		if slices.Contains(db.JobValues[key], value) {
			out[key] = value
		}
	}
	for key, v := range map[string]*float64{"retention_count": m.RetentionCount, "retention_days": m.RetentionDays} {
		if v != nil {
			out[key] = min(max(*v, 0), 100_000)
		}
	}

	listed := make(map[[2]string]int, len(m.Items))
	for i, it := range m.Items {
		listed[[2]string{it.Type, it.Name}] = i
	}
	items := make([]any, 0, len(record.Items))
	sizes, types := map[string]any{}, map[string]any{}
	for _, it := range record.Items {
		entry := map[string]any{"name": it.Name, "type": it.Type}
		if i, ok := listed[[2]string{it.Type, it.Name}]; ok {
			if id := m.Items[i].ID; len(id) <= maxPBSName {
				entry["id"] = id
			}
			settings, left := map[string]any{}, maxPBSSettings
			for _, key := range pbsItemSettings {
				raw := m.Items[i].Settings[key]
				if left -= len(raw); len(raw) == 0 || left < 0 {
					continue
				}
				var v any
				if json.Unmarshal(raw, &v) == nil {
					settings[key] = v
				}
			}
			entry["settings"] = settings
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
	formats, _ := m.ImageFormats.(map[string]any)
	keep := func(key string, fact func(name string) (any, bool)) {
		kept := map[string]any{}
		for name := range types {
			if v, ok := fact(name); ok {
				kept[name] = v
			}
		}
		if len(kept) > 0 {
			out[key] = kept
		}
	}
	keep("item_image_formats", func(name string) (any, bool) { v, ok := formats[name]; return v, ok })
	keep("item_image_digests", func(name string) (any, bool) {
		v, ok := m.ImageDigests[name]
		return v, ok && len(v) <= maxPBSName
	})
	keep("flash_items", func(name string) (any, bool) {
		v, ok := m.FlashItems[name]
		return v, ok && len(v.Scope) <= maxPBSName
	})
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

// pbsSource is the Backup Group of a snapshot, and whether it is unsigned. A
// snapshot that anybody could have made never shares a Job with one that only the
// keyfile can make.
type pbsSource struct {
	group    pbs.Group
	unsigned bool
}

func (b *pbsBackup) source() pbsSource { return pbsSource{b.info.Ref.Group, b.unsigned} }

// pbsKnown is what Vault has recorded from one datastore.
type pbsKnown struct {
	snapshots map[pbs.Ref]bool
	jobOf     map[pbsSource]int64
	// orphanOf has the Jobs whose Destination on this datastore was deleted.
	orphanOf map[pbsSource]int64
	stores   []int64 // the Destinations on this datastore
	upTo     int64   // the newest Restore Point that was read
}

// knownPBSBackups reads which snapshots on the datastore of dest have a Restore
// Point, also through another Destination.
func (r *Runner) knownPBSBackups(ctx context.Context, dest db.StorageDestination, server *pbsdest.Destination) (pbsKnown, error) {
	known := pbsKnown{snapshots: map[pbs.Ref]bool{}, jobOf: map[pbsSource]int64{}, orphanOf: map[pbsSource]int64{}}
	points, err := r.db.ListPBSRestorePoints(ctx)
	if err != nil {
		return known, err
	}
	dests, err := r.db.ListStorageDestinations()
	if err != nil {
		return known, fmt.Errorf("listing the destinations: %w", err)
	}
	exists, encrypted := map[int64]bool{}, map[int64]bool{}
	for _, d := range dests {
		exists[d.ID] = true
		if d.ID == dest.ID || isPBS(d) && pbsdest.SameStore(d.Config, dest.Config) {
			known.stores = append(known.stores, d.ID)
		}
	}
	for _, rp := range points {
		if snap, _, _ := rp.PBSSnapshot(); snap.KeyFingerprint != "" {
			encrypted[rp.JobID] = true
		}
	}
	key, err := server.Client.KeyFingerprint()
	if err != nil { // each encrypted snapshot is then refused with the reason
		key = ""
	}
	for _, rp := range points {
		known.upTo = max(known.upTo, rp.ID)
		snap, _, _ := rp.PBSSnapshot()
		ref := pbsRef(snap)
		note := rp.ImportNote()
		source := pbsSource{ref.Group, note.Imported && key != "" && snap.KeyFingerprint == ""}
		if source.unsigned && (encrypted[rp.JobID] || !note.CreatedJob) {
			source = pbsSource{} // this Job gets no more of them
		}
		switch {
		case slices.Contains(known.stores, rp.StorageDestID):
			known.snapshots[ref], known.jobOf[source] = true, rp.JobID
		case !exists[rp.StorageDestID] && rp.PBSSeenOn == server.Location():
			known.orphanOf[source] = rp.JobID
		}
	}
	return known, nil
}

// ErrScanPosition refuses a position that no scan returned.
var ErrScanPosition = errors.New("the position to go on from is not valid: scan again from the start")

// newestPBSFirst is the order of a scan.
func newestPBSFirst(a, b pbs.Ref) int {
	return cmp.Or(cmp.Compare(b.Time, a.Time), strings.Compare(a.ID, b.ID))
}

// ScanPBSAfter scans a PBS Destination as ScanStorageManifestsContext does. It
// goes on after the backup that an earlier scan returned as Next.
func (r *Runner) ScanPBSAfter(ctx context.Context, dest db.StorageDestination, after string) (ManifestScan, error) {
	server, err := openPBSImport(dest)
	if err != nil {
		return ManifestScan{}, err
	}
	defer func() { _ = server.Close() }()
	var start pbs.Ref
	if after != "" {
		if start, err = pbs.ParseName(server.Namespace, after); err != nil {
			return ManifestScan{}, ErrScanPosition
		}
	}
	known, err := r.knownPBSBackups(ctx, dest, server)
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

	scan := ManifestScan{Next: after}
	total := len(list)
	list = slices.DeleteFunc(list, func(s pbs.SnapshotInfo) bool { return known.snapshots[s.Ref] })
	scan.AlreadyImported = total - len(list)
	if after != "" {
		list = slices.DeleteFunc(list, func(s pbs.SnapshotInfo) bool { return newestPBSFirst(s.Ref, start) <= 0 })
	}
	slices.SortFunc(list, func(a, b pbs.SnapshotInfo) int { return newestPBSFirst(a.Ref, b.Ref) })
	left := len(list)
read:
	for batch := range slices.Chunk(list[:min(left, maxPBSScan)], pbsReads) {
		for _, b := range readPBSBackups(limited, server, dest, batch) {
			switch {
			case b.unread:
				break read // the next scan goes on here
			case b.refused != nil:
				scan.Skipped = append(scan.Skipped, *b.refused)
			case b.record != nil:
				scan.Manifests = append(scan.Manifests, b.scanned(own))
			}
			scan.Next = b.info.Ref.Name()
			left--
		}
	}
	if err := ctx.Err(); err != nil {
		return ManifestScan{}, err
	}
	if left == 0 {
		scan.Next = ""
	}
	switch {
	case left > 0 && scan.Next == after:
		scan.Notice = "Proxmox Backup Server is too slow: Vault could not read a backup in time. Try again."
	case left > 0:
		scan.Notice = fmt.Sprintf("Vault looked at the newest backups first. It did not look at %d older one%s yet, because there are too many for one scan or the server is slow.", left, plural(left))
	case len(scan.Manifests)+len(scan.Skipped) > 0:
	case after != "":
		scan.Notice = "There are no older backups."
	case scan.AlreadyImported > 0:
		scan.Notice = "Vault already has every backup that Proxmox Backup Server shows. If you miss some: " + pbsHidden
	case others > 0:
		scan.Notice = fmt.Sprintf("Proxmox Backup Server shows no backup of Vault, only %d of other programs. ", others) + pbsHidden
	default:
		scan.Notice = "Proxmox Backup Server shows no backup of Vault. " + pbsHidden
	}
	return scan, nil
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
		"this_server":   b.record.ServerID == ownServerID && !b.unsigned,
		"signed":        b.record.KeyFingerprint != "",
		"unsigned":      b.unsigned,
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
	known, err := r.knownPBSBackups(ctx, dest, server)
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
		return cmp.Or(cmp.Compare(a.Ref.Time, b.Ref.Time), strings.Compare(a.Ref.ID, b.Ref.ID))
	})
	jobs := pbsImportJobs{r: r, dest: dest, location: server.Location(), known: known, items: map[int64]map[[2]string]bool{}}
	for batch := range slices.Chunk(infos, pbsReads) {
		for _, b := range readPBSBackups(ctx, server, dest, batch) {
			outcomes := wanted[b.info.Ref]
			o := outcomes[0]
			switch {
			case b.unread, b.refused == nil && !b.gone && jobs.stored+b.stored > maxPBSImport:
				o.fail(ImportReasonNotReached, "One import takes a limited time and number of backups, and ended before this one. Import again to go on.")
			case b.gone:
				o.fail(ImportReasonNotVaultBackup, "This backup no longer exists on Proxmox Backup Server.")
			case b.refused != nil:
				o.fail(b.refused.Reason, b.refused.Message)
				o.JobName = b.refused.JobName
			default:
				o.JobName = b.jobName
				if err := jobs.record(ctx, &b); err != nil {
					log.Printf("runner: import: %s: %.500q", b.info.Ref, err.Error())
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
	r        *Runner
	dest     db.StorageDestination
	location string
	known    pbsKnown
	stored   int // the size of what this import added to the database
	// items holds, for each Job seen, the items that an import must not add. It is
	// nil for a Job that an import may not change.
	items map[int64]map[[2]string]bool
}

// point is the Restore Point of the backup. createdJob is true when an import
// made its Job.
func (b *pbsBackup) point(createdJob bool) db.RestorePoint {
	return db.ImportedRestorePoint(b.manifest, db.ImportedRun{
		JobName: b.jobName, BackupType: "full", SizeBytes: b.size(), ItemsTotal: len(b.record.Items), ItemsFailed: b.missing,
		CreatedJob: createdJob, PBS: b.record,
	})
}

// record adds the backup, and its Job when there is none, completely or not at all.
func (j *pbsImportJobs) record(ctx context.Context, b *pbsBackup) error {
	job, err := j.jobFor(ctx, b)
	if err != nil {
		return err
	}
	if j.known.snapshots[b.info.Ref] {
		return nil // the Job came back with it
	}
	known := j.items[job.ID]
	if job.ID == 0 {
		known = map[[2]string]bool{}
	}
	in := db.ImportedPBSBackup{
		Job: job, Point: b.point(known != nil), At: time.Unix(b.info.Ref.Time, 0), SeenOn: j.location,
		Run: db.JobRun{
			Status: db.JobRunStatusImported, BackupType: "full",
			ItemsTotal: len(b.record.Items) + b.missing, ItemsDone: len(b.record.Items), ItemsFailed: b.missing, SizeBytes: b.size(),
		},
		SameStore: j.known.stores, KnownUpTo: j.known.upTo, Coordinate: *b.record,
	}
	in.Point.StorageDestID = j.dest.ID
	if known != nil {
		in.Items = slices.DeleteFunc(buildImportJobItems(b.manifest), func(it db.JobItem) bool { return known[jobItemKey(it)] })
	}
	jobID, pointID, err := j.r.db.CreateImportedPBSPoint(ctx, in)
	if err != nil {
		return err
	}
	for _, it := range in.Items {
		known[jobItemKey(it)] = true
	}
	j.known.jobOf[b.source()], j.items[jobID] = jobID, known
	j.known.upTo, j.known.snapshots[b.info.Ref] = pointID, true
	j.stored += b.stored
	return nil
}

// jobFor returns the Job for a backup, without an ID when it is a new one. It
// goes by the Backup Group, which names the server and its Job. A Job of this
// server that only has the same ID or the same name never gets the backups of
// another one.
func (j *pbsImportJobs) jobFor(ctx context.Context, b *pbsBackup) (db.Job, error) {
	d, source := j.r.db, b.source()
	if _, there := j.known.jobOf[source]; !there {
		if err := j.reattach(ctx, source); err != nil {
			return db.Job{}, err
		}
	}
	if id, ok := j.known.jobOf[source]; ok {
		job, err := d.GetJob(id)
		if err != nil {
			return job, fmt.Errorf("reading job %d: %w", id, err)
		}
		if _, seen := j.items[id]; !seen {
			if j.items[id], err = j.mayAdd(ctx, job); err != nil {
				return job, err
			}
		}
		return job, nil
	}
	own, err := d.GetSetting(db.PBSServerIDSetting, "")
	if err != nil {
		return db.Job{}, fmt.Errorf("reading the server ID: %w", err)
	}
	if own != "" && own == b.record.ServerID && !b.unsigned {
		job, err := d.GetJob(b.jobID)
		if err == nil && job.Name == b.jobName && job.UsesStorageDestination(j.dest.ID) {
			j.known.jobOf[source], j.items[job.ID] = job.ID, nil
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
	job.Description = fmt.Sprintf("Imported from Proxmox Backup Server: Job %q (ID %d) of the Vault server %q (%s)", b.jobName, b.jobID, b.server(), b.record.ServerID)
	if b.unsigned {
		job.Description += ". Not encrypted: anyone who can write to the datastore could have made these backups"
	}
	return job, nil
}

// reattach gives a Job whose Destination was deleted, and added again, to the new
// one. Its Restore Points come with it.
func (j *pbsImportJobs) reattach(ctx context.Context, source pbsSource) error {
	id, ok := j.known.orphanOf[source]
	if !ok || source.unsigned {
		return nil
	}
	delete(j.known.orphanOf, source)
	job, err := j.r.db.GetJob(id)
	if errors.Is(err, db.ErrNotFound) || err == nil && job.StorageDestID != 0 {
		return nil // it is gone, or has another Destination now
	}
	if err != nil {
		return fmt.Errorf("reading job %d: %w", id, err)
	}
	if err := j.r.db.ReattachPBSJob(ctx, id, j.dest.ID, j.location); err != nil {
		return err
	}
	j.r.logActivity("info", "system", fmt.Sprintf("%s: attached to %q again, because its earlier Destination was the same datastore", j.r.jobLabel(id), j.dest.Name), "")
	points, err := j.r.db.ListPBSRestorePoints(ctx)
	if err != nil {
		return err
	}
	for _, rp := range points {
		if snap, _, _ := rp.PBSSnapshot(); rp.JobID == id && rp.StorageDestID == j.dest.ID {
			j.known.snapshots[pbsRef(snap)] = true
		}
	}
	j.known.jobOf[source] = id
	return nil
}

// mayAdd returns the items that an import must not add to an existing Job: those
// it has, and those that an earlier import brought, because a person has removed
// them since. It is nil when an import may add nothing: no import made the Job, or
// a person has saved it since.
func (j *pbsImportJobs) mayAdd(ctx context.Context, job db.Job) (map[[2]string]bool, error) {
	if !job.Unsaved() {
		return nil, nil
	}
	imported, created, err := j.r.db.ImportedPBSItems(ctx, job.ID)
	if err != nil || !created {
		return nil, err
	}
	items, err := j.r.db.GetJobItems(job.ID)
	if err != nil {
		return nil, fmt.Errorf("listing the items of job %d: %w", job.ID, err)
	}
	known := map[[2]string]bool{}
	for _, key := range imported {
		known[key] = true
	}
	for _, it := range items {
		known[jobItemKey(it)] = true
	}
	return known, nil
}

// freeName returns the name of the imported Job, with the server when a Job here
// has the name already.
func (j *pbsImportJobs) freeName(b *pbsBackup) (string, error) {
	base := b.jobName
	if b.unsigned {
		base += " (not encrypted)"
	}
	for n := range 1000 {
		name := base
		switch {
		case n == 1:
			name = fmt.Sprintf("%s (%s)", base, b.server())
		case n > 1:
			name = fmt.Sprintf("%s (%s %d)", base, b.server(), n)
		}
		if _, err := j.r.db.GetJobByName(name); errors.Is(err, db.ErrNotFound) {
			return name, nil
		} else if err != nil {
			return "", fmt.Errorf("looking for a job with the name %q: %w", name, err)
		}
	}
	return "", fmt.Errorf("no free name for the job %q", b.jobName)
}
