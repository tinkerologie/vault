package runner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/deststore"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/docsmeta"
	"github.com/tinkerologie/vault/internal/fsstat"
	"github.com/tinkerologie/vault/internal/safepath"
	"github.com/tinkerologie/vault/internal/storage"
	"github.com/tinkerologie/vault/internal/tempdir"
)

// PreflightCheck is a single pre-restore validation result.
type PreflightCheck struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Status string `json:"status"` // "ok" | "fail" | "warn" | "skip"
	Detail string `json:"detail,omitempty"`
	// Code tells a client why the "decryptable" check failed: one of the
	// Preflight* constants. The Detail text can change, these values cannot.
	Code string `json:"code,omitempty"`
}

// Why the "decryptable" check failed: an encrypted archive, or a Deduplicated
// Destination that this server's key does not open.
const (
	PreflightPassphraseRequired = "passphrase_required" // the Backup Passphrase is needed and none is available
	PreflightPassphraseWrong    = "passphrase_wrong"    // the supplied or saved passphrase does not open it
	PreflightNoRecoveryCopy     = "no_recovery_copy"    // no passphrase can open it, only the original vault.key
)

// PreflightResult is the outcome of validating a restore before it runs. OK is
// true when no blocking check failed (warnings and skips do not block).
type PreflightResult struct {
	OK     bool             `json:"ok"`
	Checks []PreflightCheck `json:"checks"`
}

// PreflightRestoreOptions describes the selected restore unit. An empty Items
// slice requests the legacy whole-backup estimate.
type PreflightRestoreOptions struct {
	Passphrase       string
	Destination      string
	Items            []string
	ItemTypes        map[string]string
	DestinationIsZFS bool
}

// freeSpaceAt returns the bytes available at path. Overridable in tests.
var freeSpaceAt = func(path string) (int64, error) {
	u, err := fsstat.Stat(path)
	if err != nil {
		return 0, err
	}
	return int64(u.Free), nil //nolint:gosec // filesystem sizes fit in int64
}

// PreflightRestore validates that a restore is likely to succeed before it is
// started: the destination is reachable, the restore point is present on
// storage, an encrypted backup's passphrase is correct, and there is enough
// free space to stage the data. It performs only cheap probes (no full data
// read) so it stays interactive. Verifying a backup's bytes end-to-end is the
// separate, heavier VerifyRestorePoint operation.
//
// The check of a Deduplicated Destination's key gives up when ctx ends.
func (r *Runner) PreflightRestore(ctx context.Context, job db.Job, rp db.RestorePoint, opts PreflightRestoreOptions) PreflightResult {
	var checks []PreflightCheck
	blocked := false
	add := func(c PreflightCheck) {
		if c.Status == "fail" {
			blocked = true
		}
		checks = append(checks, c)
	}

	if c, ok := r.checkImageFormatPreflight(rp, opts); ok {
		add(c)
	}
	if c, ok := r.checkManifestPreflight(ctx, rp, opts.Items); ok {
		add(c)
	}
	if c, ok := r.checkChainPreflight(rp, opts); ok {
		add(c)
	}
	if c, ok := r.checkFlashPreflight(ctx, rp, opts); ok {
		add(c)
	}
	if c, ok := r.checkLocationsPreflight(rp, opts); ok {
		add(c)
	}

	dest, err := r.db.GetStorageDestination(db.EffectiveStorageDestID(rp, job))
	if err != nil {
		add(PreflightCheck{ID: "reachable", Label: "Storage reachable", Status: "fail", Detail: "storage destination not found"})
		return PreflightResult{OK: false, Checks: checks}
	}
	probe := r.checkStoredPoint
	if isPBS(dest) {
		probe = r.checkPBSPoint
	}
	stored, reachable := probe(ctx, dest, job, rp, opts)
	for _, c := range stored {
		add(c)
	}
	if !reachable {
		return PreflightResult{OK: false, Checks: checks}
	}

	requirement := estimateRestoreSize(rp, opts.Items)
	stagingItems, staged, archiveSizes := preflightStagingNeeds(rp, opts)
	archiveSizes = archiveSizes && !isPBS(dest) // PBS records the size of the files
	requirement.archiveSizes = archiveSizes
	staging := requirement
	if staged && len(stagingItems) < len(opts.Items) {
		staging = estimateRestoreSize(rp, stagingItems)
		staging.archiveSizes = archiveSizes
		if staging.scope == "selected items" {
			staging.scope = "selected items that use staging"
		}
	}
	stage := PreflightCheck{ID: "space", Label: "Restore staging space", Status: "skip", Detail: "The selected Backup Items restore directly from deduplicated storage."}
	var stagePath string
	var stageFree int64
	if len(opts.Items) == 0 || staged {
		override, _ := r.db.GetSetting("staging_dir_override", docsmeta.DefaultFor("staging_dir_override"))
		path, source := tempdir.PreviewRestoreStaging(override)
		free, err := freeSpaceAt(path)
		if err == nil {
			stagePath, stageFree = path, free
		}
		stage = capacityCheck("space", "Restore staging space", path, source, free, err, staging)
		if rp.BackupType == "incremental" || rp.BackupType == "differential" {
			stage.Detail += " Earlier Backup Chain steps are also staged and are outside this estimate."
		}
	}
	if opts.Destination == "" {
		stage.Detail += " Original-location targets, including VM disk and NVRAM paths, are unchecked."
	}
	add(stage)

	if opts.Destination != "" {
		if opts.DestinationIsZFS {
			add(PreflightCheck{ID: "destination_space", Label: "Restore destination space", Status: "skip", Detail: "ZFS dataset target. Filesystem free space is unchecked."})
		} else {
			add(checkDestinationSpace(opts.Destination, stagePath, stageFree, staged, requirement, staging))
		}
	}

	if c, ok := r.checkContainerNetworks(ctx, dest, rp, opts); ok {
		add(c)
	}

	return PreflightResult{OK: !blocked, Checks: checks}
}

// checkStoredPoint reports whether the Destination can be read, still has the
// Restore Point, and can be decrypted. reachable is false when it cannot be read.
func (r *Runner) checkStoredPoint(ctx context.Context, dest db.StorageDestination, job db.Job, rp db.RestorePoint, opts PreflightRestoreOptions) (checks []PreflightCheck, reachable bool) {
	c := PreflightCheck{ID: "reachable", Label: "Storage reachable", Status: "fail"}
	adapter, err := deststore.Open(dest, destsupport.Restore)
	if err != nil {
		c.Detail = err.Error()
		return []PreflightCheck{c}, false
	}
	defer storage.CloseAdapter(adapter)

	// A restore only reads, so list the root rather than call TestConnection:
	// that proves write access, which a write-protected copy of the backups
	// does not give (#1005), and can create files or folders.
	if _, err := storage.ListContext(ctx, adapter, ""); err != nil {
		c.Detail = "cannot read the storage: " + err.Error()
		return []PreflightCheck{c}, false
	}
	c.Status, c.Detail = "ok", dest.Name
	return []PreflightCheck{c, checkRestorePointPresent(adapter, dest, rp), r.checkRestorable(ctx, adapter, job, rp, opts)}, true
}

// checkRestorePointPresent confirms the backup's data still exists on storage.
// For dedup destinations the data lives in the shared repo, so the repo config
// is the meaningful probe; otherwise the restore point's own directory must
// contain files.
func checkRestorePointPresent(adapter storage.Adapter, dest db.StorageDestination, rp db.RestorePoint) PreflightCheck {
	c := PreflightCheck{ID: "present", Label: "Backup present on storage"}
	if dest.DedupEnabled {
		if _, err := adapter.Stat(dedup.RepoRoot + "/repo.json"); err != nil {
			if storage.IsNotExist(err) {
				c.Status, c.Detail = "fail", "deduplication repository is missing"
			} else {
				c.Status, c.Detail = "warn", err.Error()
			}
			return c
		}
		c.Status, c.Detail = "ok", "deduplication repository found"
		return c
	}
	if rp.StoragePath == "" {
		c.Status, c.Detail = "skip", "no storage path recorded for this restore point"
		return c
	}
	files, err := adapter.List(rp.StoragePath)
	if err != nil {
		if storage.IsNotExist(err) {
			c.Status, c.Detail = "fail", "backup files were not found on storage"
		} else {
			c.Status, c.Detail = "warn", err.Error()
		}
		return c
	}
	if len(files) == 0 {
		c.Status, c.Detail = "fail", "the backup directory is empty"
		return c
	}
	c.Status, c.Detail = "ok", fmt.Sprintf("%d file%s", len(files), plural(len(files)))
	return c
}

// checkRestorable is the "decryptable" check for the selected items.
// Deduplicated items need the repository's key, whatever the Job's encryption
// setting; classic items need the passphrase their archives were encrypted
// with.
func (r *Runner) checkRestorable(ctx context.Context, adapter storage.Adapter, job db.Job, rp db.RestorePoint, opts PreflightRestoreOptions) PreflightCheck {
	deduplicated, classic := selectedStorageKinds(rp, opts.Items)
	if !deduplicated {
		return r.checkDecryptable(ctx, adapter, job, rp, opts)
	}
	c := r.checkRepositoryKey(ctx, adapter, opts.Passphrase)
	if c.Status == "ok" && classic {
		if archives := r.checkDecryptable(ctx, adapter, job, rp, opts); archives.Status != "skip" {
			return archives
		}
	}
	return c
}

// checkRepositoryKey tries the keys a restore would try, in the same order,
// without rebuilding the chunk index or writing anything.
func (r *Runner) checkRepositoryKey(ctx context.Context, adapter storage.Adapter, passphrase string) PreflightCheck {
	c := PreflightCheck{ID: "decryptable", Label: "Decryptable", Status: "fail"}
	byPassphrase, err := dedup.CheckUnlock(ctx, adapter, r.serverKey, passphrase, r.resolvePassphrase())
	switch {
	case err == nil && byPassphrase:
		c.Status, c.Detail = "ok", "the Backup Passphrase opens the deduplicated storage"
	case err == nil:
		c.Status, c.Detail = "ok", "this server's key opens the deduplicated storage"
	case errors.Is(err, dedup.ErrPassphraseRequired):
		c.Code = PreflightPassphraseRequired
	case errors.Is(err, dedup.ErrPassphraseMismatch):
		c.Code = PreflightPassphraseWrong
	case errors.Is(err, dedup.ErrNoPassphraseEscrow):
		c.Code = PreflightNoRecoveryCopy
	}
	if err != nil {
		if c.Detail = dedup.UnlockHint(err); c.Detail == "" {
			c.Detail = fmt.Sprintf("could not open the deduplicated storage: %v", err)
		}
	}
	return c
}

// selectedStorageKinds reports whether the selected items, or every item when
// none is named, include deduplicated and classic ones. A Restore Point can
// mix them.
func selectedStorageKinds(rp db.RestorePoint, names []string) (deduplicated, classic bool) {
	if len(names) == 0 {
		members, _ := rp.BackedUpItems()
		for name := range members {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		_, staged, _ := preflightStagingNeeds(rp, PreflightRestoreOptions{})
		return !staged, staged
	}
	for _, name := range names {
		// Unreadable manifest metadata still means a deduplicated item.
		if _, found, err := rp.ItemManifest(name); found || err != nil {
			deduplicated = true
		} else {
			classic = true
		}
	}
	return deduplicated, classic
}

// checkDecryptable says whether the supplied passphrase opens the classic
// archives a restore of rp reads. Only the stored files settle that: the Job's
// encryption setting and the current Backup Passphrase can both have changed
// since (#1038). It opens one small file of the oldest and of the newest
// encrypted Backup Chain step.
func (r *Runner) checkDecryptable(ctx context.Context, adapter storage.Adapter, job db.Job, rp db.RestorePoint, opts PreflightRestoreOptions) PreflightCheck {
	c := PreflightCheck{ID: "decryptable", Label: "Decryptable"}
	steps := []db.RestorePoint{rp}
	if rp.BackupType == "incremental" || rp.BackupType == "differential" {
		if chain, failure := walkRestoreChain(ctx, r.db, rp, 0); failure == nil && len(chain) > 0 {
			steps = chain
		}
	}
	var encrypted []db.RestorePoint
	known := false
	for _, step := range steps {
		isEncrypted, ok := r.stepEncrypted(ctx, adapter, step, opts.Items)
		known = known || ok
		if isEncrypted {
			encrypted = append(encrypted, step)
		}
	}
	if len(encrypted) == 0 && (known || job.Encryption != "age") {
		c.Status, c.Detail = "skip", "backup is not encrypted"
		return c
	}
	if opts.Passphrase == "" {
		c.Status, c.Code, c.Detail = "fail", PreflightPassphraseRequired, "this backup is encrypted — a passphrase is required"
		return c
	}
	if len(encrypted) == 0 {
		c.Status, c.Detail = "warn", "the backup's files could not be read to check the passphrase"
		return c
	}
	probes := encrypted[:1]
	if len(encrypted) > 1 {
		probes = []db.RestorePoint{encrypted[0], encrypted[len(encrypted)-1]}
	}
	opened := 0
	for _, step := range probes {
		err := r.probePassphrase(ctx, adapter, step, opts.Items, opts.Passphrase)
		switch {
		case err == nil:
			opened++
		case !crypto.IsWrongPassphrase(err):
			c.Status, c.Detail = "warn", fmt.Sprintf("the passphrase could not be checked: %v", err)
			return c
		}
	}
	switch opened {
	case len(probes):
		c.Status, c.Detail = "ok", "passphrase verified"
	case 0:
		c.Status, c.Code, c.Detail = "fail", PreflightPassphraseWrong, "passphrase does not match this backup; enter the Backup Passphrase that was set when it was made"
	default:
		c.Status, c.Code, c.Detail = "fail", PreflightPassphraseWrong, "passphrase opens only part of this Backup Chain; the Backup Passphrase was changed between its backups"
	}
	return c
}

// classicItemNames lists the items of step that a restore of names reads from
// classic archives.
func (r *Runner) classicItemNames(step db.RestorePoint, names []string) []string {
	members, complete := step.BackedUpItems()
	if len(names) == 0 && complete {
		for name := range members {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		items, _ := r.db.GetJobItems(step.JobID)
		for _, item := range items {
			names = append(names, item.ItemName)
		}
	}
	classic := make([]string, 0, len(names))
	for _, name := range names {
		if _, found, err := step.ItemManifest(name); !found && err == nil && rpContainsItem(step, name) {
			classic = append(classic, name)
		}
	}
	slices.Sort(classic)
	return classic
}

// stepEncrypted reports whether a Restore Point's classic archives are
// encrypted, from what it recorded or else from its stored files. ok is false
// when neither tells.
func (r *Runner) stepEncrypted(ctx context.Context, adapter storage.Adapter, step db.RestorePoint, names []string) (encrypted, ok bool) {
	if encrypted, ok = step.ArchivesEncrypted(); ok {
		return encrypted, true
	}
	for _, name := range r.classicItemNames(step, names) {
		files, err := storage.ListContext(ctx, adapter, filepath.Join(step.StoragePath, name))
		if err != nil {
			continue
		}
		for _, file := range files {
			ok = ok || !file.IsDir
			if !file.IsDir && strings.HasSuffix(file.Path, ".age") {
				return true, true
			}
		}
	}
	return false, ok
}

// probePassphrase opens the smallest encrypted file of a Restore Point's
// selected items. Reading its header is enough to tell a wrong passphrase.
func (r *Runner) probePassphrase(ctx context.Context, adapter storage.Adapter, step db.RestorePoint, names []string, passphrase string) error {
	for _, name := range r.classicItemNames(step, names) {
		files, err := storage.ListContext(ctx, adapter, filepath.Join(step.StoragePath, name))
		if err != nil {
			return fmt.Errorf("listing %s: %w", name, err)
		}
		files, _, err = selectRestoreObjects(files, step.ItemChecksums(name))
		if err != nil {
			return err
		}
		files = slices.DeleteFunc(files, func(f storage.FileInfo) bool { return !strings.HasSuffix(f.Path, ".age") })
		if len(files) == 0 {
			continue
		}
		smallest := slices.MinFunc(files, func(a, b storage.FileInfo) int { return cmp.Compare(a.Size, b.Size) })
		source, err := storage.ReadContext(ctx, adapter, smallest.Path)
		if err != nil {
			return fmt.Errorf("reading %s: %w", smallest.Path, err)
		}
		defer source.Close() //nolint:errcheck // read-only probe
		plain, err := crypto.DecryptReader(passphrase, source)
		if err != nil {
			return err
		}
		return plain.Close()
	}
	return errors.New("no encrypted file of this backup was found")
}

type restoreSizeEstimate struct {
	bytes        int64
	scope        string
	known        bool
	archiveSizes bool
}

// Classic VM and ZFS artifacts are staged before transport compression. Classic
// container, folder and plugin backups can record engine-compressed archives.
// Per-item manifests distinguish direct dedup restores in mixed restore points.
func preflightStagingNeeds(rp db.RestorePoint, opts PreflightRestoreOptions) (items []string, staged, archiveSizes bool) {
	if len(opts.Items) == 0 {
		return nil, !mayBeDeduplicated(rp), false
	}
	for _, item := range opts.Items {
		// An item with an invalid ID was a deduplicated one.
		if _, found, err := rp.ItemManifest(item); found || err != nil {
			continue
		}
		items = append(items, item)
		switch opts.ItemTypes[item] {
		case "container", "folder", "plugin":
			archiveSizes = true
		}
	}
	return items, len(items) > 0, archiveSizes
}

// mayBeDeduplicated reports whether a Restore Point has a deduplicated item, or
// a damaged record of one. Metadata that cannot be read at all, with no ID on
// the row, is restored as a classic point.
func mayBeDeduplicated(rp db.RestorePoint) bool {
	ids, err := rp.ManifestIDs()
	var fault *db.ManifestIDsError
	return len(ids.All()) > 0 || (errors.As(err, &fault) && !fault.Unreadable)
}

// checkManifestPreflight reports manifest IDs that cannot be read. It fails
// where the restore refuses the item, and warns where the restore still goes
// ahead and treats the point as a classic one.
func (r *Runner) checkManifestPreflight(ctx context.Context, rp db.RestorePoint, items []string) (PreflightCheck, bool) {
	c := PreflightCheck{ID: "metadata", Label: "Backup metadata readable", Status: "fail"}
	_, err := rp.ManifestIDs()
	if len(items) == 0 {
		if err != nil && mayBeDeduplicated(rp) {
			c.Detail = fmt.Sprintf("Vault cannot tell which deduplicated data this backup uses: %v", err)
			return c, true
		}
	} else if refused := r.itemsWithoutManifest(ctx, rp, items); len(refused) > 0 {
		c.Detail = fmt.Sprintf("Vault cannot tell which deduplicated data belongs to %s: the manifest ID in this backup, or in an earlier one it builds on, is invalid.", db.QuoteItemNames(refused))
		return c, true
	}
	var fault *db.ManifestIDsError
	if errors.As(err, &fault) && fault.Unreadable {
		c.Status = "warn"
		c.Detail = fmt.Sprintf("The metadata of this backup cannot be read, so Vault restores it as a classic backup and cannot check its files: %v", err)
		return c, true
	}
	return PreflightCheck{}, false
}

// itemsWithoutManifest returns the items that a restore of rp refuses because
// their manifest ID is invalid. A classic item is also refused when an earlier
// Backup Chain step has an invalid ID for it.
func (r *Runner) itemsWithoutManifest(ctx context.Context, rp db.RestorePoint, items []string) []string {
	var earlier []db.RestorePoint
	if rp.BackupType == "incremental" || rp.BackupType == "differential" {
		if chain, failure := walkRestoreChain(ctx, r.db, rp, 0); failure == nil && len(chain) > 0 {
			earlier = chain[:len(chain)-1]
		}
	}
	var refused []string
	for _, name := range items {
		_, chunked, err := rp.ItemManifest(name)
		if err == nil && !chunked && slices.ContainsFunc(earlier, func(step db.RestorePoint) bool {
			_, _, stepErr := step.ItemManifest(name)
			return stepErr != nil && rpContainsItem(step, name)
		}) {
			err = db.ErrInvalidItemManifest
		}
		if err != nil {
			refused = append(refused, name)
		}
	}
	return refused
}

func estimateRestoreSize(rp db.RestorePoint, items []string) restoreSizeEstimate {
	whole := restoreSizeEstimate{bytes: rp.SizeBytes, scope: "whole backup", known: rp.SizeBytes > 0}
	if len(items) == 0 {
		return whole
	}
	sizes, _ := rp.ItemSizes()
	seen := make(map[string]struct{}, len(items))
	var total int64
	for _, item := range items {
		if _, duplicate := seen[item]; duplicate {
			continue
		}
		size, known := sizes[item]
		if !known || size < 0 || size > math.MaxInt64-total {
			return whole
		}
		seen[item] = struct{}{}
		total += size
	}
	return restoreSizeEstimate{bytes: total, scope: "selected items", known: true}
}

// probeRestoreDestination walks up only when the requested path is missing.
// Permission and other probe errors must not be mistaken for available space
// on a parent filesystem.
func probeRestoreDestination(destination string) (string, int64, error) {
	path, validationErr := safepath.CheckCustomRestoreDestination(destination)
	if validationErr != nil {
		return destination, 0, validationErr
	}
	for {
		free, err := freeSpaceAt(path)
		parent := filepath.Dir(path)
		if !errors.Is(err, fs.ErrNotExist) || parent == path {
			return path, free, err
		}
		// Statfs also returns ENOENT for a dangling symlink. Its parent
		// filesystem doesn't describe where the restore would write.
		if _, lstatErr := safepath.LstatPinned(path); !errors.Is(lstatErr, fs.ErrNotExist) {
			return path, free, err
		}
		path = parent
	}
}

func checkDestinationSpace(destination, stagePath string, stageFree int64, includeStaging bool, estimate, staging restoreSizeEstimate) PreflightCheck {
	path, free, err := probeRestoreDestination(destination)
	var shared bool
	var deviceErr error
	if err == nil && includeStaging && stagePath != "" {
		shared, deviceErr = fsstat.SameFilesystem(stagePath, path)
	}
	if shared {
		free = min(free, stageFree)
		// Only classic items hold a staging allocation while restoring.
		if !estimate.known || !staging.known || staging.bytes > math.MaxInt64-estimate.bytes {
			estimate.known = false
		} else {
			estimate.bytes += staging.bytes
		}
	}
	check := capacityCheck("destination_space", "Restore destination space", path, "destination", free, err, estimate)
	if path != destination {
		check.Detail += fmt.Sprintf(" Probed the nearest existing ancestor for %s.", destination)
	}
	if shared {
		check.Detail += " Staging and the destination share this filesystem. The estimate includes the staged copy of items that use staging."
	}
	if deviceErr != nil {
		if check.Status == "ok" {
			check.Status = "skip"
		}
		check.Detail += " Could not determine whether staging shares this filesystem."
	}
	return check
}

func capacityCheck(id, label, path, source string, free int64, err error, estimate restoreSizeEstimate) PreflightCheck {
	c := PreflightCheck{ID: id, Label: label}
	requirement := "unknown"
	if estimate.known {
		requirement = humanBytes(estimate.bytes)
	}
	detail := fmt.Sprintf("Estimated space for the %s is %s.", estimate.scope, requirement)
	if estimate.archiveSizes {
		detail += " Expanded archive sizes are unavailable. Recorded sizes may understate required space."
	}
	if err != nil {
		c.Status, c.Detail = "skip", fmt.Sprintf("Could not determine free space at %s (%s). %s", path, source, detail)
		return c
	}
	c.Detail = fmt.Sprintf("%s free at %s (%s). %s", humanBytes(free), path, source, detail)
	switch {
	case !estimate.known || estimate.bytes <= 0:
		c.Status = "skip"
	case free < estimate.bytes:
		c.Status = "warn"
	case estimate.archiveSizes:
		c.Status = "skip"
	default:
		c.Status = "ok"
	}
	return c
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func humanBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}

// checkFlashPreflight is the pre-flight face of the boot-drive boundary. When
// the selection holds a Flash Drive Backup it reports, as a blocking check,
// whether the destination would overwrite the live boot drive; for any other
// folder it fails only when the restore would write over /boot, /boot/config
// or a folder that contains them. A whole-point restore of a point that
// records no item list checks the Job's items, as the restore itself does.
// It reports nothing when no item touches the boot drive.
func (r *Runner) checkFlashPreflight(ctx context.Context, rp db.RestorePoint, opts PreflightRestoreOptions) (PreflightCheck, bool) {
	names := opts.Items
	if len(names) == 0 {
		if members, known := rp.BackedUpItems(); known {
			for name := range members {
				names = append(names, name)
			}
		} else if items, err := r.db.GetJobItems(rp.JobID); err == nil {
			for _, it := range items {
				names = append(names, it.ItemName)
			}
		}
	}
	recorded := rp.RecordedItemTypes()
	destinations := RestoreDestinations(opts.Destination, names)
	c := PreflightCheck{ID: "boot_drive", Label: "Live boot drive protected"}
	found := false
	for _, name := range names {
		// The recorded type wins over the caller's, which only fills gaps.
		itemType := recorded[name]
		if itemType == "" {
			itemType = opts.ItemTypes[name]
		}
		_, isFlash, err := r.FlashRestorePoint(rp, name, itemType)
		if err != nil {
			c.Status, c.Detail = "fail", err.Error()
			return c, true
		}
		if !isFlash {
			if err := r.checkBootDriveRoot(ctx, rp, name, itemType, destinations[name]); err != nil {
				c.Status, c.Detail = "fail", name+": "+err.Error()
				return c, true
			}
			continue
		}
		found = true
		if err := checkFlashDestination(destinations[name]); err != nil {
			c.Status, c.Detail = "fail", name+": "+err.Error()
			return c, true
		}
	}
	if !found {
		return PreflightCheck{}, false
	}
	c.Status, c.Detail = "ok", "The Flash Drive Backup goes to a staging location, not the running boot drive."
	return c, true
}

// checkImageFormatPreflight blocks restores whose Restore Point or ancestor
// Backup Chain declares a container image format that this daemon does not
// support (#665, #876). It reports nothing when all recorded formats are
// supported so legacy archive and digest-only preflights stay concise.
func (r *Runner) checkImageFormatPreflight(rp db.RestorePoint, opts PreflightRestoreOptions) (PreflightCheck, bool) {
	steps := []db.RestorePoint{rp}
	if rp.BackupType == "incremental" || rp.BackupType == "differential" {
		if chain, failure := walkRestoreChain(context.Background(), r.db, rp, 0); failure == nil && len(chain) > 0 {
			steps = chain
		}
	}
	if len(opts.Items) == 0 {
		if err := checkChainImageFormatSupported(steps, ""); err != nil {
			return PreflightCheck{
				ID:     "image_format",
				Label:  "Container image format supported",
				Status: "fail",
				Detail: err.Error(),
			}, true
		}
		return PreflightCheck{}, false
	}
	for _, name := range opts.Items {
		if err := checkChainImageFormatSupported(steps, name); err != nil {
			return PreflightCheck{
				ID:     "image_format",
				Label:  "Container image format supported",
				Status: "fail",
				Detail: err.Error(),
			}, true
		}
	}
	return PreflightCheck{}, false
}

// checkChainPreflight blocks restoring a classic incremental or differential
// Restore Point whose Backup Chain is broken or missing its base Full Backup
// (for example, an imported incremental backup whose base full backup was not
// imported). Deduplicated points carry complete manifests and are unaffected.
func (r *Runner) checkChainPreflight(rp db.RestorePoint, opts PreflightRestoreOptions) (PreflightCheck, bool) {
	if rp.BackupType != "incremental" && rp.BackupType != "differential" {
		return PreflightCheck{}, false
	}
	if _, staged, _ := preflightStagingNeeds(rp, opts); !staged {
		return PreflightCheck{}, false
	}
	chain, failure := walkRestoreChain(context.Background(), r.db, rp, 0)
	if failure != nil {
		return PreflightCheck{
			ID:     "chain",
			Label:  "Backup chain complete",
			Status: "fail",
			Detail: fmt.Sprintf("cannot restore %s backup (restore point %d): %v", rp.BackupType, rp.ID, failure),
		}, true
	}
	if len(chain) == 0 || chain[0].BackupType != "full" {
		return PreflightCheck{
			ID:     "chain",
			Label:  "Backup chain complete",
			Status: "fail",
			Detail: fmt.Sprintf("cannot restore %s backup (restore point %d): missing base full backup in chain", rp.BackupType, rp.ID),
		}, true
	}
	return PreflightCheck{}, false
}
