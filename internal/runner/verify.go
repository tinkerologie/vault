package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"path"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/bounded"
	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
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
// Dedup restore points (rp.ManifestID populated) take an entirely different
// path: there are no per-file tarballs on storage, just a manifest plus a
// pack of chunks. The dedup branch is in runVerifyLoopDedup; the classic
// per-file flow below is unchanged.
func (r *Runner) runVerifyLoop(ctx context.Context, verifyID int64, rp db.RestorePoint, mode VerifyMode, dest db.StorageDestination, explicitPassphrase string) {
	// A dedup restore point is identified by either the single-item
	// manifest_id shortcut OR per-item IDs in metadata.item_manifests
	// (multi-item jobs). The classic per-file path below has neither and
	// relies on metadata.checksums instead.
	if len(restorePointTopManifestIDs(rp)) > 0 {
		r.runVerifyLoopDedup(ctx, verifyID, rp, mode, dest, explicitPassphrase)
		return
	}
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		r.finishVerify(verifyID, "failed", fmt.Sprintf("storage adapter: %v", err))
		return
	}
	defer storage.CloseAdapter(adapter)

	expected, err := parseRestorePointChecksums(rp.Metadata)
	if err != nil {
		r.finishVerify(verifyID, "failed", fmt.Sprintf("parsing recorded checksums: %v", err))
		return
	}
	if len(expected) == 0 {
		r.finishVerify(verifyID, "failed", "no recorded file checksums in restore point metadata (was this backup created with verify_backup enabled?)")
		return
	}

	r.broadcast(map[string]any{
		"type":             "verify_started",
		"verify_run_id":    verifyID,
		"restore_point_id": rp.ID,
		"mode":             string(mode),
		"files_total":      len(expected),
	})

	var (
		filesChecked int
		filesFailed  int
		bytesRead    int64
		failures     []string
		warnings     []string
	)
	if badItem, badFormat, fmtErr := rp.ValidateImageFormats(""); fmtErr != nil {
		filesFailed++
		if badItem == "" {
			failures = append(failures, fmt.Sprintf("malformed item_image_formats metadata (%s) — upgrade Vault to verify this restore point", badFormat))
		} else {
			failures = append(failures, fmt.Sprintf("%s: unsupported container image format %q — upgrade Vault to verify this restore point", badItem, badFormat))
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
			filesFailed++
			failures = append(failures, fmt.Sprintf("%s: ambiguous %s (both plaintext and encrypted checksums present)", itemName, engine.ContainerImageRefFile))
		case hasPlain:
			digestRefItems[plainKey] = itemName
		case hasAge:
			digestRefItems[ageKey] = itemName
		default:
			filesFailed++
			failures = append(failures, fmt.Sprintf("%s/%s: missing recorded checksum for digest-only container", itemName, engine.ContainerImageRefFile))
		}
	}
	var (
		passphrase   string
		explicitPass = explicitPassphrase != ""
	)
	if len(digestRefItems) > 0 {
		if explicitPass {
			passphrase = explicitPassphrase
		} else {
			passphrase = r.resolvePassphrase()
		}
	}

	for storageRelPath, want := range expected {
		if ctx.Err() != nil {
			r.finishVerifyCancelled(verifyID, filesChecked, filesFailed, bytesRead)
			return
		}
		fullPath := path.Join(rp.StoragePath, storageRelPath)
		var result VerifyResult
		if itemName, isDigestRef := digestRefItems[storageRelPath]; isDigestRef {
			result = r.verifyDigestImageRefFile(ctx, adapter, fullPath, want, recordedDigests[itemName], passphrase, explicitPass)
		} else {
			result = r.verifyOneFile(ctx, adapter, fullPath, want, mode)
		}
		if ctx.Err() != nil {
			r.finishVerifyCancelled(verifyID, filesChecked, filesFailed, bytesRead+result.Size)
			return
		}
		filesChecked++
		bytesRead += result.Size
		if result.Err != nil {
			filesFailed++
			failures = append(failures, fmt.Sprintf("%s: %v", fullPath, result.Err))
		} else if result.Warning != "" {
			warnings = append(warnings, fmt.Sprintf("%s: %s", fullPath, result.Warning))
			log.Printf("runner: verify run %d warning for %s: %s", verifyID, fullPath, result.Warning)
		}
		if filesChecked%5 == 0 || result.Err != nil {
			if err := r.db.UpdateVerifyRunProgress(verifyID, filesChecked, filesFailed, bytesRead); err != nil {
				log.Printf("runner: verify progress update failed for run %d: %v", verifyID, err)
			}
			r.broadcast(map[string]any{
				"type":          "verify_progress",
				"verify_run_id": verifyID,
				"files_checked": filesChecked,
				"files_total":   len(expected),
				"files_failed":  filesFailed,
				"bytes_read":    bytesRead,
			})
		}
	}

	// Final progress flush.
	if err := r.db.UpdateVerifyRunProgress(verifyID, filesChecked, filesFailed, bytesRead); err != nil {
		log.Printf("runner: verify final progress update failed for run %d: %v", verifyID, err)
	}

	status := "passed"
	summary := ""
	if filesFailed > 0 {
		status = "failed"
		summary = strings.Join(failures, "\n")
	}
	r.finishVerifyWithWarnings(verifyID, status, summary, strings.Join(warnings, "\n"))
	completeEvent := map[string]any{
		"type":          "verify_complete",
		"verify_run_id": verifyID,
		"status":        status,
		"files_checked": filesChecked,
		"files_failed":  filesFailed,
		"bytes_read":    bytesRead,
	}
	if len(warnings) > 0 {
		completeEvent["warnings"] = warnings
	}
	r.broadcast(completeEvent)
}

// runVerifyLoopDedup verifies a dedup restore point. Quick mode reads the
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
func (r *Runner) runVerifyLoopDedup(ctx context.Context, verifyID int64, rp db.RestorePoint, mode VerifyMode, dest db.StorageDestination, explicitPassphrase string) {
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		r.finishVerify(verifyID, "failed", fmt.Sprintf("storage adapter: %v", err))
		return
	}
	defer storage.CloseAdapter(adapter)

	repo, err := r.openExistingDedupRepoContext(ctx, adapter, dest, explicitPassphrase)
	if ctx.Err() != nil {
		r.finishVerifyCancelled(verifyID, 0, 0, 0)
		return
	}
	if err != nil {
		r.finishVerify(verifyID, "failed", dedupOpenError(err).Error())
		return
	}

	// Collect every top-level manifest for this restore point (one per item
	// for multi-item jobs) and expand the closure through container-volume
	// sub-manifests so deep verify re-hashes the actual file data — not just
	// the manifest pointers. allChunks therefore covers manifest chunks AND
	// leaf data chunks, exactly what a restore would read.
	tops := restorePointTopManifestIDs(rp)
	if len(tops) == 0 {
		r.finishVerify(verifyID, "failed", "dedup restore point has no manifest IDs")
		return
	}
	manifestChunks, dataChunks, err := engine.WalkManifestClosure(repo, tops)
	if err != nil {
		r.finishVerify(verifyID, "failed", fmt.Sprintf("walking manifest closure: %v", err))
		return
	}
	allChunks := make([]dedup.ID, 0, len(manifestChunks)+len(dataChunks))
	allChunks = append(allChunks, manifestChunks...)
	allChunks = append(allChunks, dataChunks...)

	var (
		filesChecked int
		filesFailed  int
		bytesRead    int64
		failures     []string
		quickPacks   map[string]struct{}
	)

	// totalUnits is what the UI shows as the denominator on the progress bar.
	// Quick = unique pack count; Deep = total chunks across the closure.
	totalUnits := 0
	switch mode {
	case VerifyModeQuick:
		locs, locErr := repo.LocateBatchForVerify(ctx, allChunks)
		if ctx.Err() != nil {
			r.finishVerifyCancelled(verifyID, 0, 0, 0)
			return
		}
		if locErr != nil {
			r.finishVerify(verifyID, "failed", fmt.Sprintf("locate chunks: %v", locErr))
			return
		}
		quickPacks = make(map[string]struct{})
		for _, cid := range allChunks {
			loc, ok := locs[cid]
			if !ok {
				filesFailed++
				failures = append(failures, fmt.Sprintf("locate chunk %x: %v", cid[:8], sql.ErrNoRows))
				continue
			}
			quickPacks[loc.PackPath] = struct{}{}
		}
		totalUnits = len(quickPacks)
	case VerifyModeDeep:
		totalUnits = len(allChunks)
	default:
		r.finishVerify(verifyID, "failed", fmt.Sprintf("unknown verify mode: %s", mode))
		return
	}

	r.broadcast(map[string]any{
		"type":             "verify_started",
		"verify_run_id":    verifyID,
		"restore_point_id": rp.ID,
		"mode":             string(mode),
		"files_total":      totalUnits,
	})

	emitProgress := func() {
		if err := r.db.UpdateVerifyRunProgress(verifyID, filesChecked, filesFailed, bytesRead); err != nil {
			log.Printf("runner: verify progress update failed for run %d: %v", verifyID, err)
		}
		r.broadcast(map[string]any{
			"type":          "verify_progress",
			"verify_run_id": verifyID,
			"files_checked": filesChecked,
			"files_total":   totalUnits,
			"files_failed":  filesFailed,
			"bytes_read":    bytesRead,
		})
	}

	switch mode {
	case VerifyModeQuick:
		for p := range quickPacks {
			if ctx.Err() != nil {
				break
			}
			if _, statErr := adapter.Stat(p); statErr != nil {
				filesFailed++
				failures = append(failures, fmt.Sprintf("stat pack %s: %v", p, statErr))
				continue
			}
			filesChecked++
			if filesChecked%5 == 0 || filesFailed > 0 {
				emitProgress()
			}
		}

	case VerifyModeDeep:
		// Batch-locate all chunks in the closure, group by pack sorted by
		// offset, and stream each pack sequentially once. FailFast is false
		// so we report every missing or corrupt chunk across the closure.
		_, verifyErr := repo.VerifyChunks(ctx, allChunks, dedup.VerifyOptions{
			FailFast: false,
			OnChunkVerified: func(_ dedup.ID, plaintextBytes int64, _ int64) {
				bytesRead += plaintextBytes
				filesChecked++
				if filesChecked%50 == 0 {
					emitProgress()
				}
			},
			OnFailure: func(cid dedup.ID, err error) {
				filesFailed++
				failures = append(failures, fmt.Sprintf("chunk %x: %v", cid[:8], err))
			},
		})
		if verifyErr != nil && ctx.Err() == nil {
			filesFailed++
			failures = append(failures, fmt.Sprintf("verify chunks: %v", verifyErr))
		}
	}

	// Final progress flush so the row's counters match the totals we report.
	emitProgress()
	if ctx.Err() != nil {
		r.finishVerifyCancelled(verifyID, filesChecked, filesFailed, bytesRead)
		return
	}

	status := "passed"
	summary := ""
	if filesFailed > 0 {
		status = "failed"
		summary = strings.Join(failures, "\n")
	}
	r.finishVerify(verifyID, status, summary)
	r.broadcast(map[string]any{
		"type":          "verify_complete",
		"verify_run_id": verifyID,
		"status":        status,
		"files_checked": filesChecked,
		"files_failed":  filesFailed,
		"bytes_read":    bytesRead,
	})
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

// restorePointTopManifestIDs returns every top-level dedup manifest ID for a
// restore point: the single-item shortcut (restore_points.manifest_id) plus
// each per-item hex ID under metadata.item_manifests (multi-item jobs). Used
// both to detect a dedup restore point and to seed the verify closure walk.
// Returns nil for a classic (non-dedup) restore point.
func restorePointTopManifestIDs(rp db.RestorePoint) []dedup.ID {
	var (
		out  []dedup.ID
		seen = map[dedup.ID]struct{}{}
	)
	add := func(id dedup.ID) {
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if len(rp.ManifestID) == 32 {
		var id dedup.ID
		copy(id[:], rp.ManifestID)
		add(id)
	}
	if rp.Metadata != "" {
		var meta struct {
			ItemManifests map[string]string `json:"item_manifests"`
		}
		if err := json.Unmarshal([]byte(rp.Metadata), &meta); err == nil {
			for _, hexID := range meta.ItemManifests {
				raw, derr := hex.DecodeString(hexID)
				if derr != nil || len(raw) != 32 {
					continue
				}
				var id dedup.ID
				copy(id[:], raw)
				add(id)
			}
		}
	}
	return out
}

// recordedChecksum holds what we know about a file from the restore point's
// manifest. Size may be 0 if the manifest didn't record it (older backups).
type recordedChecksum struct {
	SHA256 string
	Size   int64
}

// parseRestorePointChecksums extracts the per-file SHA-256 checksums from a
// restore point's metadata.checksums map (written by runner.writeManifest).
// Returns a map keyed by the storage-relative path (e.g.
// "ItemName/data.tar.zst").
//
// The actual restore-point metadata shape (see writeManifest in runner.go)
// records `items` as a *count* and `item_sizes` as the per-item total size;
// per-file sizes are not currently persisted, so verify quick-mode can only
// rely on the SHA-256 list. Size mismatches are still surfaced when the
// adapter's Stat() differs from a recorded size > 0; today's restore points
// always carry Size = 0 and the check is skipped.
func parseRestorePointChecksums(metadata string) (map[string]recordedChecksum, error) {
	if metadata == "" {
		return nil, nil
	}
	var meta struct {
		Checksums map[string]map[string]string `json:"checksums"`
	}
	if err := json.Unmarshal([]byte(metadata), &meta); err != nil {
		return nil, err
	}
	out := make(map[string]recordedChecksum)
	for itemName, files := range meta.Checksums {
		for fileName, hexHash := range files {
			key := path.Join(itemName, fileName)
			out[key] = recordedChecksum{SHA256: hexHash}
		}
	}
	return out, nil
}

// Re-export the started-time placeholder so handler callers can supply a
// reasonable value when they need to construct a VerifyRun-like response
// before the row exists. Unused today but kept for future scheduler hooks.
var _ = time.Now
