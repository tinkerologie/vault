package migration

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/tinkerologie/vault/internal/db"
)

const (
	defaultVerifyConcurrency = 2
	verifyReadChunkSize      = 32 * 1024
)

// VerifyRequest configures an on-demand or background verification pass.
type VerifyRequest struct {
	Background  bool    `json:"background,omitempty"`
	SetIDs      []int64 `json:"set_ids,omitempty"`
	ArtifactIDs []int64 `json:"artifact_ids,omitempty"`
	Force       bool    `json:"force,omitempty"`
}

// VerifyResult reports the outcome (or startup state for background runs) of VerifySession.
type VerifyResult struct {
	SessionID   int64       `json:"session_id"`
	Background  bool        `json:"background"`
	Status      string      `json:"status"` // "running" | "completed" | "cancelled"
	Total       int         `json:"total"`
	Processed   int         `json:"processed"`
	Verified    int         `json:"verified"`
	Unverified  int         `json:"unverified"`
	Failed      int         `json:"failed"`
	Unavailable int         `json:"unavailable"`
	Skipped     int         `json:"skipped"`
	Session     SessionView `json:"session"`
}

// VerificationProgressEvent is broadcast on ws.Hub as type "migration_progress".
// It carries only session-scoped counts and filenames — never secrets or config contents.
type VerificationProgressEvent struct {
	Type          string `json:"type"`
	SessionID     int64  `json:"session_id"`
	Operation     string `json:"operation"`
	Status        string `json:"status"` // "running" | "completed" | "cancelled"
	Total         int    `json:"total"`
	Completed     int    `json:"completed"`
	Verified      int    `json:"verified"`
	Unverified    int    `json:"unverified"`
	Failed        int    `json:"failed"`
	Unavailable   int    `json:"unavailable"`
	Skipped       int    `json:"skipped"`
	CurrentSet    string `json:"current_set,omitempty"`
	CurrentItem   string `json:"current_item,omitempty"`
	ArtifactID    int64  `json:"artifact_id,omitempty"`
	ArtifactState string `json:"artifact_state,omitempty"`
	Percent       int    `json:"percent"`
}

type verifyTarget struct {
	set      db.MigrationSet
	artifact db.MigrationArtifact
	expected string
	warnings []Warning
}

// VerifySession verifies legacy backup artifacts for a MigrationSession synchronously or in the background.
// It is strictly read-only on source files and distinguishes all six artifact integrity states:
// unchecked, checking, verified, unverified, failed, and unavailable.
func (s *Service) VerifySession(ctx context.Context, sessionID int64, req VerifyRequest) (VerifyResult, error) {
	if err := ctx.Err(); err != nil {
		return VerifyResult{}, ErrOperationCancelled
	}

	sess, err := s.db.GetMigrationSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return VerifyResult{}, ErrNotFound
		}
		return VerifyResult{}, err
	}

	sets, err := s.db.ListMigrationSets(ctx, sessionID)
	if err != nil {
		return VerifyResult{}, err
	}
	artifacts, err := s.db.ListMigrationArtifactsBySession(ctx, sessionID)
	if err != nil {
		return VerifyResult{}, err
	}

	setByID := make(map[int64]db.MigrationSet, len(sets))
	for _, st := range sets {
		setByID[st.ID] = st
	}
	artByID := make(map[int64]db.MigrationArtifact, len(artifacts))
	for _, a := range artifacts {
		artByID[a.ID] = a
	}

	setFilter := make(map[int64]bool, len(req.SetIDs))
	for _, id := range req.SetIDs {
		if _, ok := setByID[id]; !ok {
			return VerifyResult{}, fmt.Errorf("%w: backup set %d not found in session %d", ErrNotFound, id, sessionID)
		}
		setFilter[id] = true
	}

	artFilter := make(map[int64]bool, len(req.ArtifactIDs))
	for _, id := range req.ArtifactIDs {
		if _, ok := artByID[id]; !ok {
			return VerifyResult{}, fmt.Errorf("%w: artifact %d not found in session %d", ErrNotFound, id, sessionID)
		}
		artFilter[id] = true
	}

	// Re-parse checksums.sha256 read-only per referenced set so fresh checksums and
	// manifest warnings are reflected without modifying source files.
	setChecksums := make(map[int64]map[string]string)
	setChecksumWarnings := make(map[int64][]Warning)

	var targets []verifyTarget
	skipped := 0

	for _, a := range artifacts {
		if len(setFilter) > 0 && !setFilter[a.SetID] {
			continue
		}
		if len(artFilter) > 0 && !artFilter[a.ID] {
			continue
		}
		// Resumable: skip already-verified/unverified available artifacts unless forced.
		if !req.Force && a.Available && (a.IntegrityStatus == IntegrityStatusVerified || a.IntegrityStatus == IntegrityStatusUnverified) {
			skipped++
			continue
		}

		st := setByID[a.SetID]
		if _, loaded := setChecksums[st.ID]; !loaded {
			csPath := filepath.Join(st.SetPath, "checksums.sha256")
			if _, statErr := os.Lstat(csPath); statErr == nil {
				sums, warns := parseChecksumsFile(csPath)
				setChecksums[st.ID] = sums
				setChecksumWarnings[st.ID] = warns
			} else {
				setChecksums[st.ID] = nil
				setChecksumWarnings[st.ID] = nil
			}
		}

		expected := a.SHA256Expected
		if sums := setChecksums[st.ID]; sums != nil {
			if fresh, ok := sums[a.ArtifactName]; ok {
				expected = fresh
			}
		}

		var extraWarnings []Warning
		if a.ArtifactType == ArtifactTypeChecksums {
			extraWarnings = setChecksumWarnings[st.ID]
		}

		targets = append(targets, verifyTarget{
			set:      st,
			artifact: a,
			expected: expected,
			warnings: extraWarnings,
		})
	}

	if req.Background {
		opCtx, cleanup := s.registerOperation(context.Background(), sessionID)
		view, err := s.hydrateSession(ctx, sess)
		if err != nil {
			cleanup()
			return VerifyResult{}, err
		}
		s.bgWG.Add(1)
		go func() {
			defer s.bgWG.Done()
			defer cleanup()
			_, _ = s.runVerification(opCtx, sessionID, targets, skipped)
		}()
		return VerifyResult{
			SessionID:  sessionID,
			Background: true,
			Status:     "running",
			Total:      len(targets),
			Skipped:    skipped,
			Session:    view,
		}, nil
	}

	opCtx, cleanup := s.registerOperation(ctx, sessionID)
	defer cleanup()

	res, err := s.runVerification(opCtx, sessionID, targets, skipped)
	if err != nil {
		return VerifyResult{}, err
	}
	res.Background = false
	return res, nil
}

func (s *Service) runVerification(
	ctx context.Context,
	sessionID int64,
	targets []verifyTarget,
	skipped int,
) (VerifyResult, error) {
	total := len(targets)
	res := VerifyResult{
		SessionID: sessionID,
		Status:    "completed",
		Total:     total,
		Skipped:   skipped,
	}

	s.emitProgress(VerificationProgressEvent{
		Type:      "migration_progress",
		SessionID: sessionID,
		Operation: "verify",
		Status:    "running",
		Total:     total,
		Skipped:   skipped,
		Percent:   0,
	}, false)

	if total > 0 {
		workers := s.verifyConcurrency
		if workers <= 0 {
			workers = defaultVerifyConcurrency
		}
		if workers > total {
			workers = total
		}

		jobs := make(chan verifyTarget)
		var (
			wg sync.WaitGroup
			mu sync.Mutex
		)

		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for target := range jobs {
					if ctx.Err() != nil {
						return
					}
					status, verifyErr := s.verifySingleArtifact(ctx, target)
					if errors.Is(verifyErr, context.Canceled) || errors.Is(verifyErr, context.DeadlineExceeded) {
						return
					}

					mu.Lock()
					res.Processed++
					switch status {
					case IntegrityStatusVerified:
						res.Verified++
					case IntegrityStatusUnverified:
						res.Unverified++
					case IntegrityStatusFailed:
						res.Failed++
					case IntegrityStatusUnavailable:
						res.Unavailable++
					}
					pct := 100
					if total > 0 {
						pct = (res.Processed * 100) / total
					}
					ev := VerificationProgressEvent{
						Type:          "migration_progress",
						SessionID:     sessionID,
						Operation:     "verify",
						Status:        "running",
						Total:         total,
						Completed:     res.Processed,
						Verified:      res.Verified,
						Unverified:    res.Unverified,
						Failed:        res.Failed,
						Unavailable:   res.Unavailable,
						Skipped:       skipped,
						CurrentSet:    target.set.SetName,
						CurrentItem:   target.artifact.ArtifactName,
						ArtifactID:    target.artifact.ID,
						ArtifactState: status,
						Percent:       pct,
					}
					mu.Unlock()

					s.emitProgress(ev, false)
				}
			}()
		}

	feedLoop:
		for _, t := range targets {
			select {
			case <-ctx.Done():
				break feedLoop
			case jobs <- t:
			}
		}
		close(jobs)
		wg.Wait()
	}

	if ctx.Err() != nil {
		res.Status = "cancelled"
	}

	// Recompute and persist session summary using a fresh non-cancelled context so
	// partial progress from a cancelled verification is durably saved.
	dbCtx := context.Background()
	view, err := s.updateSessionAfterVerification(dbCtx, sessionID)
	if err != nil {
		return VerifyResult{}, err
	}
	res.Session = view

	pct := 100
	if total > 0 && res.Status == "cancelled" {
		pct = (res.Processed * 100) / total
	}
	s.emitProgress(VerificationProgressEvent{
		Type:        "migration_progress",
		SessionID:   sessionID,
		Operation:   "verify",
		Status:      res.Status,
		Total:       total,
		Completed:   res.Processed,
		Verified:    res.Verified,
		Unverified:  res.Unverified,
		Failed:      res.Failed,
		Unavailable: res.Unavailable,
		Skipped:     skipped,
		Percent:     pct,
	}, true)

	return res, nil
}

func (s *Service) verifySingleArtifact(ctx context.Context, target verifyTarget) (string, error) {
	art := target.artifact
	priorStatus := art.IntegrityStatus
	if priorStatus == "" || priorStatus == IntegrityStatusChecking {
		priorStatus = IntegrityStatusUnchecked
	}

	// Transition artifact to "checking" so live UI reflects active work.
	if err := s.db.UpdateMigrationArtifactIntegrity(ctx, art.ID, IntegrityStatusChecking, "", art.Available, art.VerifiedAt, ""); err != nil {
		if ctx.Err() != nil {
			return priorStatus, ctx.Err()
		}
		return IntegrityStatusFailed, err
	}

	fullPath := filepath.Join(target.set.SetPath, art.ArtifactName)
	status, integrityErr, available, extraWarns, err := verifyArtifactFile(ctx, fullPath, art, target.expected, target.warnings)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		// Revert "checking" back to prior status so resume will re-check it cleanly.
		_ = s.db.UpdateMigrationArtifactIntegrity(context.Background(), art.ID, priorStatus, art.IntegrityError, art.Available, art.VerifiedAt, "")
		return priorStatus, err
	}

	var verifiedAt *time.Time
	if status == IntegrityStatusVerified || status == IntegrityStatusUnverified || status == IntegrityStatusFailed {
		now := time.Now().UTC()
		verifiedAt = &now
	}

	var warningsJSON string
	if len(extraWarns) > 0 {
		b, _ := json.Marshal(extraWarns)
		warningsJSON = string(b)
	}

	if dbErr := s.db.UpdateMigrationArtifactIntegrity(context.Background(), art.ID, status, integrityErr, available, verifiedAt, warningsJSON); dbErr != nil {
		return IntegrityStatusFailed, dbErr
	}
	return status, nil
}

func verifyArtifactFile(
	ctx context.Context,
	fullPath string,
	art db.MigrationArtifact,
	expectedSHA string,
	manifestWarnings []Warning,
) (status, integrityErr string, available bool, warnings []Warning, err error) {
	if err := ctx.Err(); err != nil {
		return "", "", art.Available, nil, err
	}

	fi, statErr := os.Lstat(fullPath)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			return IntegrityStatusUnavailable, "Source file is missing from the backup set.", false, nil, nil
		}
		return IntegrityStatusFailed, fmt.Sprintf("Unable to inspect artifact: %v", statErr), false, nil, nil
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return IntegrityStatusFailed, "Symlink artifacts are not supported for safety reasons.", true, nil, nil
	}
	if !fi.Mode().IsRegular() {
		return IntegrityStatusFailed, "Artifact path is not a regular file.", true, nil, nil
	}

	// Step 1: Compute SHA-256 checksum (read-only, cancellable).
	actualSHA, hashErr := hashFileWithContext(ctx, fullPath)
	if hashErr != nil {
		if errors.Is(hashErr, context.Canceled) || errors.Is(hashErr, context.DeadlineExceeded) {
			return "", "", true, nil, hashErr
		}
		return IntegrityStatusFailed, fmt.Sprintf("Failed to read artifact for checksum: %v", hashErr), true, nil, nil
	}
	if expectedSHA != "" && !strings.EqualFold(actualSHA, expectedSHA) {
		return IntegrityStatusFailed, "SHA-256 checksum mismatch against checksums.sha256.", true, nil, nil
	}

	// Step 2: Format-specific readability verification.
	if art.ArtifactType == ArtifactTypeChecksums {
		_, warns := parseChecksumsFile(fullPath)
		for _, w := range warns {
			if w.Code == "checksums_unreadable" || w.Code == "checksums_invalid_file" || w.Code == "checksums_too_large" || w.Code == "checksums_read_error" {
				return IntegrityStatusFailed, w.Message, true, warns, nil
			}
		}
		return IntegrityStatusUnverified, "", true, warns, nil
	}

	readErr := verifyArtifactFormat(ctx, fullPath, art)
	if readErr != nil {
		if errors.Is(readErr, context.Canceled) || errors.Is(readErr, context.DeadlineExceeded) {
			return "", "", true, nil, readErr
		}
		return IntegrityStatusFailed, readErr.Error(), true, manifestWarnings, nil
	}

	// Step 3: Distinguish verified (checksum matched) from unverified (readable, no checksum).
	if expectedSHA != "" {
		return IntegrityStatusVerified, "", true, manifestWarnings, nil
	}
	return IntegrityStatusUnverified, "", true, manifestWarnings, nil
}

func verifyArtifactFormat(ctx context.Context, fullPath string, art db.MigrationArtifact) error {
	switch art.ArtifactType {
	case ArtifactTypeContainerArchive, ArtifactTypeExtraFiles, ArtifactTypeVMMetadata:
		return verifyTarArchive(ctx, fullPath, art.Compression)
	case ArtifactTypeFlashBackup:
		return verifyZipArchive(ctx, fullPath)
	case ArtifactTypeTemplate:
		return verifyXMLFile(ctx, fullPath)
	case ArtifactTypeConfig:
		return verifyJSONFile(ctx, fullPath)
	default:
		// Logs, markers, and unknown regular files were already read end-to-end by hashFileWithContext.
		return nil
	}
}

func hashFileWithContext(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	buf := make([]byte, verifyReadChunkSize)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, readErr := f.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", readErr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (cr ctxReader) Read(p []byte) (int, error) {
	if err := cr.ctx.Err(); err != nil {
		return 0, err
	}
	return cr.r.Read(p)
}

func verifyTarArchive(ctx context.Context, path, compression string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open archive: %w", err)
	}
	defer f.Close()

	var reader io.Reader = ctxReader{ctx: ctx, r: f}
	switch compression {
	case "none", "":
		// Plain tar stream.
	case "gzip":
		gr, err := gzip.NewReader(reader)
		if err != nil {
			return fmt.Errorf("corrupt gzip archive: %w", err)
		}
		defer gr.Close()
		reader = ctxReader{ctx: ctx, r: gr}
	case "zstd":
		zr, err := zstd.NewReader(reader)
		if err != nil {
			return fmt.Errorf("corrupt zstd archive: %w", err)
		}
		defer zr.Close()
		reader = ctxReader{ctx: ctx, r: zr}
	default:
		return fmt.Errorf("unsupported archive compression %q", compression)
	}

	tr := tar.NewReader(reader)
	entryCount := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			return fmt.Errorf("corrupt tar archive: %w", err)
		}
		entryCount++
		if _, err := io.Copy(io.Discard, ctxReader{ctx: ctx, r: tr}); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			return fmt.Errorf("corrupt tar entry payload: %w", err)
		}
	}
	if entryCount == 0 {
		// Distinguish a legitimately empty tar from random non-tar garbage that happens to hit EOF.
		if info, statErr := f.Stat(); statErr == nil && info.Size() > 0 && compression == "none" && info.Size() < 1024 {
			return fmt.Errorf("corrupt tar archive: file is truncated")
		}
	}
	return nil
}

func verifyZipArchive(ctx context.Context, path string) error {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return fmt.Errorf("corrupt zip archive: %w", err)
	}
	defer zr.Close()

	for _, f := range zr.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return fmt.Errorf("corrupt zip entry %q: %w", f.Name, err)
		}
		_, copyErr := io.Copy(io.Discard, ctxReader{ctx: ctx, r: rc})
		closeErr := rc.Close()
		if copyErr != nil {
			if errors.Is(copyErr, context.Canceled) || errors.Is(copyErr, context.DeadlineExceeded) {
				return copyErr
			}
			return fmt.Errorf("corrupt zip entry %q: %w", f.Name, copyErr)
		}
		if closeErr != nil {
			return fmt.Errorf("corrupt zip entry %q: %w", f.Name, closeErr)
		}
	}
	return nil
}

func verifyXMLFile(ctx context.Context, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open xml template: %w", err)
	}
	defer f.Close()

	dec := xml.NewDecoder(ctxReader{ctx: ctx, r: f})
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := dec.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			return fmt.Errorf("malformed XML template: %w", err)
		}
	}
}

func verifyJSONFile(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open config snapshot: %w", err)
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(ctxReader{ctx: ctx, r: f}, maxConfigFileBytes+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > maxConfigFileBytes {
		return fmt.Errorf("config snapshot exceeds safety size limit")
	}
	if !json.Valid(data) {
		return fmt.Errorf("malformed JSON config snapshot")
	}
	return nil
}

func (s *Service) updateSessionAfterVerification(ctx context.Context, sessionID int64) (SessionView, error) {
	sess, err := s.db.GetMigrationSession(ctx, sessionID)
	if err != nil {
		return SessionView{}, err
	}
	view, err := s.hydrateSession(ctx, sess)
	if err != nil {
		return SessionView{}, err
	}

	summary := computeSessionSummary(view.Schedules, view.Sets, view.Warnings)
	needsAttention := sess.NeedsAttention || summary.ArtifactsFailed > 0 || summary.ArtifactsUnavailable > 0
	if summary.ArtifactsFailed == 0 && summary.ArtifactsUnavailable == 0 &&
		summary.SetsUnavailable == 0 && summary.SetsFailed == 0 && summary.SetsIncomplete == 0 &&
		summary.UnsupportedCount == 0 && !hasWarningSeverity(view.Warnings, WarningSeverityWarning, WarningSeverityError) &&
		sess.Status != SessionStatusSourceUnavailable {
		needsAttention = false
	}

	summaryJSON, _ := json.Marshal(summary)
	sess.SummaryJSON = string(summaryJSON)
	sess.NeedsAttention = needsAttention
	if sess.Status != SessionStatusSourceUnavailable {
		if needsAttention {
			sess.Status = SessionStatusNeedsAttention
		} else {
			sess.Status = SessionStatusDiscovered
		}
	}
	if err := s.db.UpdateMigrationSession(ctx, sess); err != nil {
		return SessionView{}, err
	}

	updated, err := s.db.GetMigrationSession(ctx, sessionID)
	if err != nil {
		return SessionView{}, err
	}
	return s.hydrateSession(ctx, updated)
}

func (s *Service) emitProgress(ev VerificationProgressEvent, reliable bool) {
	if s.broadcaster == nil {
		return
	}
	payload, err := json.Marshal(ev)
	if err != nil {
		return
	}
	if reliable {
		s.broadcaster.Broadcast(payload)
		return
	}
	s.broadcaster.BroadcastLossy(payload)
}
