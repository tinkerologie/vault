package migration

import (
	"archive/tar"
	"archive/zip"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/safepath"
)

const (
	maxRestoreSingleFileBytes = 64 << 30 // 64 GiB safety cap per restored member
)

// RestoreArtifactRequest is the JSON body for
// POST /api/v1/migrations/appdata/sessions/{id}/artifacts/{artifactId}/restore.
type RestoreArtifactRequest struct {
	DestinationPath string `json:"destination_path"`
	Overwrite       bool   `json:"overwrite,omitempty"`
}

// RestoreArtifactResult reports the outcome of a dedicated legacy artifact restore
// to an alternate destination.
type RestoreArtifactResult struct {
	JobRunID           int64     `json:"job_run_id"`
	SessionID          int64     `json:"session_id"`
	ArtifactID         int64     `json:"artifact_id"`
	ArtifactName       string    `json:"artifact_name"`
	ArtifactType       string    `json:"artifact_type"`
	LegacySource       string    `json:"legacy_source"`
	DestinationPath    string    `json:"destination_path"`
	FilesRestored      int       `json:"files_restored"`
	BytesRestored      int64     `json:"bytes_restored"`
	ExportOnly         bool      `json:"export_only"`
	UnverifiedWarning  string    `json:"unverified_warning,omitempty"`
	Warnings           []Warning `json:"warnings"`
	WhatWasNotRestored []string  `json:"what_was_not_restored"`
}

// RestoreProgressEvent is broadcast on ws.Hub as type "migration_progress" with
// operation "restore". It carries only session-scoped counts and filenames — never secrets.
type RestoreProgressEvent struct {
	Type          string `json:"type"`
	SessionID     int64  `json:"session_id"`
	Operation     string `json:"operation"`
	Status        string `json:"status"` // "running" | "completed" | "failed" | "cancelled"
	ArtifactID    int64  `json:"artifact_id"`
	ArtifactName  string `json:"artifact_name"`
	ArtifactType  string `json:"artifact_type"`
	FilesRestored int    `json:"files_restored"`
	BytesRestored int64  `json:"bytes_restored"`
	JobRunID      int64  `json:"job_run_id,omitempty"`
	Error         string `json:"error,omitempty"`
}

// IsRestorableArtifactType reports whether a legacy artifact type supports
// dedicated alternate-location restoration or export.
func IsRestorableArtifactType(artifactType string) bool {
	switch artifactType {
	case ArtifactTypeContainerArchive,
		ArtifactTypeExtraFiles,
		ArtifactTypeTemplate,
		ArtifactTypeVMMetadata,
		ArtifactTypeFlashBackup:
		return true
	default:
		return false
	}
}

// RestoreArtifact performs a dedicated, read-only-source restoration or export of a
// single legacy AppData Backup artifact into a validated alternate destination.
// It dispatches strictly by explicit legacy_source ("appdata.backup") and artifact_type
// and never invokes Vault's native container staging, image loading, or container recreation.
func (s *Service) RestoreArtifact(ctx context.Context, sessionID, artifactID int64, req RestoreArtifactRequest) (RestoreArtifactResult, error) {
	if err := ctx.Err(); err != nil {
		return RestoreArtifactResult{}, ErrOperationCancelled
	}

	sess, err := s.db.GetMigrationSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return RestoreArtifactResult{}, ErrNotFound
		}
		return RestoreArtifactResult{}, err
	}

	legacySource, err := resolveLegacySourceKind(sess.SourceKind)
	if err != nil {
		return RestoreArtifactResult{}, err
	}

	art, err := s.db.GetMigrationArtifact(ctx, artifactID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return RestoreArtifactResult{}, ErrNotFound
		}
		return RestoreArtifactResult{}, err
	}
	if art.SessionID != sessionID {
		return RestoreArtifactResult{}, ErrNotFound
	}
	if !art.Supported || !IsRestorableArtifactType(art.ArtifactType) {
		return RestoreArtifactResult{}, fmt.Errorf("%w: artifact %q (%s) cannot be restored", ErrUnsupportedArtifact, art.ArtifactName, art.ArtifactType)
	}

	set, err := s.db.GetMigrationSet(ctx, art.SetID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return RestoreArtifactResult{}, ErrNotFound
		}
		return RestoreArtifactResult{}, err
	}

	var sched db.MigrationSchedule
	hasSched := false
	if sc, scErr := s.db.GetMigrationSchedule(ctx, sessionID, set.ScheduleKey); scErr == nil {
		sched = sc
		hasSched = true
	}

	// Validate destination path before touching disk, rejecting live host
	// targets that require the local-only approved in-place restore flow.
	liveAppdata := s.configuredAppdataPaths()
	cleanDest, err := validateAlternateRestoreDestination(req.DestinationPath, set.SetPath, sched.SourceRoot, liveAppdata...)
	if err != nil {
		return RestoreArtifactResult{}, err
	}

	// Refuse restoring artifacts that previously failed integrity checks.
	if art.IntegrityStatus == IntegrityStatusFailed {
		detail := art.IntegrityError
		if detail == "" {
			detail = "checksum or archive readability verification failed"
		}
		return RestoreArtifactResult{}, fmt.Errorf("%w: artifact %q (%s)", ErrIntegrityFailed, art.ArtifactName, detail)
	}

	// Verify source file availability and type (must be a regular non-symlink file).
	fullPath := filepath.Join(set.SetPath, art.ArtifactName)
	fi, err := os.Lstat(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			_ = s.db.UpdateMigrationArtifactIntegrity(ctx, art.ID, IntegrityStatusUnavailable, "artifact file missing on disk", false, nil, "")
			return RestoreArtifactResult{}, fmt.Errorf("%w: artifact %q is missing on disk", ErrSourceUnavailable, art.ArtifactName)
		}
		return RestoreArtifactResult{}, fmt.Errorf("%w: stat artifact %q: %w", ErrSourceUnavailable, art.ArtifactName, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return RestoreArtifactResult{}, fmt.Errorf("%w: artifact %q is not a regular file", ErrHostileArchive, art.ArtifactName)
	}

	// Register operation for cancellation via CancelOperation.
	opCtx, cleanup := s.registerNamedOperation(ctx, sessionID, "restore")
	defer cleanup()

	// Always verify the on-disk source file's SHA-256 against SHA256Expected when
	// present — even if the DB row was previously marked verified — so tampered or
	// replaced archive bytes (including same-size modifications) are caught before
	// extraction.
	var warnings []Warning
	unverifiedWarning := ""
	switch {
	case art.SHA256Expected != "":
		if hashErr := verifyFileSHA256(opCtx, fullPath, art.SHA256Expected); hashErr != nil {
			if errors.Is(hashErr, ErrOperationCancelled) {
				return RestoreArtifactResult{}, ErrOperationCancelled
			}
			now := time.Now().UTC()
			_ = s.db.UpdateMigrationArtifactIntegrity(ctx, art.ID, IntegrityStatusFailed, hashErr.Error(), true, &now, "")
			return RestoreArtifactResult{}, fmt.Errorf("%w: artifact %q: %w", ErrIntegrityFailed, art.ArtifactName, hashErr)
		}
	case art.IntegrityStatus == IntegrityStatusVerified:
		// Previously verified without an expected SHA-256 sidecar.
	default:
		unverifiedWarning = fmt.Sprintf("Artifact %q has no SHA-256 checksum in checksums.sha256; restored without cryptographic checksum verification.", art.ArtifactName)
		warnings = append(warnings, Warning{
			Code:     "unverified_artifact",
			Severity: WarningSeverityWarning,
			Message:  unverifiedWarning,
			Subject:  art.ArtifactName,
		})
	}

	// Pre-validate archive structure and safety BEFORE creating destination or writing any files.
	var preflightEntries []ArchiveEntry
	switch art.ArtifactType {
	case ArtifactTypeContainerArchive, ArtifactTypeExtraFiles:
		preflightEntries, err = browseTarArchive(opCtx, fullPath, art.Compression, true)
	case ArtifactTypeVMMetadata:
		preflightEntries, err = browseTarArchive(opCtx, fullPath, art.Compression, false)
	case ArtifactTypeFlashBackup:
		preflightEntries, err = browseZipArchive(opCtx, fullPath)
	case ArtifactTypeTemplate:
		if _, compErr := safepath.NormalizeComponent(art.ArtifactName); compErr != nil {
			err = fmt.Errorf("%w: unsafe template filename %q: %w", ErrHostileArchive, art.ArtifactName, compErr)
		} else {
			preflightEntries = []ArchiveEntry{{Path: art.ArtifactName, Type: "file", Size: fi.Size()}}
		}
	}
	if err != nil {
		return RestoreArtifactResult{}, err
	}

	// Ensure destination directory exists, resolve symlinks, re-verify policy, and pin via os.Root.
	destRoot, resolvedDest, err := openPinnedAlternateDestination(cleanDest, set.SetPath, sched.SourceRoot, liveAppdata...)
	if err != nil {
		return RestoreArtifactResult{}, err
	}
	defer destRoot.Close()

	// Pre-check destination collisions before writing anything when Overwrite is false.
	if !req.Overwrite {
		if colErr := checkDestinationCollisions(destRoot, preflightEntries); colErr != nil {
			return RestoreArtifactResult{}, colErr
		}
	}

	// Create JobRun history entry if the schedule has an imported Legacy History Job.
	var jobRunID int64
	if hasSched && sched.LegacyJobID > 0 {
		runID, runErr := s.db.CreateJobRun(db.JobRun{
			JobID:      sched.LegacyJobID,
			Status:     "running",
			BackupType: "full",
			RunType:    "restore",
			ItemsTotal: 1,
		})
		if runErr == nil {
			jobRunID = runID
		}
	}

	s.emitRestoreProgress(RestoreProgressEvent{
		Type:         "migration_progress",
		SessionID:    sessionID,
		Operation:    "restore",
		Status:       "running",
		ArtifactID:   art.ID,
		ArtifactName: art.ArtifactName,
		ArtifactType: art.ArtifactType,
		JobRunID:     jobRunID,
	})

	// Dispatch extraction strictly by artifact_type.
	var filesRestored int
	var bytesRestored int64
	switch art.ArtifactType {
	case ArtifactTypeContainerArchive, ArtifactTypeExtraFiles:
		filesRestored, bytesRestored, err = extractTarToRoot(opCtx, fullPath, art.Compression, true, destRoot, req.Overwrite)
	case ArtifactTypeVMMetadata:
		filesRestored, bytesRestored, err = extractTarToRoot(opCtx, fullPath, art.Compression, false, destRoot, req.Overwrite)
	case ArtifactTypeFlashBackup:
		filesRestored, bytesRestored, err = extractZipToRoot(opCtx, fullPath, destRoot, req.Overwrite)
	case ArtifactTypeTemplate:
		filesRestored, bytesRestored, err = copyTemplateToRoot(opCtx, fullPath, art.ArtifactName, destRoot, req.Overwrite)
	default:
		err = ErrUnsupportedArtifact
	}

	if err != nil {
		termStatus := "failed"
		if errors.Is(err, ErrOperationCancelled) {
			termStatus = "cancelled"
		}
		if jobRunID > 0 {
			_ = s.db.UpdateJobRun(db.JobRun{
				ID:          jobRunID,
				Status:      termStatus,
				ItemsDone:   0,
				ItemsFailed: 1,
				SizeBytes:   bytesRestored,
				Log:         fmt.Sprintf("Legacy restore of %s (%s) %s: %v", art.ArtifactName, art.ArtifactType, termStatus, err),
			})
		}
		s.emitRestoreProgress(RestoreProgressEvent{
			Type:          "migration_progress",
			SessionID:     sessionID,
			Operation:     "restore",
			Status:        termStatus,
			ArtifactID:    art.ID,
			ArtifactName:  art.ArtifactName,
			ArtifactType:  art.ArtifactType,
			FilesRestored: filesRestored,
			BytesRestored: bytesRestored,
			JobRunID:      jobRunID,
			Error:         err.Error(),
		})
		return RestoreArtifactResult{}, err
	}

	if jobRunID > 0 {
		_ = s.db.UpdateJobRun(db.JobRun{
			ID:          jobRunID,
			Status:      "completed",
			ItemsDone:   1,
			ItemsFailed: 0,
			SizeBytes:   bytesRestored,
			Log:         fmt.Sprintf("Restored legacy %s artifact %q (%d file(s), %d bytes) to %s", art.ArtifactType, art.ArtifactName, filesRestored, bytesRestored, resolvedDest),
		})
	}

	s.emitRestoreProgress(RestoreProgressEvent{
		Type:          "migration_progress",
		SessionID:     sessionID,
		Operation:     "restore",
		Status:        "completed",
		ArtifactID:    art.ID,
		ArtifactName:  art.ArtifactName,
		ArtifactType:  art.ArtifactType,
		FilesRestored: filesRestored,
		BytesRestored: bytesRestored,
		JobRunID:      jobRunID,
	})

	exportOnly := art.ArtifactType == ArtifactTypeVMMetadata || art.ArtifactType == ArtifactTypeFlashBackup
	return RestoreArtifactResult{
		JobRunID:           jobRunID,
		SessionID:          sessionID,
		ArtifactID:         art.ID,
		ArtifactName:       art.ArtifactName,
		ArtifactType:       art.ArtifactType,
		LegacySource:       legacySource,
		DestinationPath:    resolvedDest,
		FilesRestored:      filesRestored,
		BytesRestored:      bytesRestored,
		ExportOnly:         exportOnly,
		UnverifiedWarning:  unverifiedWarning,
		Warnings:           nonNilWarnings(warnings),
		WhatWasNotRestored: whatWasNotRestoredForType(art.ArtifactType),
	}, nil
}

func resolveLegacySourceKind(sourceKind string) (string, error) {
	switch sourceKind {
	case SourceKindAppdataBackup, SourceKindAppdataBackupBeta, SourceKindManual:
		return SourceKindAppdataBackup, nil
	default:
		return "", fmt.Errorf("%w: unsupported legacy source %q", ErrUnsupportedArtifact, sourceKind)
	}
}

func whatWasNotRestoredForType(artifactType string) []string {
	switch artifactType {
	case ArtifactTypeContainerArchive:
		return []string{
			"Docker container was not recreated, started, or modified.",
			"Docker image was not pulled or loaded.",
			"Container volume data was extracted to the alternate destination only.",
		}
	case ArtifactTypeExtraFiles:
		return []string{
			"Original host file locations were not modified.",
			"Extra files were extracted to the alternate destination only.",
		}
	case ArtifactTypeTemplate:
		return []string{
			"Container was not created or started in Docker.",
			"Template XML was copied to the alternate destination, not /boot/config/plugins/dockerMan/templates-user.",
		}
	case ArtifactTypeVMMetadata:
		return []string{
			"Libvirt VM domains were not defined or modified.",
			"VM virtual disks and NVRAM were not recovered (vm_meta.tgz contains XML metadata only).",
		}
	case ArtifactTypeFlashBackup:
		return []string{
			"Unraid USB flash drive (/boot) was not modified or replaced.",
			"Exported flash files must be inspected and applied manually if performing flash recovery.",
		}
	default:
		return []string{}
	}
}

func (s *Service) configuredAppdataPaths() []string {
	if s.db == nil {
		return nil
	}
	if p, err := s.db.GetSetting("appdata_path", ""); err == nil {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			return []string{filepath.Clean(trimmed)}
		}
	}
	return nil
}

// rejectLiveHostTarget refuses alternate-location restores or isolated drills
// that target live host directories (DockerMan templates, Vault/AppData Backup
// plugin config, Docker volumes, or live appdata paths). Both the written path
// and its symlink-resolved form are checked.
func rejectLiveHostTarget(candidate string, extraDeniedRoots ...string) error {
	denied := []string{
		dockerManTemplatesDir,
		"/boot/config/plugins/dockerMan",
		"/boot/config/plugins/vault",
		"/boot/config/plugins/appdata.backup",
		"/boot/config/plugins/appdata.backup.beta",
		"/var/lib/docker/volumes",
		"/mnt/user/appdata",
		"/mnt/cache/appdata",
	}
	for _, extra := range extraDeniedRoots {
		if trimmed := strings.TrimSpace(extra); trimmed != "" {
			denied = append(denied, filepath.Clean(trimmed))
		}
	}

	written := filepath.Clean(candidate)
	resolved := resolveLongestExistingPrefix(written)
	candidates := []string{written}
	if resolved != written {
		candidates = append(candidates, resolved)
	}
	sep := string(filepath.Separator)
	for _, c := range candidates {
		// Normalize macOS /private/var -> /var alias for comparison.
		cNorm := c
		if strings.HasPrefix(cNorm, "/private/var/") || cNorm == "/private/var" {
			cNorm = strings.TrimPrefix(cNorm, "/private")
		}
		for _, root := range denied {
			rClean := filepath.Clean(root)
			rResolved := resolveLongestExistingPrefix(rClean)
			for _, deny := range []string{rClean, rResolved} {
				if deny == "" || deny == sep {
					continue
				}
				if c == deny || strings.HasPrefix(c, deny+sep) ||
					cNorm == deny || strings.HasPrefix(cNorm, deny+sep) {
					return fmt.Errorf("%w: destination_path %q targets live host path %q; use the local-only approved in-place restore flow instead", ErrInvalidInput, candidate, root)
				}
			}
		}
	}
	return nil
}

func validateAlternateRestoreDestination(raw, setPath, sourceRoot string, extraDeniedRoots ...string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: destination_path is required", ErrInvalidInput)
	}
	cleaned, err := safepath.CheckCustomRestoreDestination(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	if err := rejectLiveHostTarget(cleaned, extraDeniedRoots...); err != nil {
		return "", err
	}
	if pathsOverlap(cleaned, setPath) || (sourceRoot != "" && pathsOverlap(cleaned, sourceRoot)) {
		return "", fmt.Errorf("%w: destination_path must not overlap the read-only legacy backup source", ErrInvalidInput)
	}
	return cleaned, nil
}

func openPinnedAlternateDestination(cleanDest, setPath, sourceRoot string, extraDeniedRoots ...string) (*os.Root, string, error) {
	// Walk up to the longest existing ancestor, pin it with safepath.OpenPinnedDir,
	// and create any missing destination segments strictly through os.Root so no
	// raw user-controlled path is passed to os.MkdirAll.
	cur := filepath.Clean(cleanDest)
	var missing []string
	var existingResolved string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			existingResolved = resolved
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return nil, "", fmt.Errorf("%w: restore destination ancestor does not exist", ErrInvalidInput)
		}
		seg, err := safepath.NormalizeComponent(filepath.Base(cur))
		if err != nil {
			return nil, "", fmt.Errorf("%w: %w", ErrInvalidInput, err)
		}
		missing = append(missing, seg)
		cur = parent
	}

	// Check the resolved target BEFORE creating any directories so a symlink
	// pointing into a live host target cannot even have subdirectories created.
	projected := existingResolved
	for i := len(missing) - 1; i >= 0; i-- {
		projected = filepath.Join(projected, missing[i])
	}
	if err := rejectLiveHostTarget(projected, extraDeniedRoots...); err != nil {
		return nil, "", err
	}

	root, err := safepath.OpenPinnedDir(existingResolved)
	if err != nil {
		return nil, "", fmt.Errorf("%w: pin restore destination: %w", ErrInvalidInput, err)
	}
	resolved := existingResolved
	for i := len(missing) - 1; i >= 0; i-- {
		seg := missing[i]
		if err := root.Mkdir(seg, 0o755); err != nil && !os.IsExist(err) {
			_ = root.Close()
			return nil, "", fmt.Errorf("create restore destination: %w", err)
		}
		next, err := root.OpenRoot(seg)
		_ = root.Close()
		if err != nil {
			return nil, "", fmt.Errorf("%w: open restore destination: %w", ErrInvalidInput, err)
		}
		root = next
		resolved = filepath.Join(resolved, seg)
	}

	if _, err := safepath.CheckCustomRestoreDestination(resolved); err != nil {
		_ = root.Close()
		return nil, "", fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	if err := rejectLiveHostTarget(resolved, extraDeniedRoots...); err != nil {
		_ = root.Close()
		return nil, "", err
	}
	if pathsOverlap(resolved, setPath) || (sourceRoot != "" && pathsOverlap(resolved, sourceRoot)) {
		_ = root.Close()
		return nil, "", fmt.Errorf("%w: resolved destination overlaps read-only legacy backup source", ErrInvalidInput)
	}
	return root, resolved, nil
}

func resolveLongestExistingPrefix(p string) string {
	cleaned := filepath.Clean(p)
	cur := cleaned
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			if len(tail) == 0 {
				return resolved
			}
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return cleaned
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func pathsOverlap(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ca := resolveLongestExistingPrefix(a)
	cb := resolveLongestExistingPrefix(b)
	sep := string(filepath.Separator)
	return ca == cb || strings.HasPrefix(ca, cb+sep) || strings.HasPrefix(cb, ca+sep)
}

func checkDestinationCollisions(destRoot *os.Root, entries []ArchiveEntry) error {
	for _, entry := range entries {
		fi, err := destRoot.Lstat(entry.Path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("check destination entry %q: %w", entry.Path, err)
		}
		if entry.Type == "dir" && fi.IsDir() {
			continue
		}
		return fmt.Errorf("%w: %q already exists at destination (set overwrite=true to replace)", ErrDestinationCollision, entry.Path)
	}
	return nil
}

func verifyFileSHA256(ctx context.Context, filePath, expectedHex string) error {
	f, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("open for checksum: %w", err)
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, ctxReader{ctx: ctx, r: f}); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return ErrOperationCancelled
		}
		return fmt.Errorf("read for checksum: %w", err)
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(actual, strings.TrimSpace(expectedHex)) {
		return fmt.Errorf("SHA-256 mismatch: expected %s, got %s", expectedHex, actual)
	}
	return nil
}

func extractTarToRoot(
	ctx context.Context,
	archivePath, compression string,
	allowLeadingSlash bool,
	destRoot *os.Root,
	overwrite bool,
) (int, int64, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return 0, 0, fmt.Errorf("open archive: %w", err)
	}
	defer f.Close()

	reader, closeReader, err := openCompressedReader(ctx, f, compression)
	if err != nil {
		return 0, 0, err
	}
	defer closeReader()

	tr := tar.NewReader(reader)
	filesRestored := 0
	var bytesRestored int64
	var dirs []*tar.Header // Name is the validated path

	for {
		if err := ctx.Err(); err != nil {
			return filesRestored, bytesRestored, ErrOperationCancelled
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return filesRestored, bytesRestored, ErrOperationCancelled
			}
			return filesRestored, bytesRestored, fmt.Errorf("read tar header: %w", err)
		}

		if hdr.Typeflag == tar.TypeXHeader || hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeGNULongName || hdr.Typeflag == tar.TypeGNULongLink {
			continue
		}

		isDir := hdr.Typeflag == tar.TypeDir
		normPath, _, skipRoot, err := validateArchiveMemberPath(hdr.Name, isDir, allowLeadingSlash)
		if err != nil {
			return filesRestored, bytesRestored, err
		}
		if skipRoot {
			continue
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := destRoot.MkdirAll(normPath, 0o755); err != nil {
				return filesRestored, bytesRestored, fmt.Errorf("create dir %q: %w", normPath, err)
			}
			dir := *hdr
			dir.Name = normPath
			dirs = append(dirs, &dir)

		case tar.TypeReg:
			if hdr.Size > maxRestoreSingleFileBytes {
				return filesRestored, bytesRestored, fmt.Errorf("%w: file %q exceeds size cap", ErrHostileArchive, normPath)
			}
			n, err := writeFileInRoot(ctx, destRoot, normPath, tr, fs.FileMode(hdr.Mode), overwrite)
			if err != nil {
				return filesRestored, bytesRestored, err
			}
			applyPinnedEntryMeta(destRoot, normPath, fs.FileMode(hdr.Mode), hdr.Uid, hdr.Gid, hdr.ModTime, false)
			filesRestored++
			bytesRestored += n

		case tar.TypeSymlink:
			if err := validateSymlinkTarget(normPath, hdr.Linkname); err != nil {
				return filesRestored, bytesRestored, err
			}
			if err := ensureParentDirInRoot(destRoot, normPath); err != nil {
				return filesRestored, bytesRestored, err
			}
			if overwrite {
				_ = destRoot.Remove(normPath)
			}
			if err := destRoot.Symlink(hdr.Linkname, normPath); err != nil {
				return filesRestored, bytesRestored, fmt.Errorf("create symlink %q: %w", normPath, err)
			}
			applyPinnedEntryMeta(destRoot, normPath, 0, hdr.Uid, hdr.Gid, time.Time{}, true)
			filesRestored++

		case tar.TypeLink:
			targetNorm, _, skipTarget, err := validateArchiveMemberPath(hdr.Linkname, false, allowLeadingSlash)
			if err != nil || skipTarget {
				return filesRestored, bytesRestored, fmt.Errorf("%w: unsafe hardlink target %q", ErrHostileArchive, hdr.Linkname)
			}
			if err := ensureParentDirInRoot(destRoot, normPath); err != nil {
				return filesRestored, bytesRestored, err
			}
			if overwrite {
				_ = destRoot.Remove(normPath)
			}
			if err := destRoot.Link(targetNorm, normPath); err != nil {
				return filesRestored, bytesRestored, fmt.Errorf("create hardlink %q -> %q: %w", normPath, targetNorm, err)
			}
			filesRestored++

		default:
			return filesRestored, bytesRestored, fmt.Errorf("%w: unsupported tar entry type %q for %q", ErrHostileArchive, string(hdr.Typeflag), hdr.Name)
		}
	}

	// Deepest first and after every file, so that neither a read-only folder
	// nor its modification time is disturbed by what goes into it (#1039).
	slices.SortStableFunc(dirs, func(a, b *tar.Header) int {
		return cmp.Compare(strings.Count(b.Name, "/"), strings.Count(a.Name, "/"))
	})
	for _, dir := range dirs {
		// A later entry can have put a link where the folder was.
		if fi, err := destRoot.Lstat(dir.Name); err == nil && fi.IsDir() {
			applyPinnedEntryMeta(destRoot, dir.Name, fs.FileMode(dir.Mode), dir.Uid, dir.Gid, dir.ModTime, false)
		}
	}

	return filesRestored, bytesRestored, nil
}

func extractZipToRoot(ctx context.Context, archivePath string, destRoot *os.Root, overwrite bool) (int, int64, error) {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return 0, 0, fmt.Errorf("open zip archive: %w", err)
	}
	defer zr.Close()

	filesRestored := 0
	var bytesRestored int64

	for _, f := range zr.File {
		if err := ctx.Err(); err != nil {
			return filesRestored, bytesRestored, ErrOperationCancelled
		}
		mode := f.Mode()
		isDir := f.FileInfo().IsDir() || strings.HasSuffix(f.Name, "/")
		isSymlink := mode&os.ModeSymlink != 0

		normPath, _, skipRoot, err := validateArchiveMemberPath(f.Name, isDir, false)
		if err != nil {
			return filesRestored, bytesRestored, err
		}
		if skipRoot {
			continue
		}

		if isDir {
			if err := destRoot.MkdirAll(normPath, 0o755); err != nil {
				return filesRestored, bytesRestored, fmt.Errorf("create dir %q: %w", normPath, err)
			}
			continue
		}

		if isSymlink {
			rc, err := f.Open()
			if err != nil {
				return filesRestored, bytesRestored, fmt.Errorf("open zip symlink %q: %w", normPath, err)
			}
			targetBytes, readErr := io.ReadAll(io.LimitReader(rc, 4096))
			_ = rc.Close()
			if readErr != nil {
				return filesRestored, bytesRestored, fmt.Errorf("read zip symlink %q: %w", normPath, readErr)
			}
			linkTarget := string(targetBytes)
			if err := validateSymlinkTarget(normPath, linkTarget); err != nil {
				return filesRestored, bytesRestored, err
			}
			if err := ensureParentDirInRoot(destRoot, normPath); err != nil {
				return filesRestored, bytesRestored, err
			}
			if overwrite {
				_ = destRoot.Remove(normPath)
			}
			if err := destRoot.Symlink(linkTarget, normPath); err != nil {
				return filesRestored, bytesRestored, fmt.Errorf("create symlink %q: %w", normPath, err)
			}
			filesRestored++
			continue
		}

		if f.UncompressedSize64 > uint64(maxRestoreSingleFileBytes) {
			return filesRestored, bytesRestored, fmt.Errorf("%w: zip member %q exceeds size cap", ErrHostileArchive, normPath)
		}
		rc, err := f.Open()
		if err != nil {
			return filesRestored, bytesRestored, fmt.Errorf("open zip member %q: %w", normPath, err)
		}
		n, writeErr := writeFileInRoot(ctx, destRoot, normPath, io.LimitReader(rc, maxRestoreSingleFileBytes+1), mode, overwrite)
		_ = rc.Close()
		if writeErr != nil {
			return filesRestored, bytesRestored, writeErr
		}
		if n > maxRestoreSingleFileBytes {
			_ = destRoot.Remove(normPath)
			return filesRestored, bytesRestored, fmt.Errorf("%w: zip member %q exceeds size cap", ErrHostileArchive, normPath)
		}
		filesRestored++
		bytesRestored += n
	}

	return filesRestored, bytesRestored, nil
}

func copyTemplateToRoot(ctx context.Context, srcPath, artifactName string, destRoot *os.Root, overwrite bool) (int, int64, error) {
	safeName, err := safepath.NormalizeComponent(artifactName)
	if err != nil {
		return 0, 0, fmt.Errorf("%w: unsafe template name %q: %w", ErrHostileArchive, artifactName, err)
	}
	f, err := os.Open(srcPath)
	if err != nil {
		return 0, 0, fmt.Errorf("open template %q: %w", safeName, err)
	}
	defer f.Close()

	n, err := writeFileInRoot(ctx, destRoot, safeName, f, 0o644, overwrite)
	if err != nil {
		return 0, 0, err
	}
	return 1, n, nil
}

func ensureParentDirInRoot(destRoot *os.Root, normPath string) error {
	parent := path.Dir(normPath)
	if parent != "" && parent != "." {
		if err := destRoot.MkdirAll(parent, 0o755); err != nil {
			return fmt.Errorf("create parent dir %q: %w", parent, err)
		}
	}
	return nil
}

func writeFileInRoot(ctx context.Context, destRoot *os.Root, normPath string, r io.Reader, mode fs.FileMode, overwrite bool) (int64, error) {
	if err := ensureParentDirInRoot(destRoot, normPath); err != nil {
		return 0, err
	}
	if overwrite {
		_ = destRoot.Remove(normPath)
	}
	perm := (mode & 0o777) | 0o600
	flags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if !overwrite {
		flags |= os.O_EXCL
	}
	out, err := destRoot.OpenFile(normPath, flags, perm)
	if err != nil {
		if os.IsExist(err) {
			return 0, fmt.Errorf("%w: %q already exists at destination", ErrDestinationCollision, normPath)
		}
		return 0, fmt.Errorf("create file %q: %w", normPath, err)
	}
	n, copyErr := io.Copy(out, ctxReader{ctx: ctx, r: r})
	closeErr := out.Close()
	if copyErr != nil {
		if errors.Is(copyErr, context.Canceled) || errors.Is(copyErr, context.DeadlineExceeded) {
			return n, ErrOperationCancelled
		}
		return n, fmt.Errorf("write file %q: %w", normPath, copyErr)
	}
	if closeErr != nil {
		return n, fmt.Errorf("close file %q: %w", normPath, closeErr)
	}
	return n, nil
}

func (s *Service) emitRestoreProgress(ev RestoreProgressEvent) {
	if s.broadcaster == nil {
		return
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return
	}
	if ev.Status == "running" {
		s.broadcaster.BroadcastLossy(raw)
		return
	}
	s.broadcaster.Broadcast(raw)
}
