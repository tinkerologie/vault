package migration

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/docsmeta"
	"github.com/tinkerologie/vault/internal/safepath"
	"github.com/tinkerologie/vault/internal/tempdir"
)

const (
	defaultInPlaceApprovalTTL = 15 * time.Minute
	dockerManTemplatesDir     = "/boot/config/plugins/dockerMan/templates-user"
	containerRestartTimeout   = 30 * time.Second
)

// ContainerLifecycle inspects, stops, and starts Docker containers on the host
// during an approved in-place legacy restore.
type ContainerLifecycle interface {
	IsRunning(ctx context.Context, name string) (running bool, exists bool, err error)
	Stop(ctx context.Context, name string) error
	Start(ctx context.Context, name string) error
}

// InPlaceContainerStop describes a host container that will be stopped before
// in-place extraction and restarted afterward.
type InPlaceContainerStop struct {
	Name    string `json:"name"`
	Exists  bool   `json:"exists"`
	Running bool   `json:"running"`
}

// InPlacePlan is the deterministic review document returned by BuildInPlacePlan
// and cryptographically bound to operator approval via PlanHash.
type InPlacePlan struct {
	SessionID             int64                  `json:"session_id"`
	ArtifactID            int64                  `json:"artifact_id"`
	ArtifactName          string                 `json:"artifact_name"`
	ArtifactType          string                 `json:"artifact_type"`
	SourceIdentity        string                 `json:"source_identity"`
	LegacySource          string                 `json:"legacy_source"`
	ArtifactFingerprint   string                 `json:"artifact_fingerprint"`
	ResolvedTargets       []string               `json:"resolved_targets"`
	ContainersToStop      []InPlaceContainerStop `json:"containers_to_stop"`
	ReplacedPaths         []string               `json:"replaced_paths"`
	MergedPaths           []string               `json:"merged_paths"`
	CreatedPaths          []string               `json:"created_paths"`
	UnsupportedOperations []string               `json:"unsupported_operations"`
	HostLevelEffects      []string               `json:"host_level_effects"`
	UnverifiedWarning     string                 `json:"unverified_warning,omitempty"`
	Warnings              []Warning              `json:"warnings"`
	PlanHash              string                 `json:"plan_hash"`
	GeneratedAt           time.Time              `json:"generated_at"`
}

// ApproveInPlaceRequest is the JSON body for
// POST /api/v1/migrations/appdata/sessions/{id}/artifacts/{artifactId}/inplace-approve.
type ApproveInPlaceRequest struct {
	PlanHash   string `json:"plan_hash"`
	Confirmed  bool   `json:"confirmed"`
	ApprovedBy string `json:"approved_by,omitempty"`
}

// InPlaceApprovalResult is returned when an operator approves an exact in-place plan.
type InPlaceApprovalResult struct {
	ApprovalID int64     `json:"approval_id"`
	SessionID  int64     `json:"session_id"`
	ArtifactID int64     `json:"artifact_id"`
	PlanHash   string    `json:"plan_hash"`
	ApprovedBy string    `json:"approved_by"`
	ApprovedAt time.Time `json:"approved_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// ExecuteInPlaceRequest is the JSON body for
// POST /api/v1/migrations/appdata/sessions/{id}/artifacts/{artifactId}/inplace-restore.
type ExecuteInPlaceRequest struct {
	ApprovalID int64  `json:"approval_id"`
	PlanHash   string `json:"plan_hash,omitempty"`
}

// InPlaceContainerOutcome reports honest stop/restart results for a container.
type InPlaceContainerOutcome struct {
	Name         string `json:"name"`
	WasRunning   bool   `json:"was_running"`
	Stopped      bool   `json:"stopped"`
	Restarted    bool   `json:"restarted"`
	StopError    string `json:"stop_error,omitempty"`
	RestartError string `json:"restart_error,omitempty"`
}

// InPlaceRestoreResult reports the outcome of an approved in-place legacy restore.
type InPlaceRestoreResult struct {
	JobRunID          int64                     `json:"job_run_id"`
	SessionID         int64                     `json:"session_id"`
	ArtifactID        int64                     `json:"artifact_id"`
	ApprovalID        int64                     `json:"approval_id"`
	PlanHash          string                    `json:"plan_hash"`
	ArtifactName      string                    `json:"artifact_name"`
	ArtifactType      string                    `json:"artifact_type"`
	LegacySource      string                    `json:"legacy_source"`
	Status            string                    `json:"status"` // "completed" | "partial"
	FilesRestored     int                       `json:"files_restored"`
	BytesRestored     int64                     `json:"bytes_restored"`
	ResolvedTargets   []string                  `json:"resolved_targets"`
	ContainerOutcomes []InPlaceContainerOutcome `json:"container_outcomes"`
	Warnings          []Warning                 `json:"warnings"`
}

// IsInPlaceEligibleArtifactType reports whether an artifact type is allowed to
// enter in-place host restoration. VM metadata and flash backups are strictly
// alternate-location export-only.
func IsInPlaceEligibleArtifactType(artifactType string) bool {
	switch artifactType {
	case ArtifactTypeContainerArchive, ArtifactTypeTemplate, ArtifactTypeExtraFiles:
		return true
	default:
		return false
	}
}

func inPlaceRefusalReason(artifactType string) string {
	switch artifactType {
	case ArtifactTypeVMMetadata:
		return "VM metadata (vm_meta.tgz) is alternate-location export-only and cannot be restored in place"
	case ArtifactTypeFlashBackup:
		return "flash backup ZIP archives are alternate-location export-only and cannot be restored in place"
	default:
		return fmt.Sprintf("artifact type %q is not eligible for in-place restoration", artifactType)
	}
}

// BuildInPlacePlan inspects a legacy artifact and current host state without
// stopping containers or modifying files, returning an exact write plan and
// deterministic plan_hash for operator review.
func (s *Service) BuildInPlacePlan(ctx context.Context, sessionID, artifactID int64) (InPlacePlan, error) {
	if err := ctx.Err(); err != nil {
		return InPlacePlan{}, ErrOperationCancelled
	}

	plan, _, _, _, _, _, err := s.prepareInPlacePlan(ctx, sessionID, artifactID)
	if err != nil {
		return InPlacePlan{}, err
	}
	return plan, nil
}

// ApproveInPlacePlan validates operator confirmation against a freshly recomputed
// plan and persists a single-use, time-bounded approval record.
func (s *Service) ApproveInPlacePlan(ctx context.Context, sessionID, artifactID int64, req ApproveInPlaceRequest) (InPlaceApprovalResult, error) {
	if err := ctx.Err(); err != nil {
		return InPlaceApprovalResult{}, ErrOperationCancelled
	}
	if !req.Confirmed {
		return InPlaceApprovalResult{}, fmt.Errorf("%w: explicit operator confirmation (confirmed=true) is required", ErrInvalidInput)
	}
	wantHash := strings.TrimSpace(req.PlanHash)
	if wantHash == "" {
		return InPlaceApprovalResult{}, fmt.Errorf("%w: plan_hash is required", ErrInvalidInput)
	}

	plan, _, _, _, _, _, err := s.prepareInPlacePlan(ctx, sessionID, artifactID)
	if err != nil {
		return InPlaceApprovalResult{}, err
	}
	if plan.PlanHash != wantHash {
		return InPlaceApprovalResult{}, fmt.Errorf("%w: reviewed plan hash %s no longer matches current plan %s", ErrApprovalPlanMismatch, wantHash, plan.PlanHash)
	}

	approvedBy := strings.TrimSpace(req.ApprovedBy)
	if approvedBy == "" {
		approvedBy = "operator"
	}

	now := s.inPlaceNow()
	expiresAt := now.Add(s.inPlaceApprovalTTL)
	planBytes, err := json.Marshal(plan)
	if err != nil {
		return InPlaceApprovalResult{}, fmt.Errorf("marshal in-place plan: %w", err)
	}

	rec, err := s.db.CreateMigrationInPlaceApproval(ctx, db.MigrationInPlaceApproval{
		SessionID:  sessionID,
		ArtifactID: artifactID,
		PlanHash:   plan.PlanHash,
		PlanJSON:   string(planBytes),
		ApprovedBy: approvedBy,
		ApprovedAt: &now,
		ExpiresAt:  &expiresAt,
	})
	if err != nil {
		return InPlaceApprovalResult{}, err
	}

	return InPlaceApprovalResult{
		ApprovalID: rec.ID,
		SessionID:  rec.SessionID,
		ArtifactID: rec.ArtifactID,
		PlanHash:   rec.PlanHash,
		ApprovedBy: rec.ApprovedBy,
		ApprovedAt: now,
		ExpiresAt:  expiresAt,
	}, nil
}

// ExecuteInPlaceRestore verifies a valid, unexpired, unconsumed approval against
// a freshly recomputed plan over a staged copy of the archive, atomically consumes
// the approval, stops running containers only after verification, writes safely
// through pinned approved target roots, restores file/dir owners and permissions,
// and always restarts stopped containers (including on error or cancellation).
func (s *Service) ExecuteInPlaceRestore(ctx context.Context, sessionID, artifactID int64, req ExecuteInPlaceRequest) (result InPlaceRestoreResult, retErr error) {
	if err := ctx.Err(); err != nil {
		return InPlaceRestoreResult{}, ErrOperationCancelled
	}
	if req.ApprovalID <= 0 {
		return InPlaceRestoreResult{}, fmt.Errorf("%w: approval_id is required", ErrInvalidInput)
	}

	approval, err := s.db.GetMigrationInPlaceApproval(ctx, req.ApprovalID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return InPlaceRestoreResult{}, ErrNotFound
		}
		return InPlaceRestoreResult{}, err
	}
	if approval.SessionID != sessionID || approval.ArtifactID != artifactID {
		return InPlaceRestoreResult{}, ErrNotFound
	}
	if approval.ConsumedAt != nil {
		return InPlaceRestoreResult{}, ErrApprovalConsumed
	}
	now := s.inPlaceNow()
	if approval.ExpiresAt != nil && now.After(*approval.ExpiresAt) {
		return InPlaceRestoreResult{}, ErrApprovalExpired
	}
	if want := strings.TrimSpace(req.PlanHash); want != "" && want != approval.PlanHash {
		return InPlaceRestoreResult{}, fmt.Errorf("%w: request plan_hash does not match approval", ErrApprovalPlanMismatch)
	}

	// Serialize all live in-place restores across sessions and wait for any
	// prior operation on this session to finish before acquiring the shared
	// runner execution slot.
	unlockLive, err := acquireMutexContext(ctx, &s.liveRestoreMu)
	if err != nil {
		return InPlaceRestoreResult{}, ErrOperationCancelled
	}
	defer unlockLive()

	opCtx, cleanup, err := s.registerExclusiveNamedOperation(ctx, sessionID, "inplace_restore")
	if err != nil {
		return InPlaceRestoreResult{}, err
	}
	defer cleanup()

	if s.executionGate != nil {
		releaseGate, gateErr := s.executionGate.Acquire(opCtx)
		if gateErr != nil {
			if errors.Is(gateErr, context.Canceled) || errors.Is(gateErr, context.DeadlineExceeded) {
				return InPlaceRestoreResult{}, ErrOperationCancelled
			}
			return InPlaceRestoreResult{}, fmt.Errorf("acquire execution slot: %w", gateErr)
		}
		defer releaseGate()
	}

	// Stage the archive into a private temp file on Vault's disk-backed staging
	// location while computing its SHA-256 BEFORE consuming approval or stopping
	// any container. Extraction reads strictly from this verified staged file
	// handle, preventing TOCTOU swaps.
	stagedFile, stagedPath, stageCleanup, stagedSHA, stagedSize, err := s.stageInPlaceArtifact(opCtx, sessionID, artifactID)
	if err != nil {
		return InPlaceRestoreResult{}, err
	}
	defer stageCleanup()

	// Freshly recompute plan against the exact staged copy BEFORE consuming
	// approval or stopping any container.
	freshPlan, art, _, sched, hasSched, policy, err := s.prepareInPlacePlanForSource(opCtx, sessionID, artifactID, stagedPath, stagedSHA, stagedSize)
	if err != nil {
		return InPlaceRestoreResult{}, err
	}
	if freshPlan.PlanHash != approval.PlanHash {
		return InPlaceRestoreResult{}, fmt.Errorf("%w: target state or archive changed after approval", ErrApprovalPlanMismatch)
	}

	// Atomically consume approval so it cannot be replayed concurrently.
	if err := s.db.ConsumeMigrationInPlaceApproval(opCtx, approval.ID, now); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return InPlaceRestoreResult{}, ErrApprovalConsumed
		}
		return InPlaceRestoreResult{}, err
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
		Operation:    "inplace_restore",
		Status:       "running",
		ArtifactID:   art.ID,
		ArtifactName: art.ArtifactName,
		ArtifactType: art.ArtifactType,
		JobRunID:     jobRunID,
	})

	outcomes := make([]InPlaceContainerOutcome, 0, len(freshPlan.ContainersToStop))
	outcomeIdx := make(map[string]int, len(freshPlan.ContainersToStop))
	for _, c := range freshPlan.ContainersToStop {
		outcomeIdx[c.Name] = len(outcomes)
		outcomes = append(outcomes, InPlaceContainerOutcome{
			Name:       c.Name,
			WasRunning: c.Running,
		})
	}

	var stoppedContainers []string
	var restartErrs []error

	// Always restart any container we stopped, even on extraction failure or cancellation.
	restartStopped := func() {
		if len(stoppedContainers) == 0 || s.containerLifecycle == nil {
			return
		}
		restartCtx, cancel := context.WithTimeout(context.Background(), containerRestartTimeout)
		defer cancel()
		for _, name := range stoppedContainers {
			idx := outcomeIdx[name]
			if startErr := s.containerLifecycle.Start(restartCtx, name); startErr != nil {
				outcomes[idx].RestartError = startErr.Error()
				restartErrs = append(restartErrs, fmt.Errorf("restart container %q: %w", name, startErr))
			} else {
				outcomes[idx].Restarted = true
			}
		}
	}

	var stopErr error
	if s.containerLifecycle != nil {
		for _, c := range freshPlan.ContainersToStop {
			if !c.Running {
				continue
			}
			if err := opCtx.Err(); err != nil {
				stopErr = ErrOperationCancelled
				break
			}
			if err := s.containerLifecycle.Stop(opCtx, c.Name); err != nil {
				idx := outcomeIdx[c.Name]
				outcomes[idx].StopError = err.Error()
				stopErr = fmt.Errorf("stop container %q: %w", c.Name, err)
				break
			}
			idx := outcomeIdx[c.Name]
			outcomes[idx].Stopped = true
			stoppedContainers = append(stoppedContainers, c.Name)
		}
	}

	var filesRestored int
	var bytesRestored int64
	var execErr error

	if stopErr != nil {
		execErr = stopErr
	} else {
		resolvedRoot, rootErr := s.resolvedHostRoot()
		if rootErr != nil {
			execErr = rootErr
		} else if _, seekErr := stagedFile.Seek(0, io.SeekStart); seekErr != nil {
			execErr = fmt.Errorf("rewind staged archive: %w", seekErr)
		} else {
			roots := newPinnedTargetRootSet(resolvedRoot, policy)
			defer roots.Close()
			switch art.ArtifactType {
			case ArtifactTypeContainerArchive, ArtifactTypeExtraFiles:
				filesRestored, bytesRestored, execErr = extractTarToPinnedTargetRoots(opCtx, stagedFile, art.Compression, art.ArtifactType, roots)
			case ArtifactTypeTemplate:
				filesRestored, bytesRestored, execErr = copyTemplateToPinnedTargetRoots(opCtx, stagedFile, art.ArtifactName, roots)
			default:
				execErr = ErrInPlaceUnsupported
			}
		}
	}

	// Restart stopped containers BEFORE finalizing JobRun and returning.
	restartStopped()

	warnings := append([]Warning(nil), freshPlan.Warnings...)
	for _, rErr := range restartErrs {
		warnings = append(warnings, Warning{
			Code:     "container_restart_failed",
			Severity: WarningSeverityError,
			Message:  rErr.Error(),
			Subject:  art.ArtifactName,
		})
	}

	if execErr != nil {
		termStatus := "failed"
		if errors.Is(execErr, ErrOperationCancelled) {
			termStatus = "cancelled"
		}
		combinedErr := execErr
		if len(restartErrs) > 0 {
			combinedErr = errors.Join(append([]error{execErr}, restartErrs...)...)
		}
		if jobRunID > 0 {
			_ = s.db.UpdateJobRun(db.JobRun{
				ID:          jobRunID,
				Status:      termStatus,
				ItemsDone:   0,
				ItemsFailed: 1,
				SizeBytes:   bytesRestored,
				Log:         formatInPlaceRunLog(art, termStatus, filesRestored, bytesRestored, outcomes, combinedErr),
			})
		}
		s.emitRestoreProgress(RestoreProgressEvent{
			Type:          "migration_progress",
			SessionID:     sessionID,
			Operation:     "inplace_restore",
			Status:        termStatus,
			ArtifactID:    art.ID,
			ArtifactName:  art.ArtifactName,
			ArtifactType:  art.ArtifactType,
			FilesRestored: filesRestored,
			BytesRestored: bytesRestored,
			JobRunID:      jobRunID,
			Error:         combinedErr.Error(),
		})
		return InPlaceRestoreResult{
			JobRunID:          jobRunID,
			SessionID:         sessionID,
			ArtifactID:        art.ID,
			ApprovalID:        approval.ID,
			PlanHash:          freshPlan.PlanHash,
			ArtifactName:      art.ArtifactName,
			ArtifactType:      art.ArtifactType,
			LegacySource:      freshPlan.LegacySource,
			Status:            termStatus,
			FilesRestored:     filesRestored,
			BytesRestored:     bytesRestored,
			ResolvedTargets:   freshPlan.ResolvedTargets,
			ContainerOutcomes: outcomes,
			Warnings:          nonNilWarnings(warnings),
		}, combinedErr
	}

	finalStatus := "completed"
	if len(restartErrs) > 0 {
		finalStatus = "partial"
	}

	if jobRunID > 0 {
		var runErr error
		if len(restartErrs) > 0 {
			runErr = errors.Join(restartErrs...)
		}
		itemsDone := 1
		itemsFailed := 0
		if finalStatus == "partial" {
			itemsFailed = len(restartErrs)
		}
		_ = s.db.UpdateJobRun(db.JobRun{
			ID:          jobRunID,
			Status:      finalStatus,
			ItemsDone:   itemsDone,
			ItemsFailed: itemsFailed,
			SizeBytes:   bytesRestored,
			Log:         formatInPlaceRunLog(art, finalStatus, filesRestored, bytesRestored, outcomes, runErr),
		})
	}

	errMsg := ""
	if len(restartErrs) > 0 {
		errMsg = errors.Join(restartErrs...).Error()
	}
	s.emitRestoreProgress(RestoreProgressEvent{
		Type:          "migration_progress",
		SessionID:     sessionID,
		Operation:     "inplace_restore",
		Status:        finalStatus,
		ArtifactID:    art.ID,
		ArtifactName:  art.ArtifactName,
		ArtifactType:  art.ArtifactType,
		FilesRestored: filesRestored,
		BytesRestored: bytesRestored,
		JobRunID:      jobRunID,
		Error:         errMsg,
	})

	return InPlaceRestoreResult{
		JobRunID:          jobRunID,
		SessionID:         sessionID,
		ArtifactID:        art.ID,
		ApprovalID:        approval.ID,
		PlanHash:          freshPlan.PlanHash,
		ArtifactName:      art.ArtifactName,
		ArtifactType:      art.ArtifactType,
		LegacySource:      freshPlan.LegacySource,
		Status:            finalStatus,
		FilesRestored:     filesRestored,
		BytesRestored:     bytesRestored,
		ResolvedTargets:   freshPlan.ResolvedTargets,
		ContainerOutcomes: outcomes,
		Warnings:          nonNilWarnings(warnings),
	}, nil
}

func (s *Service) inPlaceNow() time.Time {
	if s.inPlaceClock != nil {
		return s.inPlaceClock().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) resolvedHostRoot() (string, error) {
	root := s.inPlaceHostRoot
	if strings.TrimSpace(root) == "" {
		root = string(filepath.Separator)
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("%w: resolve host root %q: %w", ErrUnsafeInPlaceTarget, root, err)
	}
	return filepath.Clean(resolved), nil
}

type inPlacePolicy struct {
	allowTestTmp bool
	configPath   string
}

func (s *Service) newInPlacePolicy(configPath string) inPlacePolicy {
	root := strings.TrimSpace(s.inPlaceHostRoot)
	return inPlacePolicy{
		allowTestTmp: root != "" && filepath.Clean(root) != string(filepath.Separator),
		configPath:   strings.TrimSpace(configPath),
	}
}

func acquireMutexContext(ctx context.Context, mu *sync.Mutex) (func(), error) {
	if mu.TryLock() {
		var once sync.Once
		return func() { once.Do(mu.Unlock) }, nil
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
			if mu.TryLock() {
				var once sync.Once
				return func() { once.Do(mu.Unlock) }, nil
			}
		}
	}
}

func (s *Service) stageInPlaceArtifact(ctx context.Context, sessionID, artifactID int64) (*os.File, string, func(), string, int64, error) {
	art, err := s.db.GetMigrationArtifact(ctx, artifactID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, "", nil, "", 0, ErrNotFound
		}
		return nil, "", nil, "", 0, err
	}
	if art.SessionID != sessionID {
		return nil, "", nil, "", 0, ErrNotFound
	}
	if !art.Supported || !IsInPlaceEligibleArtifactType(art.ArtifactType) {
		return nil, "", nil, "", 0, fmt.Errorf("%w: %s", ErrInPlaceUnsupported, inPlaceRefusalReason(art.ArtifactType))
	}
	if art.IntegrityStatus == IntegrityStatusFailed {
		detail := art.IntegrityError
		if detail == "" {
			detail = "checksum or archive readability verification failed"
		}
		return nil, "", nil, "", 0, fmt.Errorf("%w: artifact %q (%s)", ErrIntegrityFailed, art.ArtifactName, detail)
	}
	set, err := s.db.GetMigrationSet(ctx, art.SetID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, "", nil, "", 0, ErrNotFound
		}
		return nil, "", nil, "", 0, err
	}
	safeName, err := safepath.NormalizeComponent(art.ArtifactName)
	if err != nil {
		return nil, "", nil, "", 0, fmt.Errorf("%w: unsafe artifact filename %q", ErrHostileArchive, art.ArtifactName)
	}
	resolvedSetPath, err := filepath.EvalSymlinks(set.SetPath)
	if err != nil {
		if os.IsNotExist(err) {
			_ = s.db.UpdateMigrationArtifactIntegrity(ctx, art.ID, IntegrityStatusUnavailable, "backup set directory missing on disk", false, nil, "")
			return nil, "", nil, "", 0, fmt.Errorf("%w: backup set %q is missing on disk", ErrSourceUnavailable, set.SetName)
		}
		return nil, "", nil, "", 0, fmt.Errorf("%w: resolve backup set %q: %w", ErrSourceUnavailable, set.SetName, err)
	}
	setRoot, err := safepath.OpenPinnedDir(resolvedSetPath)
	if err != nil {
		if os.IsNotExist(err) {
			_ = s.db.UpdateMigrationArtifactIntegrity(ctx, art.ID, IntegrityStatusUnavailable, "backup set directory missing on disk", false, nil, "")
			return nil, "", nil, "", 0, fmt.Errorf("%w: backup set %q is missing on disk", ErrSourceUnavailable, set.SetName)
		}
		return nil, "", nil, "", 0, fmt.Errorf("%w: open backup set %q: %w", ErrSourceUnavailable, set.SetName, err)
	}
	defer setRoot.Close()

	fi, err := setRoot.Lstat(safeName)
	if err != nil {
		if os.IsNotExist(err) {
			_ = s.db.UpdateMigrationArtifactIntegrity(ctx, art.ID, IntegrityStatusUnavailable, "artifact file missing on disk", false, nil, "")
			return nil, "", nil, "", 0, fmt.Errorf("%w: artifact %q is missing on disk", ErrSourceUnavailable, art.ArtifactName)
		}
		return nil, "", nil, "", 0, fmt.Errorf("%w: stat artifact %q: %w", ErrSourceUnavailable, art.ArtifactName, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, "", nil, "", 0, fmt.Errorf("%w: artifact %q is not a regular file", ErrHostileArchive, art.ArtifactName)
	}

	src, err := setRoot.Open(safeName)
	if err != nil {
		return nil, "", nil, "", 0, fmt.Errorf("%w: open artifact %q: %w", ErrSourceUnavailable, art.ArtifactName, err)
	}
	defer src.Close()

	// Resolve disk-backed staging directory via Vault's shared tempdir helper,
	// honoring staging_dir_override and avoiding restore targets and the legacy set.
	stageOverride, _ := s.db.GetSetting("staging_dir_override", docsmeta.DefaultFor("staging_dir_override"))
	avoidTargets := []string{resolvedSetPath}
	for _, p := range s.configuredAppdataPaths() {
		if cleaned := filepath.Clean(strings.TrimSpace(p)); cleaned != "" && cleaned != "." {
			avoidTargets = append(avoidTargets, cleaned)
			if resolved, rErr := filepath.EvalSymlinks(cleaned); rErr == nil && resolved != cleaned {
				avoidTargets = append(avoidTargets, resolved)
			}
		}
	}
	stageDir, stageDirCleanup, err := tempdir.CreateRestoreDirOutside(stageOverride, avoidTargets...)
	if err != nil {
		return nil, "", nil, "", 0, fmt.Errorf("create staging directory: %w", err)
	}

	tmp, err := os.CreateTemp(stageDir, "vault-inplace-stage-*")
	if err != nil {
		stageDirCleanup()
		return nil, "", nil, "", 0, fmt.Errorf("create staging file: %w", err)
	}
	tmpPath := tmp.Name()
	_ = os.Chmod(tmpPath, 0o600)
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		stageDirCleanup()
	}

	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(tmp, h), ctxReader{ctx: ctx, r: src})
	if copyErr != nil {
		cleanup()
		if errors.Is(copyErr, context.Canceled) || errors.Is(copyErr, context.DeadlineExceeded) {
			return nil, "", nil, "", 0, ErrOperationCancelled
		}
		return nil, "", nil, "", 0, fmt.Errorf("stage artifact %q: %w", art.ArtifactName, copyErr)
	}
	if _, seekErr := tmp.Seek(0, io.SeekStart); seekErr != nil {
		cleanup()
		return nil, "", nil, "", 0, fmt.Errorf("rewind staged artifact: %w", seekErr)
	}
	return tmp, tmpPath, cleanup, hex.EncodeToString(h.Sum(nil)), n, nil
}

func (s *Service) prepareInPlacePlan(
	ctx context.Context,
	sessionID, artifactID int64,
) (InPlacePlan, db.MigrationArtifact, string, db.MigrationSchedule, bool, inPlacePolicy, error) {
	return s.prepareInPlacePlanForSource(ctx, sessionID, artifactID, "", "", 0)
}

func (s *Service) prepareInPlacePlanForSource(
	ctx context.Context,
	sessionID, artifactID int64,
	stagedPath, stagedSHA string,
	stagedSize int64,
) (InPlacePlan, db.MigrationArtifact, string, db.MigrationSchedule, bool, inPlacePolicy, error) {
	sess, err := s.db.GetMigrationSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, inPlacePolicy{}, ErrNotFound
		}
		return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, inPlacePolicy{}, err
	}
	policy := s.newInPlacePolicy(sess.ConfigPath)

	legacySource, err := resolveLegacySourceKind(sess.SourceKind)
	if err != nil {
		return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, err
	}

	art, err := s.db.GetMigrationArtifact(ctx, artifactID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, ErrNotFound
		}
		return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, err
	}
	if art.SessionID != sessionID {
		return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, ErrNotFound
	}
	if !art.Supported || !IsInPlaceEligibleArtifactType(art.ArtifactType) {
		return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, fmt.Errorf("%w: %s", ErrInPlaceUnsupported, inPlaceRefusalReason(art.ArtifactType))
	}

	set, err := s.db.GetMigrationSet(ctx, art.SetID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, ErrNotFound
		}
		return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, err
	}

	var sched db.MigrationSchedule
	hasSched := false
	if sc, scErr := s.db.GetMigrationSchedule(ctx, sessionID, set.ScheduleKey); scErr == nil {
		sched = sc
		hasSched = true
	}

	if art.IntegrityStatus == IntegrityStatusFailed {
		detail := art.IntegrityError
		if detail == "" {
			detail = "checksum or archive readability verification failed"
		}
		return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, fmt.Errorf("%w: artifact %q (%s)", ErrIntegrityFailed, art.ArtifactName, detail)
	}

	sourcePath := filepath.Join(set.SetPath, art.ArtifactName)
	var (
		actualSHA  string
		sourceSize int64
	)
	if stagedPath != "" {
		sourcePath = stagedPath
		actualSHA = stagedSHA
		sourceSize = stagedSize
	} else {
		fi, statErr := os.Lstat(sourcePath)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				_ = s.db.UpdateMigrationArtifactIntegrity(ctx, art.ID, IntegrityStatusUnavailable, "artifact file missing on disk", false, nil, "")
				return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, fmt.Errorf("%w: artifact %q is missing on disk", ErrSourceUnavailable, art.ArtifactName)
			}
			return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, fmt.Errorf("%w: stat artifact %q: %w", ErrSourceUnavailable, art.ArtifactName, statErr)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, fmt.Errorf("%w: artifact %q is not a regular file", ErrHostileArchive, art.ArtifactName)
		}
		sourceSize = fi.Size()
		actualSHA, err = computeFileSHA256(ctx, sourcePath)
		if err != nil {
			return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, err
		}
	}

	var warnings []Warning
	unverifiedWarning := ""
	if art.SHA256Expected != "" {
		if !strings.EqualFold(actualSHA, strings.TrimSpace(art.SHA256Expected)) {
			now := s.inPlaceNow()
			mismatch := fmt.Sprintf("SHA-256 mismatch: expected %s, got %s", art.SHA256Expected, actualSHA)
			_ = s.db.UpdateMigrationArtifactIntegrity(ctx, art.ID, IntegrityStatusFailed, mismatch, true, &now, "")
			return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, fmt.Errorf("%w: artifact %q: %s", ErrIntegrityFailed, art.ArtifactName, mismatch)
		}
	} else if art.IntegrityStatus != IntegrityStatusVerified {
		unverifiedWarning = fmt.Sprintf("Artifact %q has no SHA-256 checksum in checksums.sha256; in-place restore proceeds without cryptographic checksum verification.", art.ArtifactName)
		warnings = append(warnings, Warning{
			Code:     "unverified_artifact",
			Severity: WarningSeverityWarning,
			Message:  unverifiedWarning,
			Subject:  art.ArtifactName,
		})
	}

	var entries []ArchiveEntry
	switch art.ArtifactType {
	case ArtifactTypeContainerArchive, ArtifactTypeExtraFiles:
		entries, err = browseTarArchive(ctx, sourcePath, art.Compression, true)
	case ArtifactTypeTemplate:
		safeName, compErr := safepath.NormalizeComponent(art.ArtifactName)
		if compErr != nil || !strings.HasSuffix(strings.ToLower(safeName), ".xml") {
			err = fmt.Errorf("%w: unsafe template filename %q", ErrUnsafeInPlaceTarget, art.ArtifactName)
		} else {
			rel := strings.TrimPrefix(path.Join(dockerManTemplatesDir, safeName), "/")
			entries = []ArchiveEntry{{Path: rel, Type: "file", Size: sourceSize}}
		}
	}
	if err != nil {
		return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, err
	}
	if len(entries) == 0 {
		return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, fmt.Errorf("%w: artifact %q contains no restorable entries", ErrInvalidInput, art.ArtifactName)
	}

	resolvedRoot, err := s.resolvedHostRoot()
	if err != nil {
		return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, err
	}

	replacedSet := make(map[string]struct{})
	mergedSet := make(map[string]struct{})
	createdSet := make(map[string]struct{})
	targetRootSet := make(map[string]struct{})

	for _, entry := range entries {
		logicalPath := "/" + strings.TrimPrefix(path.Clean(entry.Path), "/")
		if err := validateInPlaceLogicalPathWithPolicy(art.ArtifactType, logicalPath, policy); err != nil {
			return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, err
		}
		if entry.Type == "symlink" {
			if err := validateInPlaceSymlinkTargetWithPolicy(art.ArtifactType, entry.Path, entry.LinkTarget, policy); err != nil {
				return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, err
			}
		}
		if entry.Type == "hardlink" {
			linkLogical := "/" + strings.TrimPrefix(path.Clean(entry.LinkTarget), "/")
			if err := validateInPlaceLogicalPathWithPolicy(art.ArtifactType, linkLogical, policy); err != nil {
				return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, err
			}
			destRootPrefix, err := approvedRootPrefix(art.ArtifactType, logicalPath, policy)
			if err != nil {
				return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, err
			}
			targetRootPrefix, err := approvedRootPrefix(art.ArtifactType, linkLogical, policy)
			if err != nil {
				return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, err
			}
			if destRootPrefix != targetRootPrefix {
				return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, fmt.Errorf("%w: hardlink %q -> %q crosses approved root boundary", ErrUnsafeInPlaceTarget, logicalPath, linkLogical)
			}
			if _, err := inspectHostTargetNoSymlinks(resolvedRoot, linkLogical); err != nil {
				return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, err
			}
		}

		physicalPath := filepath.Join(resolvedRoot, filepath.FromSlash(strings.TrimPrefix(logicalPath, "/")))
		if pathsOverlap(physicalPath, set.SetPath) || (sched.SourceRoot != "" && pathsOverlap(physicalPath, sched.SourceRoot)) {
			return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, fmt.Errorf("%w: target %q overlaps read-only legacy backup source", ErrUnsafeInPlaceTarget, logicalPath)
		}

		// Inspect every existing path component from host root down to target.
		targetInfo, err := inspectHostTargetNoSymlinks(resolvedRoot, logicalPath)
		if err != nil {
			return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, err
		}

		targetRootSet[resolveTargetRoot(art.ArtifactType, logicalPath)] = struct{}{}

		switch entry.Type {
		case "dir":
			if targetInfo == nil {
				createdSet[logicalPath] = struct{}{}
			} else if targetInfo.IsDir() {
				mergedSet[logicalPath] = struct{}{}
			} else {
				replacedSet[logicalPath] = struct{}{}
			}
		default:
			parentLogical := path.Dir(logicalPath)
			if parentLogical != "/" && parentLogical != "." {
				parentInfo, pErr := inspectHostTargetNoSymlinks(resolvedRoot, parentLogical)
				if pErr != nil {
					return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, pErr
				}
				if parentInfo != nil && parentInfo.IsDir() {
					mergedSet[parentLogical] = struct{}{}
				}
			}
			if targetInfo == nil {
				createdSet[logicalPath] = struct{}{}
			} else {
				replacedSet[logicalPath] = struct{}{}
			}
		}
	}

	containersToStop := []InPlaceContainerStop{}
	hostEffects := []string{}
	switch art.ArtifactType {
	case ArtifactTypeContainerArchive:
		containerName := resolveArtifactContainerName(art)
		if containerName != "" && s.containerLifecycle != nil {
			running, exists, stateErr := s.containerLifecycle.IsRunning(ctx, containerName)
			if stateErr != nil {
				return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, fmt.Errorf("inspect container %q state: %w", containerName, stateErr)
			}
			if running {
				containersToStop = append(containersToStop, InPlaceContainerStop{
					Name:    containerName,
					Exists:  exists,
					Running: true,
				})
				hostEffects = append(hostEffects, fmt.Sprintf("Stops running Docker container %q during extraction and restarts it afterward.", containerName))
			}
		}
		hostEffects = append(hostEffects, "Writes restored container volume data directly to live host paths.")
	case ArtifactTypeTemplate:
		hostEffects = append(hostEffects, fmt.Sprintf("Writes DockerMan XML template directly to %s.", dockerManTemplatesDir))
	case ArtifactTypeExtraFiles:
		hostEffects = append(hostEffects, "Writes restored extra files directly to their original live host paths.")
	}

	plan := InPlacePlan{
		SessionID:             sessionID,
		ArtifactID:            art.ID,
		ArtifactName:          art.ArtifactName,
		ArtifactType:          art.ArtifactType,
		SourceIdentity:        sess.SourceIdentity,
		LegacySource:          legacySource,
		ArtifactFingerprint:   fmt.Sprintf("sha256:%s;size:%d", actualSHA, sourceSize),
		ResolvedTargets:       sortedKeys(targetRootSet),
		ContainersToStop:      containersToStop,
		ReplacedPaths:         sortedKeys(replacedSet),
		MergedPaths:           sortedKeys(mergedSet),
		CreatedPaths:          sortedKeys(createdSet),
		UnsupportedOperations: inPlaceUnsupportedOps(art.ArtifactType),
		HostLevelEffects:      hostEffects,
		UnverifiedWarning:     unverifiedWarning,
		Warnings:              nonNilWarnings(warnings),
		GeneratedAt:           s.inPlaceNow(),
	}
	planHash, err := computeInPlacePlanHash(plan)
	if err != nil {
		return InPlacePlan{}, db.MigrationArtifact{}, "", db.MigrationSchedule{}, false, policy, err
	}
	plan.PlanHash = planHash
	return plan, art, sourcePath, sched, hasSched, policy, nil
}

type inPlacePlanHashPayload struct {
	SessionID             int64                  `json:"session_id"`
	ArtifactID            int64                  `json:"artifact_id"`
	ArtifactName          string                 `json:"artifact_name"`
	ArtifactType          string                 `json:"artifact_type"`
	SourceIdentity        string                 `json:"source_identity"`
	ArtifactFingerprint   string                 `json:"artifact_fingerprint"`
	ResolvedTargets       []string               `json:"resolved_targets"`
	ContainersToStop      []InPlaceContainerStop `json:"containers_to_stop"`
	ReplacedPaths         []string               `json:"replaced_paths"`
	MergedPaths           []string               `json:"merged_paths"`
	CreatedPaths          []string               `json:"created_paths"`
	UnsupportedOperations []string               `json:"unsupported_operations"`
	HostLevelEffects      []string               `json:"host_level_effects"`
}

func computeInPlacePlanHash(p InPlacePlan) (string, error) {
	payload := inPlacePlanHashPayload{
		SessionID:             p.SessionID,
		ArtifactID:            p.ArtifactID,
		ArtifactName:          p.ArtifactName,
		ArtifactType:          p.ArtifactType,
		SourceIdentity:        p.SourceIdentity,
		ArtifactFingerprint:   p.ArtifactFingerprint,
		ResolvedTargets:       p.ResolvedTargets,
		ContainersToStop:      p.ContainersToStop,
		ReplacedPaths:         p.ReplacedPaths,
		MergedPaths:           p.MergedPaths,
		CreatedPaths:          p.CreatedPaths,
		UnsupportedOperations: p.UnsupportedOperations,
		HostLevelEffects:      p.HostLevelEffects,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("hash in-place plan: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func computeFileSHA256(ctx context.Context, filePath string) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", fmt.Errorf("open artifact %q: %w", filePath, err)
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, ctxReader{ctx: ctx, r: f}); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", ErrOperationCancelled
		}
		return "", fmt.Errorf("hash artifact %q: %w", filePath, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func validateInPlaceLogicalPathWithPolicy(artifactType, logicalPath string, policy inPlacePolicy) error {
	if err := safepath.RejectControlChars(logicalPath); err != nil {
		return fmt.Errorf("%w: %w", ErrUnsafeInPlaceTarget, err)
	}
	cleaned := path.Clean(logicalPath)
	if !strings.HasPrefix(cleaned, "/") || cleaned == "/" {
		return fmt.Errorf("%w: target path %q must be a non-root absolute path", ErrUnsafeInPlaceTarget, logicalPath)
	}
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == ".." {
			return fmt.Errorf("%w: target path %q contains traversal segment", ErrUnsafeInPlaceTarget, logicalPath)
		}
	}

	if isDeniedPluginOrConfigPath(cleaned, policy.configPath) {
		return fmt.Errorf("%w: target path %q is inside a protected plugin or migration config path", ErrUnsafeInPlaceTarget, cleaned)
	}

	switch artifactType {
	case ArtifactTypeTemplate:
		if path.Dir(cleaned) != dockerManTemplatesDir {
			return fmt.Errorf("%w: template target %q must reside directly in %s", ErrUnsafeInPlaceTarget, cleaned, dockerManTemplatesDir)
		}
		base := path.Base(cleaned)
		if _, err := safepath.NormalizeComponent(base); err != nil || !strings.HasSuffix(strings.ToLower(base), ".xml") {
			return fmt.Errorf("%w: template filename %q must be a valid .xml basename", ErrUnsafeInPlaceTarget, base)
		}
		return nil

	case ArtifactTypeContainerArchive, ArtifactTypeExtraFiles:
		if safepath.IsDockerVolumeData(cleaned) {
			return nil
		}
		if safepath.IsProtectedSystemPath(cleaned) {
			return fmt.Errorf("%w: target path %q is inside a protected system tree", ErrUnsafeInPlaceTarget, cleaned)
		}
		if cleaned == "/boot" || (strings.HasPrefix(cleaned, "/boot/") && !strings.HasPrefix(cleaned, dockerManTemplatesDir+"/")) {
			return fmt.Errorf("%w: target path %q under /boot is outside %s", ErrUnsafeInPlaceTarget, cleaned, dockerManTemplatesDir)
		}
		if isUnderApprovedDataOrPluginRoot(cleaned, policy.allowTestTmp) {
			return nil
		}
		return fmt.Errorf("%w: target path %q is outside approved host locations (/mnt, %s, or Docker volumes)", ErrUnsafeInPlaceTarget, cleaned, dockerManTemplatesDir)

	default:
		return fmt.Errorf("%w: %s", ErrInPlaceUnsupported, inPlaceRefusalReason(artifactType))
	}
}

func isDeniedPluginOrConfigPath(cleaned, configPath string) bool {
	deniedPrefixes := []string{
		"/boot/config/plugins/vault",
		"/boot/config/plugins/appdata.backup",
		"/boot/config/plugins/appdata.backup.beta",
	}
	for _, prefix := range deniedPrefixes {
		if cleaned == prefix || strings.HasPrefix(cleaned, prefix+"/") {
			return true
		}
	}
	if cfg := strings.TrimSpace(configPath); cfg != "" {
		cfgClean := path.Clean(filepath.ToSlash(cfg))
		if cleaned == cfgClean || strings.HasPrefix(cleaned, cfgClean+"/") {
			return true
		}
		cfgParent := path.Dir(cfgClean)
		if strings.HasPrefix(cfgParent, "/boot/config/plugins/appdata.backup") &&
			(cleaned == cfgParent || strings.HasPrefix(cleaned, cfgParent+"/")) {
			return true
		}
	}
	return false
}

func isUnderApprovedDataOrPluginRoot(cleaned string, allowTestTmp bool) bool {
	if strings.HasPrefix(cleaned, "/mnt/") && cleaned != "/mnt" && cleaned != "/mnt/user" {
		return true
	}
	if strings.HasPrefix(cleaned, dockerManTemplatesDir+"/") {
		return true
	}
	if allowTestTmp && (strings.HasPrefix(cleaned, "/tmp/") || strings.HasPrefix(cleaned, "/private/tmp/")) {
		return true
	}
	return false
}

func validateInPlaceSymlinkTargetWithPolicy(artifactType, memberRelPath, linkTarget string, policy inPlacePolicy) error {
	if err := validateSymlinkTarget(memberRelPath, linkTarget); err != nil {
		return fmt.Errorf("%w: %w", ErrUnsafeInPlaceTarget, err)
	}
	resolved := path.Clean(path.Join("/", path.Dir(memberRelPath), linkTarget))
	if err := validateInPlaceLogicalPathWithPolicy(artifactType, resolved, policy); err != nil {
		return fmt.Errorf("%w: symlink %q -> %q resolves outside approved locations", ErrUnsafeInPlaceTarget, memberRelPath, linkTarget)
	}
	return nil
}

// inspectHostTargetNoSymlinks walks every component of logicalPath under resolvedHostRoot
// using Lstat and refuses if any existing ancestor or the target itself is a symlink
// (or if an intermediate ancestor exists as a non-directory).
// Returns (nil, nil) if the target does not yet exist.
func inspectHostTargetNoSymlinks(resolvedHostRoot, logicalPath string) (os.FileInfo, error) {
	rel := strings.TrimPrefix(path.Clean(logicalPath), "/")
	if rel == "" {
		return nil, fmt.Errorf("%w: empty target path", ErrUnsafeInPlaceTarget)
	}
	parts := strings.Split(rel, "/")
	cur := resolvedHostRoot
	for i, part := range parts {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, nil
			}
			return nil, fmt.Errorf("%w: inspect target %q: %w", ErrUnsafeInPlaceTarget, logicalPath, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%w: target path %q traverses symlink at %q", ErrUnsafeInPlaceTarget, logicalPath, "/"+strings.Join(parts[:i+1], "/"))
		}
		isLast := i == len(parts)-1
		if !isLast && !fi.IsDir() {
			return nil, fmt.Errorf("%w: parent component %q of %q is not a directory", ErrUnsafeInPlaceTarget, "/"+strings.Join(parts[:i+1], "/"), logicalPath)
		}
		if isLast {
			return fi, nil
		}
	}
	return nil, nil
}

var inPlaceChownWarnOnce sync.Once

// pinnedTargetRootSet pins each approved target root directory (e.g.
// /mnt/user/appdata, /var/lib/docker/volumes/<name>/_data, or
// /boot/config/plugins/dockerMan/templates-user) via safepath.OpenPinnedDir
// rather than pinning "/" in production, and walks subdirectories through
// *os.Root.OpenRoot handles so parent directory swaps cannot redirect writes.
type pinnedTargetRootSet struct {
	hostRoot string
	policy   inPlacePolicy
	roots    map[string]*os.Root
}

func newPinnedTargetRootSet(hostRoot string, policy inPlacePolicy) *pinnedTargetRootSet {
	return &pinnedTargetRootSet{
		hostRoot: filepath.Clean(hostRoot),
		policy:   policy,
		roots:    make(map[string]*os.Root),
	}
}

func (p *pinnedTargetRootSet) Close() {
	for k, r := range p.roots {
		_ = r.Close()
		delete(p.roots, k)
	}
}

// approvedRootPrefix returns the approved host root directory that owns
// logicalPath. Production writes are pinned to this specific approved root
// (never "/").
func approvedRootPrefix(artifactType, logicalPath string, policy inPlacePolicy) (string, error) {
	if err := validateInPlaceLogicalPathWithPolicy(artifactType, logicalPath, policy); err != nil {
		return "", err
	}
	cleaned := path.Clean(logicalPath)
	if strings.HasPrefix(cleaned, dockerManTemplatesDir+"/") || cleaned == dockerManTemplatesDir {
		return dockerManTemplatesDir, nil
	}
	if safepath.IsDockerVolumeData(cleaned) {
		parts := strings.Split(strings.TrimPrefix(cleaned, "/"), "/")
		if len(parts) >= 6 {
			return "/" + strings.Join(parts[:6], "/"), nil
		}
	}
	if strings.HasPrefix(cleaned, "/mnt/") {
		parts := strings.Split(strings.TrimPrefix(cleaned, "/"), "/")
		if len(parts) >= 3 && (parts[1] == "user" || parts[1] == "cache") {
			return "/" + strings.Join(parts[:3], "/"), nil
		}
		if len(parts) >= 2 {
			return "/" + strings.Join(parts[:2], "/"), nil
		}
	}
	if policy.allowTestTmp {
		if strings.HasPrefix(cleaned, "/private/tmp/") {
			return "/private/tmp", nil
		}
		if strings.HasPrefix(cleaned, "/tmp/") {
			return "/tmp", nil
		}
	}
	return "", fmt.Errorf("%w: no approved root directory for %q", ErrUnsafeInPlaceTarget, logicalPath)
}

func (p *pinnedTargetRootSet) openApprovedRoot(logicalRoot string) (*os.Root, error) {
	if r, ok := p.roots[logicalRoot]; ok {
		return r, nil
	}
	// Verify no existing component along logicalRoot is a symlink.
	if _, err := inspectHostTargetNoSymlinks(p.hostRoot, logicalRoot); err != nil {
		return nil, err
	}
	physTarget := filepath.Join(p.hostRoot, filepath.FromSlash(strings.TrimPrefix(logicalRoot, "/")))

	// Find the longest existing ancestor, pin it with safepath.OpenPinnedDir,
	// and walk/create missing segments strictly through *os.Root.OpenRoot.
	cur := physTarget
	var missing []string
	for {
		if fi, err := os.Lstat(cur); err == nil {
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
				return nil, fmt.Errorf("%w: approved root ancestor %q is not a real directory", ErrUnsafeInPlaceTarget, logicalRoot)
			}
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return nil, fmt.Errorf("%w: approved root ancestor for %q does not exist", ErrUnsafeInPlaceTarget, logicalRoot)
		}
		seg, err := safepath.NormalizeComponent(filepath.Base(cur))
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrUnsafeInPlaceTarget, err)
		}
		missing = append(missing, seg)
		cur = parent
	}

	root, err := safepath.OpenPinnedDir(cur)
	if err != nil {
		return nil, fmt.Errorf("%w: pin approved root %q: %w", ErrUnsafeInPlaceTarget, logicalRoot, err)
	}
	for i := len(missing) - 1; i >= 0; i-- {
		seg := missing[i]
		next, stepErr := stepPinDir(root, seg, true)
		_ = root.Close()
		if stepErr != nil {
			return nil, stepErr
		}
		root = next
	}
	p.roots[logicalRoot] = root
	return root, nil
}

// stepPinDir checks that seg under parent is not a symlink (creating it when
// create is true and it does not yet exist) and returns a pinned *os.Root for seg.
func stepPinDir(parent *os.Root, seg string, create bool) (*os.Root, error) {
	fi, err := parent.Lstat(seg)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: stat directory %q: %w", ErrUnsafeInPlaceTarget, seg, err)
		}
		if !create {
			return nil, err
		}
		if mkErr := parent.Mkdir(seg, 0o755); mkErr != nil && !os.IsExist(mkErr) {
			return nil, fmt.Errorf("create directory %q: %w", seg, mkErr)
		}
		fi, err = parent.Lstat(seg)
		if err != nil {
			return nil, fmt.Errorf("%w: re-stat directory %q: %w", ErrUnsafeInPlaceTarget, seg, err)
		}
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: directory component %q is a symlink", ErrUnsafeInPlaceTarget, seg)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("%w: component %q is not a directory", ErrUnsafeInPlaceTarget, seg)
	}
	child, err := parent.OpenRoot(seg)
	if err != nil {
		return nil, fmt.Errorf("%w: pin directory %q: %w", ErrUnsafeInPlaceTarget, seg, err)
	}
	return child, nil
}

// openPinnedParent pins the approved root for logicalPath, walks every parent
// directory component via OpenRoot (rejecting symlinks at every step), and
// returns the pinned immediate parent *os.Root along with the single-component
// baseName and a release callback.
func (p *pinnedTargetRootSet) openPinnedParent(
	artifactType, logicalPath string,
	createParents bool,
) (parentRoot *os.Root, baseName string, release func(), err error) {
	logicalRoot, err := approvedRootPrefix(artifactType, logicalPath, p.policy)
	if err != nil {
		return nil, "", nil, err
	}
	approvedRoot, err := p.openApprovedRoot(logicalRoot)
	if err != nil {
		return nil, "", nil, err
	}
	cleaned := path.Clean(logicalPath)
	if cleaned == logicalRoot {
		return approvedRoot, ".", func() {}, nil
	}
	rel := strings.TrimPrefix(cleaned, logicalRoot+"/")
	if rel == "" || rel == cleaned {
		return nil, "", nil, fmt.Errorf("%w: path %q is outside approved root %q", ErrUnsafeInPlaceTarget, logicalPath, logicalRoot)
	}
	parts := strings.Split(rel, "/")
	baseName = parts[len(parts)-1]
	if _, compErr := safepath.NormalizeComponent(baseName); compErr != nil {
		return nil, "", nil, fmt.Errorf("%w: unsafe target name %q", ErrUnsafeInPlaceTarget, baseName)
	}
	if len(parts) == 1 {
		return approvedRoot, baseName, func() {}, nil
	}
	cur := approvedRoot
	owned := false
	for _, seg := range parts[:len(parts)-1] {
		next, stepErr := stepPinDir(cur, seg, createParents)
		if owned {
			_ = cur.Close()
		}
		if stepErr != nil {
			return nil, "", nil, stepErr
		}
		cur = next
		owned = true
	}
	return cur, baseName, func() {
		if owned {
			_ = cur.Close()
		}
	}, nil
}

type deferredDirMeta struct {
	logicalPath string
	mode        fs.FileMode
	uid         int
	gid         int
	modTime     time.Time
}

func bestEffortLchown(root *os.Root, name string, uid, gid int) {
	if uid < 0 && gid < 0 {
		return
	}
	if err := root.Lchown(name, uid, gid); err != nil {
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.ENOSYS) {
			inPlaceChownWarnOnce.Do(func() {
				log.Printf("migration: in-place restore: could not set ownership of %s to %d:%d: %v (continuing with daemon owner)", name, uid, gid, err)
			})
			return
		}
		inPlaceChownWarnOnce.Do(func() {
			log.Printf("migration: in-place restore: could not set ownership of %s to %d:%d: %v", name, uid, gid, err)
		})
	}
}

func applyPinnedEntryMeta(root *os.Root, name string, mode fs.FileMode, uid, gid int, modTime time.Time, isSymlink bool) {
	bestEffortLchown(root, name, uid, gid)
	if isSymlink {
		return
	}
	if mode != 0 {
		_ = root.Chmod(name, mode.Perm())
	}
	if !modTime.IsZero() {
		_ = root.Chtimes(name, modTime, modTime)
	}
}

func writeFileInPinnedParent(ctx context.Context, parentRoot *os.Root, baseName string, r io.Reader, mode fs.FileMode) (int64, error) {
	// Refuse overwriting a symlink at the target name.
	if fi, err := parentRoot.Lstat(baseName); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return 0, fmt.Errorf("%w: target %q is a symlink", ErrUnsafeInPlaceTarget, baseName)
		}
		_ = parentRoot.Remove(baseName)
	}
	// Ensure owner read/write bits during creation so read-only archived files
	// can still be written before final Chmod restores their exact mode.
	createPerm := (mode.Perm()) | 0o600
	out, err := parentRoot.OpenFile(baseName, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, createPerm)
	if err != nil {
		return 0, fmt.Errorf("create file %q: %w", baseName, err)
	}
	n, copyErr := io.Copy(out, ctxReader{ctx: ctx, r: r})
	closeErr := out.Close()
	if copyErr != nil {
		if errors.Is(copyErr, context.Canceled) || errors.Is(copyErr, context.DeadlineExceeded) {
			return n, ErrOperationCancelled
		}
		return n, fmt.Errorf("write file %q: %w", baseName, copyErr)
	}
	if closeErr != nil {
		return n, fmt.Errorf("close file %q: %w", baseName, closeErr)
	}
	return n, nil
}

func extractTarToPinnedTargetRoots(
	ctx context.Context,
	src io.Reader,
	compression, artifactType string,
	roots *pinnedTargetRootSet,
) (int, int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, ErrOperationCancelled
	}

	reader, closeReader, err := openCompressedReader(ctx, src, compression)
	if err != nil {
		return 0, 0, err
	}
	defer closeReader()

	tr := tar.NewReader(reader)
	filesRestored := 0
	var bytesRestored int64
	var deferredDirs []deferredDirMeta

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
		normPath, _, skipRoot, err := validateArchiveMemberPath(hdr.Name, isDir, true)
		if err != nil {
			return filesRestored, bytesRestored, err
		}
		if skipRoot {
			continue
		}

		logicalPath := "/" + normPath
		if err := validateInPlaceLogicalPathWithPolicy(artifactType, logicalPath, roots.policy); err != nil {
			return filesRestored, bytesRestored, err
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			parentRoot, baseName, release, err := roots.openPinnedParent(artifactType, logicalPath, true)
			if err != nil {
				return filesRestored, bytesRestored, err
			}
			if baseName != "." {
				child, stepErr := stepPinDir(parentRoot, baseName, true)
				release()
				if stepErr != nil {
					return filesRestored, bytesRestored, fmt.Errorf("create dir %q: %w", logicalPath, stepErr)
				}
				_ = child.Close()
			} else {
				release()
			}
			deferredDirs = append(deferredDirs, deferredDirMeta{
				logicalPath: logicalPath,
				mode:        fs.FileMode(hdr.Mode),
				uid:         hdr.Uid,
				gid:         hdr.Gid,
				modTime:     hdr.ModTime,
			})

		case tar.TypeReg:
			if hdr.Size > maxRestoreSingleFileBytes {
				return filesRestored, bytesRestored, fmt.Errorf("%w: file %q exceeds size cap", ErrHostileArchive, logicalPath)
			}
			parentRoot, baseName, release, err := roots.openPinnedParent(artifactType, logicalPath, true)
			if err != nil {
				return filesRestored, bytesRestored, err
			}
			n, writeErr := writeFileInPinnedParent(ctx, parentRoot, baseName, tr, fs.FileMode(hdr.Mode))
			if writeErr == nil {
				applyPinnedEntryMeta(parentRoot, baseName, fs.FileMode(hdr.Mode), hdr.Uid, hdr.Gid, hdr.ModTime, false)
			}
			release()
			if writeErr != nil {
				return filesRestored, bytesRestored, writeErr
			}
			filesRestored++
			bytesRestored += n

		case tar.TypeSymlink:
			if err := validateInPlaceSymlinkTargetWithPolicy(artifactType, normPath, hdr.Linkname, roots.policy); err != nil {
				return filesRestored, bytesRestored, err
			}
			parentRoot, baseName, release, err := roots.openPinnedParent(artifactType, logicalPath, true)
			if err != nil {
				return filesRestored, bytesRestored, err
			}
			_ = parentRoot.Remove(baseName)
			symErr := parentRoot.Symlink(hdr.Linkname, baseName)
			if symErr == nil {
				applyPinnedEntryMeta(parentRoot, baseName, 0, hdr.Uid, hdr.Gid, time.Time{}, true)
			}
			release()
			if symErr != nil {
				return filesRestored, bytesRestored, fmt.Errorf("create symlink %q: %w", logicalPath, symErr)
			}
			filesRestored++

		case tar.TypeLink:
			targetNorm, _, skipTarget, err := validateArchiveMemberPath(hdr.Linkname, false, true)
			if err != nil || skipTarget {
				return filesRestored, bytesRestored, fmt.Errorf("%w: unsafe hardlink target %q", ErrHostileArchive, hdr.Linkname)
			}
			targetLogical := "/" + targetNorm
			destRootPrefix, err := approvedRootPrefix(artifactType, logicalPath, roots.policy)
			if err != nil {
				return filesRestored, bytesRestored, err
			}
			targetRootPrefix, err := approvedRootPrefix(artifactType, targetLogical, roots.policy)
			if err != nil {
				return filesRestored, bytesRestored, err
			}
			if destRootPrefix != targetRootPrefix {
				return filesRestored, bytesRestored, fmt.Errorf("%w: hardlink %q -> %q crosses approved root boundary", ErrUnsafeInPlaceTarget, logicalPath, targetLogical)
			}
			// Verify target parent and create/verify dest parent without symlinks.
			tParent, tBase, tRelease, err := roots.openPinnedParent(artifactType, targetLogical, false)
			if err != nil {
				return filesRestored, bytesRestored, err
			}
			tInfo, tStatErr := tParent.Lstat(tBase)
			tRelease()
			if tStatErr != nil || tInfo.Mode()&os.ModeSymlink != 0 {
				return filesRestored, bytesRestored, fmt.Errorf("%w: unsafe hardlink target %q", ErrUnsafeInPlaceTarget, targetLogical)
			}
			dParent, dBase, dRelease, err := roots.openPinnedParent(artifactType, logicalPath, true)
			if err != nil {
				return filesRestored, bytesRestored, err
			}
			_ = dParent.Remove(dBase)
			dRelease()

			approvedRoot, err := roots.openApprovedRoot(destRootPrefix)
			if err != nil {
				return filesRestored, bytesRestored, err
			}
			targetRel := strings.TrimPrefix(path.Clean(targetLogical), destRootPrefix+"/")
			destRel := strings.TrimPrefix(path.Clean(logicalPath), destRootPrefix+"/")
			if err := approvedRoot.Link(targetRel, destRel); err != nil {
				return filesRestored, bytesRestored, fmt.Errorf("create hardlink %q -> %q: %w", logicalPath, targetLogical, err)
			}
			filesRestored++

		default:
			return filesRestored, bytesRestored, fmt.Errorf("%w: unsupported tar entry type %q for %q", ErrHostileArchive, string(hdr.Typeflag), hdr.Name)
		}
	}

	// Apply directory ownership, final permissions, and modification times
	// bottom-up (deepest directories first) so restrictive modes like 0o555
	// do not block updates to nested entries.
	sort.SliceStable(deferredDirs, func(i, j int) bool {
		di := strings.Count(deferredDirs[i].logicalPath, "/")
		dj := strings.Count(deferredDirs[j].logicalPath, "/")
		if di != dj {
			return di > dj
		}
		return len(deferredDirs[i].logicalPath) > len(deferredDirs[j].logicalPath)
	})
	for _, d := range deferredDirs {
		parentRoot, baseName, release, err := roots.openPinnedParent(artifactType, d.logicalPath, false)
		if err != nil {
			continue
		}
		applyPinnedEntryMeta(parentRoot, baseName, d.mode, d.uid, d.gid, d.modTime, false)
		release()
	}

	return filesRestored, bytesRestored, nil
}

func copyTemplateToPinnedTargetRoots(ctx context.Context, src io.Reader, artifactName string, roots *pinnedTargetRootSet) (int, int64, error) {
	safeName, err := safepath.NormalizeComponent(artifactName)
	if err != nil || !strings.HasSuffix(strings.ToLower(safeName), ".xml") {
		return 0, 0, fmt.Errorf("%w: unsafe template name %q", ErrUnsafeInPlaceTarget, artifactName)
	}
	logicalPath := path.Join(dockerManTemplatesDir, safeName)
	parentRoot, baseName, release, err := roots.openPinnedParent(ArtifactTypeTemplate, logicalPath, true)
	if err != nil {
		return 0, 0, err
	}
	defer release()

	n, err := writeFileInPinnedParent(ctx, parentRoot, baseName, src, 0o644)
	if err != nil {
		return 0, 0, err
	}
	_ = parentRoot.Chmod(baseName, 0o644) // #nosec G302 -- Unraid's Docker page reads templates; they are 0644 there
	return 1, n, nil
}

func resolveArtifactContainerName(art db.MigrationArtifact) string {
	if name := strings.TrimSpace(art.ContainerName); name != "" {
		return name
	}
	name := art.ArtifactName
	for _, ext := range []string{".tar.zst", ".tar.gz", ".tgz", ".tar"} {
		if strings.HasSuffix(strings.ToLower(name), ext) {
			return name[:len(name)-len(ext)]
		}
	}
	return name
}

func resolveTargetRoot(artifactType, logicalPath string) string {
	if artifactType == ArtifactTypeTemplate {
		return logicalPath
	}
	parts := strings.Split(strings.TrimPrefix(path.Clean(logicalPath), "/"), "/")
	if len(parts) >= 4 && parts[0] == "mnt" && (parts[1] == "user" || parts[1] == "cache") {
		return "/" + strings.Join(parts[:4], "/")
	}
	if len(parts) >= 3 && parts[0] == "mnt" {
		return "/" + strings.Join(parts[:3], "/")
	}
	return path.Dir(logicalPath)
}

func inPlaceUnsupportedOps(artifactType string) []string {
	switch artifactType {
	case ArtifactTypeContainerArchive:
		return []string{
			"Docker image will not be pulled or loaded.",
			"Docker container will not be recreated or reconfigured.",
			"Existing files not present in the archive are preserved (overlay merge).",
		}
	case ArtifactTypeTemplate:
		return []string{
			"Docker container will not be created, recreated, or started from the template.",
		}
	case ArtifactTypeExtraFiles:
		return []string{
			"No Docker containers or host services will be stopped or restarted automatically.",
			"Existing files not present in the archive are preserved (overlay merge).",
		}
	default:
		return []string{}
	}
}

func sortedKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func formatInPlaceRunLog(
	art db.MigrationArtifact,
	status string,
	files int,
	bytes int64,
	outcomes []InPlaceContainerOutcome,
	runErr error,
) string {
	var b strings.Builder
	fmt.Fprintf(&b, "In-place legacy restore of %s (%s) %s (%d file(s), %d bytes).", art.ArtifactName, art.ArtifactType, status, files, bytes)
	for _, c := range outcomes {
		fmt.Fprintf(&b, " Container %s: stopped=%t restarted=%t", c.Name, c.Stopped, c.Restarted)
		if c.StopError != "" {
			fmt.Fprintf(&b, " stop_error=%q", c.StopError)
		}
		if c.RestartError != "" {
			fmt.Fprintf(&b, " restart_error=%q", c.RestartError)
		}
		b.WriteString(".")
	}
	if runErr != nil {
		fmt.Fprintf(&b, " Error: %v", runErr)
	}
	return b.String()
}
