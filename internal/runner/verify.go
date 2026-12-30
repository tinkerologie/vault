package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/bounded"
	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/deststore"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/storage"
)

// VerifyMode selects the verification strategy.
//
//   - VerifyModeQuick: storage HEAD on every recorded file in the restore
//     point's manifest. Reports any 404 / unexpected-size mismatch. Cheap
//     enough to schedule weekly.
//   - VerifyModeDeep: HEAD + full stream read + SHA-256 recompute against
//     the recorded checksum. Bandwidth-equivalent to one full restore.
//     Catches bit rot on cold storage.
type VerifyMode string

const (
	VerifyModeQuick VerifyMode = "quick"
	VerifyModeDeep  VerifyMode = "deep"
)

// IsValid reports whether m is a recognised verify mode.
func (m VerifyMode) IsValid() bool {
	return m == VerifyModeQuick || m == VerifyModeDeep
}

// VerifyResult is a per-file outcome from a verify run, surfaced to the
// caller via the verify_runs row's status / error_summary fields and to
// observers via the WebSocket stream.
type VerifyResult struct {
	Path     string // storage path relative to the storage destination root
	Expected string // expected SHA-256 (deep mode only)
	Actual   string // actual SHA-256  (deep mode only)
	Size     int64  // bytes read for this file (deep mode)
	Warning  string // non-empty when ciphertext verified cleanly but content is locked with a different passphrase
	Err      error  // non-nil on missing file, size mismatch, or checksum mismatch
}

// RunScheduledVerify is the scheduler-facing wrapper: given a job ID and a
// mode string, pick the job's most recent restore point and dispatch a
// verify run. Used as the VerifyRunner hook in the cron scheduler. Logs
// and silently no-ops when the job has no restore points yet (a freshly
// created job won't have run a backup).
func (r *Runner) RunScheduledVerify(jobID int64, mode string) {
	job, err := r.db.GetJob(jobID)
	if err != nil {
		log.Printf("runner: scheduled verify: cannot load job %d: %v", jobID, err)
		return
	}
	// Scheduled verification covers every Destination attached to the Job
	// (Primary + all Secondary Destinations, #803 / ADR 0014), verifying each
	// Destination's latest Restore Point independently.
	destIDs := job.AllStorageDestIDs()
	if len(destIDs) == 0 {
		log.Printf("runner: scheduled verify: job %d (%s) has no storage destinations, skipping", jobID, job.Name)
		return
	}
	var verifiedAny bool
	for _, destID := range destIDs {
		rp, rpErr := r.db.GetLastRestorePointForDest(jobID, destID)
		if rpErr != nil {
			continue
		}
		verifiedAny = true
		if dest, err := r.db.GetStorageDestination(destID); err == nil && !dest.Supports(destsupport.Verification) {
			msg := fmt.Sprintf("Scheduled Verification of %q skips %q: %v. Verify the backups there instead.", job.Name, dest.Name, dest.Check(destsupport.Verification))
			r.logActivity("info", "verify", msg, structuredDetails(map[string]any{"job_id": jobID, "storage_dest_id": destID}))
			continue
		}
		// #290: a deep verify streams and re-hashes every chunk, saturating the
		// destination's disk/network. If a backup is already running against the
		// same destination, starting one now turns that backup into an apparent
		// freeze from heavy contention. Defer the deep verify to its next
		// scheduled tick and surface why, rather than piling onto the destination.
		// Quick verify only issues HEADs, so it is cheap enough to let through.
		if VerifyMode(mode) == VerifyModeDeep {
			if active, cerr := r.db.CountRunningBackupsOnDestination(destID); cerr != nil {
				log.Printf("runner: scheduled verify: job %d (%s) dest %d: could not check for active backups, proceeding: %v", jobID, job.Name, destID, cerr)
			} else if active > 0 {
				msg := fmt.Sprintf("Deep verify for %q deferred: a backup is running on the same storage destination", job.Name)
				log.Printf("runner: scheduled verify: %s (dest=%d, active backups=%d); will retry at the next scheduled verify", msg, destID, active)
				r.logActivity("info", "verify", msg, structuredDetails(map[string]any{
					"job_id":          jobID,
					"storage_dest_id": destID,
					"active_backups":  active,
				}))
				continue
			}
		}
		id, vErr := r.RunVerify(rp, VerifyMode(mode))
		if vErr != nil {
			log.Printf("runner: scheduled verify: dispatch failed for job %d dest %d: %v", jobID, destID, vErr)
			continue
		}
		log.Printf("runner: scheduled verify queued for job %d (%s), dest=%d, mode=%s, verify_run_id=%d, restore_point_id=%d",
			jobID, job.Name, destID, mode, id, rp.ID)
	}
	if !verifiedAny {
		log.Printf("runner: scheduled verify: job %d (%s) has no restore points yet, skipping", jobID, job.Name)
	}
}

// RunVerify executes a verification of one restore point. It returns the
// new verify_run row's ID immediately and continues in a background goroutine
// so the API call is non-blocking. The Runner's job-mutex is NOT taken —
// verification runs concurrently with scheduled backups.
func (r *Runner) RunVerify(rp db.RestorePoint, mode VerifyMode) (int64, error) {
	return r.RunVerifyWithPassphrase(rp, mode, "")
}

// RunVerifyWithPassphrase executes a verification of one restore point using
// an optional caller-supplied passphrase to decrypt encrypted metadata such as
// digest-only container image_ref.json.age descriptors (#665), and to open a
// deduplicated Destination the Server Key does not match (#1012). When passphrase
// is empty, verification falls back to the host's configured passphrase and
// reports locked encrypted copies separately from damaged content.
func (r *Runner) RunVerifyWithPassphrase(rp db.RestorePoint, mode VerifyMode, passphrase string) (int64, error) {
	if !mode.IsValid() {
		return 0, fmt.Errorf("invalid verify mode %q (want %q or %q)", mode, VerifyModeQuick, VerifyModeDeep)
	}
	job, err := r.db.GetJob(rp.JobID)
	if err != nil {
		return 0, fmt.Errorf("loading job for restore point %d: %w", rp.ID, err)
	}
	destID := db.EffectiveStorageDestID(rp, job)
	dest, err := r.db.GetStorageDestination(destID)
	if err != nil {
		return 0, fmt.Errorf("loading storage destination %d: %w", destID, err)
	}
	if err := dest.Check(destsupport.Verification); err != nil {
		return 0, err
	}
	if !r.tryMarkStart() {
		return 0, ErrRunnerDraining
	}
	id, err := r.db.CreateVerifyRun(rp.ID, string(mode))
	if err != nil {
		r.markFinish()
		return 0, err
	}
	go func() {
		defer r.markFinish()
		ctx, cancel := r.verifyContext()
		defer cancel()
		r.runVerifyLoop(ctx, id, rp, mode, dest, passphrase)
	}()
	return id, nil
}

// runVerifyLoop is the actual work goroutine. Updates the verify_runs row
// incrementally; broadcasts WebSocket progress for the UI.
//
// Deduplicated items have no files of their own on storage, just a manifest and
// chunks in packs; classic items have files with recorded checksums. A Restore
// Point can hold both, for example a folder and a virtual machine on a
// Deduplicated Destination, and passes only when every item was checked (#1080).
func (r *Runner) runVerifyLoop(ctx context.Context, verifyID int64, rp db.RestorePoint, mode VerifyMode, dest db.StorageDestination, explicitPassphrase string) {
	ids, err := rp.ManifestIDs()
	if err != nil {
		r.finishVerify(verifyID, "failed", r.unreadableManifestIDs(rp, err))
		return
	}
	adapter, err := deststore.Open(dest, destsupport.Verification)
	if err != nil {
		r.finishVerify(verifyID, "failed", fmt.Sprintf("storage adapter: %v", err))
		return
	}
	defer storage.CloseAdapter(adapter)
	expected, err := expectedChecksums(rp)
	if err != nil {
		r.finishVerify(verifyID, "failed", fmt.Sprintf("parsing recorded checksums: %v", err))
		return
	}

	v := &verification{r: r, id: verifyID, rp: rp, mode: mode, adapter: adapter, passphrase: explicitPassphrase}
	var checks []func(context.Context)
	tops := ids.All()
	if len(tops) > 0 {
		// Only classic items have checksums, so any there make the point mixed.
		v.noteUncheckableItems()
		mixed := len(expected) > 0 || len(v.failures) > 0
		check, err := v.prepareDedup(ctx, tops, dest)
		switch {
		case err != nil && errors.Is(err, ctx.Err()):
			r.finishVerifyCancelled(verifyID, 0, 0, 0)
			return
		case err != nil && !mixed:
			r.finishVerify(verifyID, "failed", err.Error())
			return
		case err != nil:
			v.fail("%v", err) // the classic items can still be checked
		default:
			checks = append(checks, check)
		}
	} else if len(expected) == 0 {
		r.finishVerify(verifyID, "failed", "no recorded file checksums in restore point metadata (was this backup created with verify_backup enabled?)")
		return
	}
	if len(expected) > 0 {
		checks = append(checks, v.prepareClassic(expected))
	}

	r.broadcast(map[string]any{
		"type":             "verify_started",
		"verify_run_id":    verifyID,
		"restore_point_id": rp.ID,
		"mode":             string(mode),
		"files_total":      v.total,
	})
	for _, check := range checks {
		check(ctx)
		if ctx.Err() != nil {
			r.finishVerifyCancelled(verifyID, v.checked, v.failed, v.bytesRead)
			return
		}
	}
	v.finish()
}

// verification is one run over a Restore Point. Its counts cover the classic
// and the deduplicated items together.
type verification struct {
	r          *Runner
	id         int64
	rp         db.RestorePoint
	mode       VerifyMode
	adapter    storage.Adapter
	passphrase string // supplied by the caller, or empty

	total, checked, failed int
	bytesRead              int64
	failures, warnings     []string
}

func (v *verification) fail(format string, args ...any) {
	v.failed++
	v.failures = append(v.failures, fmt.Sprintf(format, args...))
}

// saveProgress stores the counts reached so far.
func (v *verification) saveProgress() {
	if err := v.r.db.UpdateVerifyRunProgress(v.id, v.checked, v.failed, v.bytesRead); err != nil {
		log.Printf("runner: verify progress update failed for run %d: %v", v.id, err)
	}
}

// emitProgress stores the counts and tells the UI.
func (v *verification) emitProgress() {
	v.saveProgress()
	v.r.broadcast(map[string]any{
		"type":          "verify_progress",
		"verify_run_id": v.id,
		"files_checked": v.checked,
		"files_total":   v.total,
		"files_failed":  v.failed,
		"bytes_read":    v.bytesRead,
	})
}

func (v *verification) finish() {
	v.saveProgress()
	status := "passed"
	if v.failed > 0 {
		status = "failed"
	}
	v.r.finishVerifyWithWarnings(v.id, status, strings.Join(v.failures, "\n"), strings.Join(v.warnings, "\n"))
	completeEvent := map[string]any{
		"type":          "verify_complete",
		"verify_run_id": v.id,
		"status":        status,
		"files_checked": v.checked,
		"files_failed":  v.failed,
		"bytes_read":    v.bytesRead,
	}
	if len(v.warnings) > 0 {
		completeEvent["warnings"] = v.warnings
	}
	v.r.broadcast(completeEvent)
}

// noteUncheckableItems fails the items of a Restore Point with deduplicated
// items that have neither a manifest nor a checksum, because a pass must mean
// that every item was checked. An item that an older import only may hold gets
// a warning instead.
func (v *verification) noteUncheckableItems() {
	unchecked := func(name string) bool { return len(v.rp.ItemChecksums(name)) == 0 }
	items, complete := v.rp.BackedUpItems()
	for _, name := range slices.Sorted(maps.Keys(items)) {
		if _, chunked, err := v.rp.ItemManifest(name); err != nil {
			v.fail("%s: %v", name, err)
		} else if !chunked && unchecked(name) {
			v.fail("%s: no recorded file checksums (was this backup created with verify_backup enabled?)", name)
		}
	}
	if complete || len(items) == 0 {
		return
	}
	for _, name := range slices.Sorted(maps.Keys(v.rp.RecordedItemTypes())) {
		if _, known := items[name]; !known && unchecked(name) {
			v.warnings = append(v.warnings, fmt.Sprintf("%s: not checked, because the imported backup does not record whether it holds this item, and has no checksums for it", name))
		}
	}
}

// prepareClassic checks what is recorded about the classic items and returns
// the check of their files.
func (v *verification) prepareClassic(expected map[string]recordedChecksum) func(context.Context) {
	r, rp := v.r, v.rp
	v.total += len(expected)
	if badItem, badFormat, fmtErr := rp.ValidateImageFormats(""); fmtErr != nil {
		if badItem == "" {
			v.fail("malformed item_image_formats metadata (%s) — upgrade Vault to verify this restore point", badFormat)
		} else {
			v.fail("%s: unsupported container image format %q — upgrade Vault to verify this restore point", badItem, badFormat)
		}
	}
	recordedDigests := rp.ItemImageDigests()
	digestRefItems := map[string]string{}
	for itemName, format := range rp.ItemImageFormats() {
		if format != db.ImageFormatDigest {
			continue
		}
		plainKey := path.Join(itemName, engine.ContainerImageRefFile)
		ageKey := path.Join(itemName, engine.ContainerImageRefFile+".age")
		_, hasPlain := expected[plainKey]
		_, hasAge := expected[ageKey]
		switch {
		case hasPlain && hasAge:
			v.fail("%s: ambiguous %s (both plaintext and encrypted checksums present)", itemName, engine.ContainerImageRefFile)
		case hasPlain:
			digestRefItems[plainKey] = itemName
		case hasAge:
			digestRefItems[ageKey] = itemName
		default:
			v.fail("%s/%s: missing recorded checksum for digest-only container", itemName, engine.ContainerImageRefFile)
		}
	}
	var (
		passphrase   string
		explicitPass = v.passphrase != ""
	)
	if len(digestRefItems) > 0 {
		if explicitPass {
			passphrase = v.passphrase
		} else {
			passphrase = r.resolvePassphrase()
		}
	}

	return func(ctx context.Context) {
		for storageRelPath, want := range expected {
			if ctx.Err() != nil {
				return
			}
			fullPath := path.Join(rp.StoragePath, storageRelPath)
			var result VerifyResult
			if itemName, isDigestRef := digestRefItems[storageRelPath]; isDigestRef {
				result = r.verifyDigestImageRefFile(ctx, v.adapter, fullPath, want, recordedDigests[itemName], passphrase, explicitPass)
			} else {
				result = r.verifyOneFile(ctx, v.adapter, fullPath, want, v.mode)
			}
			v.bytesRead += result.Size
			if ctx.Err() != nil {
				return
			}
			v.checked++
			if result.Err != nil {
				v.fail("%s: %v", fullPath, result.Err)
			} else if result.Warning != "" {
				v.warnings = append(v.warnings, fmt.Sprintf("%s: %s", fullPath, result.Warning))
				log.Printf("runner: verify run %d warning for %s: %s", v.id, fullPath, result.Warning)
			}
			if v.checked%5 == 0 || result.Err != nil {
				v.emitProgress()
			}
		}
	}
}

// prepareDedup finds what the deduplicated items consist of and returns the
// check of it. The error is ctx's own when it was cancelled. Quick mode reads the
// manifest, collects the unique set of pack files referenced by every chunk,
// and Stats each pack (no decryption, cheap). Deep mode batch-locates every
// chunk in the closure, streams each referenced pack sequentially once,
// AEAD-decrypts each target chunk, and recomputes its content ID to detect bit
// rot or tampering on the pack store.
//
// Progress events use the same `verify_progress` / `verify_complete` shape
// as the classic loop so the WebSocket UI consumer needs no branching.
// `files_checked` reflects packs verified in quick mode and chunks verified
// in deep mode (chunk granularity is the natural unit for dedup stats).
func (v *verification) prepareDedup(ctx context.Context, tops []db.ManifestID, dest db.StorageDestination) (func(context.Context), error) {
	repo, err := v.r.openExistingDedupRepoContext(ctx, v.adapter, dest, v.passphrase)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, dedupOpenError(err)
	}

	// Collect every top-level manifest for this restore point (one per item
	// for multi-item jobs) and expand the closure through container-volume
	// sub-manifests so deep verify re-hashes the actual file data — not just
	// the manifest pointers. allChunks therefore covers manifest chunks AND
	// leaf data chunks, exactly what a restore would read.
	manifests := make([]dedup.ID, len(tops))
	for i, id := range tops {
		manifests[i] = id
	}
	manifestChunks, dataChunks, err := engine.WalkManifestClosure(repo, manifests)
	if err != nil {
		return nil, fmt.Errorf("walking manifest closure: %w", err)
	}
	allChunks := slices.Concat(manifestChunks, dataChunks)

	// The total is what the UI shows as the denominator on the progress bar.
	// Quick = unique pack count; Deep = total chunks across the closure.
	var quickPacks map[string]struct{}
	switch v.mode {
	case VerifyModeQuick:
		locs, locErr := repo.LocateBatchForVerify(ctx, allChunks)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if locErr != nil {
			return nil, fmt.Errorf("locate chunks: %w", locErr)
		}
		quickPacks = make(map[string]struct{})
		for _, cid := range allChunks {
			loc, ok := locs[cid]
			if !ok {
				v.fail("locate chunk %x: %v", cid[:8], sql.ErrNoRows)
				continue
			}
			quickPacks[loc.PackPath] = struct{}{}
		}
		v.total += len(quickPacks)
	case VerifyModeDeep:
		v.total += len(allChunks)
	default:
		return nil, fmt.Errorf("unknown verify mode: %s", v.mode)
	}

	return func(ctx context.Context) {
		switch v.mode {
		case VerifyModeQuick:
			for p := range quickPacks {
				if ctx.Err() != nil {
					break
				}
				if _, statErr := v.adapter.Stat(p); statErr != nil {
					v.fail("stat pack %s: %v", p, statErr)
					continue
				}
				v.checked++
				if v.checked%5 == 0 || v.failed > 0 {
					v.emitProgress()
				}
			}

		case VerifyModeDeep:
			// Batch-locate all chunks in the closure, group by pack sorted by
			// offset, and stream each pack sequentially once. FailFast is false
			// so we report every missing or corrupt chunk across the closure.
			_, verifyErr := repo.VerifyChunks(ctx, allChunks, dedup.VerifyOptions{
				FailFast: false,
				OnChunkVerified: func(_ dedup.ID, plaintextBytes int64, _ int64) {
					v.bytesRead += plaintextBytes
					v.checked++
					if v.checked%50 == 0 {
						v.emitProgress()
					}
				},
				OnFailure: func(cid dedup.ID, err error) {
					v.fail("chunk %x: %v", cid[:8], err)
				},
			})
			if verifyErr != nil && ctx.Err() == nil {
				v.fail("verify chunks: %v", verifyErr)
			}
		}

		// Final progress flush so the row's counters match the totals we report.
		v.emitProgress()
	}, nil
}

// verifyCancelledSummary is recorded on a verify run stopped by shutdown.
const verifyCancelledSummary = "verification stopped because Vault is shutting down"

// verifyContext returns a context that is cancelled when the Runner starts
// draining, so a long verification stops at shutdown instead of holding
// Drain open until its deadline (#752).
func (r *Runner) verifyContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	if r.drainStarted == nil {
		return ctx, cancel
	}
	go func() {
		select {
		case <-r.drainStarted:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// finishVerifyCancelled records a verify run stopped part-way as cancelled
// and tells the UI, keeping the counts reached so far.
func (r *Runner) finishVerifyCancelled(verifyID int64, filesChecked, filesFailed int, bytesRead int64) {
	if err := r.db.UpdateVerifyRunProgress(verifyID, filesChecked, filesFailed, bytesRead); err != nil {
		log.Printf("runner: verify progress update failed for run %d: %v", verifyID, err)
	}
	r.finishVerify(verifyID, "cancelled", verifyCancelledSummary)
	r.broadcast(map[string]any{
		"type":          "verify_complete",
		"verify_run_id": verifyID,
		"status":        "cancelled",
		"files_checked": filesChecked,
		"files_failed":  filesFailed,
		"bytes_read":    bytesRead,
	})
}

// verifyOneFile applies the configured mode to a single file. Quick =
// adapter.Stat + size compare; Deep = adapter.Read + streaming SHA-256.
func (r *Runner) verifyOneFile(ctx context.Context, adapter storage.Adapter, storagePath string, want recordedChecksum, mode VerifyMode) VerifyResult {
	info, err := adapter.Stat(storagePath)
	if err != nil {
		return VerifyResult{Path: storagePath, Err: fmt.Errorf("stat: %w", err)}
	}
	if want.Size > 0 && info.Size != want.Size {
		return VerifyResult{Path: storagePath, Size: 0, Err: fmt.Errorf("size mismatch: storage=%d, recorded=%d", info.Size, want.Size)}
	}
	if mode == VerifyModeQuick {
		// Quick mode performs no data transfer — Size: 0 ensures
		// the run row's bytes_read reflects what was actually read
		// from storage (zero for quick, full size for deep).
		return VerifyResult{Path: storagePath, Size: 0}
	}

	rc, err := storage.ReadContext(ctx, adapter, storagePath)
	if err != nil {
		return VerifyResult{Path: storagePath, Err: fmt.Errorf("read: %w", err)}
	}
	defer rc.Close()
	hasher := sha256.New()
	n, copyErr := io.Copy(hasher, &verifyCtxReader{ctx: ctx, r: rc})
	if copyErr != nil {
		return VerifyResult{Path: storagePath, Size: n, Err: fmt.Errorf("stream: %w", copyErr)}
	}
	actual := hex.EncodeToString(hasher.Sum(nil))
	if want.SHA256 != "" && actual != want.SHA256 {
		return VerifyResult{
			Path:     storagePath,
			Expected: want.SHA256,
			Actual:   actual,
			Size:     n,
			Err:      errors.New("checksum mismatch"),
		}
	}
	return VerifyResult{Path: storagePath, Expected: want.SHA256, Actual: actual, Size: n}
}

const (
	maxEncryptedImageRefBytes = 2 * engine.MaxContainerImageRefBytes
	ageHeaderPrefix           = "age-encryption.org/v1\n"
	lockedImageRefWarning     = "locked: encrypted with a different passphrase; ciphertext integrity verified (supply a passphrase to verify decrypted image_ref.json)"
)

// verifyDigestImageRefFile validates a classic digest-only container's
// image_ref.json (or image_ref.json.age) strictly offline: checks presence
// and size, reads bounded bytes, verifies SHA-256 against the recorded
// checksum, validates recorded canonical digest metadata, decrypts when .age,
// validates JSON structure and canonical sha256 digest via
// engine.ParseContainerImageRef, and confirms consistency with the Restore
// Point's recorded item_image_digests entry (#877, #665).
//
// When an intact .age descriptor is verified without an explicit passphrase
// and cannot be unlocked by the host's current global passphrase (e.g., an
// encrypted replica, imported backup, or key-rotated backup), ciphertext
// integrity, age header framing, and recorded digest metadata are verified and
// a locked Warning is returned instead of reporting the backup as damaged.
func (r *Runner) verifyDigestImageRefFile(ctx context.Context, adapter storage.Adapter, storagePath string, want recordedChecksum, recordedDigest, passphrase string, explicitPassphrase bool) VerifyResult {
	info, err := adapter.Stat(storagePath)
	if err != nil {
		return VerifyResult{Path: storagePath, Err: fmt.Errorf("stat: %w", err)}
	}
	if want.Size > 0 && info.Size != want.Size {
		return VerifyResult{Path: storagePath, Err: fmt.Errorf("size mismatch: storage=%d, recorded=%d", info.Size, want.Size)}
	}
	if info.Size <= 0 {
		return VerifyResult{Path: storagePath, Err: fmt.Errorf("%s is empty", path.Base(storagePath))}
	}
	if info.Size > maxEncryptedImageRefBytes {
		return VerifyResult{Path: storagePath, Err: fmt.Errorf("%s exceeds %d-byte limit", path.Base(storagePath), maxEncryptedImageRefBytes)}
	}
	rc, err := storage.ReadContext(ctx, adapter, storagePath)
	if err != nil {
		return VerifyResult{Path: storagePath, Err: fmt.Errorf("read: %w", err)}
	}
	raw, readErr := io.ReadAll(io.LimitReader(&verifyCtxReader{ctx: ctx, r: rc}, maxEncryptedImageRefBytes+1))
	_ = rc.Close()
	if readErr != nil {
		return VerifyResult{Path: storagePath, Size: int64(len(raw)), Err: fmt.Errorf("stream: %w", readErr)}
	}
	if len(raw) > maxEncryptedImageRefBytes {
		return VerifyResult{Path: storagePath, Size: int64(len(raw)), Err: fmt.Errorf("%s exceeds %d-byte limit", path.Base(storagePath), maxEncryptedImageRefBytes)}
	}
	sum := sha256.Sum256(raw)
	actual := hex.EncodeToString(sum[:])
	if want.SHA256 != "" && actual != want.SHA256 {
		return VerifyResult{
			Path:     storagePath,
			Expected: want.SHA256,
			Actual:   actual,
			Size:     int64(len(raw)),
			Err:      errors.New("checksum mismatch"),
		}
	}
	if recordedDigest == "" {
		return VerifyResult{Path: storagePath, Expected: want.SHA256, Actual: actual, Size: int64(len(raw)), Err: errors.New("missing recorded image digest metadata for digest-only container")}
	}
	canonicalRecorded, err := engine.ParseCanonicalSHA256Digest(recordedDigest)
	if err != nil {
		return VerifyResult{Path: storagePath, Expected: want.SHA256, Actual: actual, Size: int64(len(raw)), Err: fmt.Errorf("invalid recorded image digest metadata: %w", err)}
	}
	baseName := path.Base(storagePath)
	isEncrypted := strings.HasSuffix(baseName, ".age")
	if isEncrypted {
		if !bytes.HasPrefix(raw, []byte(ageHeaderPrefix)) {
			return VerifyResult{
				Path:     storagePath,
				Expected: want.SHA256,
				Actual:   actual,
				Size:     int64(len(raw)),
				Err:      fmt.Errorf("%s does not have a valid age header", baseName),
			}
		}
		if !explicitPassphrase && passphrase == "" {
			return VerifyResult{
				Path:     storagePath,
				Expected: want.SHA256,
				Actual:   actual,
				Size:     int64(len(raw)),
				Warning:  lockedImageRefWarning,
			}
		}
	}
	ref, err := parseStoredImageRefBytes(baseName, raw, passphrase)
	if err != nil {
		if isEncrypted && !explicitPassphrase && crypto.IsWrongPassphrase(err) {
			return VerifyResult{
				Path:     storagePath,
				Expected: want.SHA256,
				Actual:   actual,
				Size:     int64(len(raw)),
				Warning:  lockedImageRefWarning,
			}
		}
		return VerifyResult{Path: storagePath, Expected: want.SHA256, Actual: actual, Size: int64(len(raw)), Err: err}
	}
	if ref.Digest != canonicalRecorded {
		return VerifyResult{Path: storagePath, Expected: want.SHA256, Actual: actual, Size: int64(len(raw)), Err: fmt.Errorf("image_ref.json digest %q does not match recorded digest %q", ref.Digest, canonicalRecorded)}
	}
	return VerifyResult{Path: storagePath, Expected: want.SHA256, Actual: actual, Size: int64(len(raw))}
}

// VerifyUploadedImageRefBytes validates a read-back image_ref.json (or
// image_ref.json.age) payload strictly offline for post-backup verification
// (#877). Non-image_ref files are a no-op.
func VerifyUploadedImageRefBytes(fileName string, raw []byte, passphrase string) error {
	if localRestoreName(path.Base(fileName)) != engine.ContainerImageRefFile {
		return nil
	}
	_, err := parseStoredImageRefBytes(path.Base(fileName), raw, passphrase)
	return err
}

func parseStoredImageRefBytes(baseName string, raw []byte, passphrase string) (engine.ContainerImageRef, error) {
	plainReader, closePlain, _, err := OpenStoredStream(bytes.NewReader(raw), baseName, passphrase)
	if err != nil {
		return engine.ContainerImageRef{}, fmt.Errorf("opening %s: %w", baseName, err)
	}
	plaintext, readErr := bounded.ReadAll(plainReader, engine.MaxContainerImageRefBytes)
	_ = closePlain()
	if readErr != nil {
		return engine.ContainerImageRef{}, fmt.Errorf("reading %s: %w", baseName, readErr)
	}
	ref, err := engine.ParseContainerImageRef(plaintext)
	if err != nil {
		return engine.ContainerImageRef{}, fmt.Errorf("validating %s: %w", engine.ContainerImageRefFile, err)
	}
	return ref, nil
}

// verifyCtxReader stops a verification read between buffers once ctx is
// cancelled, so one large file cannot hold shutdown open (#752).
type verifyCtxReader struct {
	ctx context.Context
	r   io.Reader
}

func (v *verifyCtxReader) Read(p []byte) (int, error) {
	if err := v.ctx.Err(); err != nil {
		return 0, err
	}
	return v.r.Read(p)
}

func (r *Runner) finishVerify(verifyID int64, status, errorSummary string) {
	r.finishVerifyWithWarnings(verifyID, status, errorSummary, "")
}

func (r *Runner) finishVerifyWithWarnings(verifyID int64, status, errorSummary, warnings string) {
	if err := r.db.FinishVerifyRunWithWarnings(verifyID, status, errorSummary, warnings); err != nil {
		log.Printf("runner: failed to mark verify run %d as %s: %v", verifyID, status, err)
	}
}

// unreadableManifestIDs is the summary of a Verification that stops because a
// manifest ID cannot be read. A pass must mean that every item was checked.
// When the fault is not in one item's entry, it names the items of the Job.
func (r *Runner) unreadableManifestIDs(rp db.RestorePoint, err error) string {
	var fault *db.ManifestIDsError
	if errors.As(err, &fault) && len(fault.Items) > 0 {
		return fmt.Sprintf("cannot check every item: %v", err)
	}
	items, itemsErr := r.db.GetJobItems(rp.JobID)
	if itemsErr != nil {
		log.Printf("runner: list items of job %d: %v", rp.JobID, itemsErr)
	}
	names := make([]string, len(items))
	for i, item := range items {
		names[i] = item.ItemName
	}
	if len(names) == 0 {
		return fmt.Sprintf("cannot check the items of this restore point: %v", err)
	}
	return fmt.Sprintf("cannot check %s: %v", db.QuoteItemNames(names), err)
}

// recordedChecksum holds what we know about a file from the restore point's
// manifest. Size may be 0 if the manifest didn't record it (older backups).
type recordedChecksum struct {
	SHA256 string
	Size   int64
}

// expectedChecksums returns the recorded checksum of every stored file, keyed
// by the path below the Restore Point (e.g. "ItemName/data.tar.zst"). No release
// has recorded file sizes, so Size is 0 and the size check is skipped.
func expectedChecksums(rp db.RestorePoint) (map[string]recordedChecksum, error) {
	checksums, err := rp.Checksums()
	if err != nil {
		return nil, err
	}
	out := make(map[string]recordedChecksum)
	for itemName, files := range checksums {
		for fileName, hexHash := range files {
			out[path.Join(itemName, fileName)] = recordedChecksum{SHA256: hexHash}
		}
	}
	return out, nil
}

// Re-export the started-time placeholder so handler callers can supply a
// reasonable value when they need to construct a VerifyRun-like response
// before the row exists. Unused today but kept for future scheduler hooks.
var _ = time.Now
