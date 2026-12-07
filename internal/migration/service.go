package migration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// EventBroadcaster publishes session-scoped progress events (e.g. via ws.Hub).
type EventBroadcaster interface {
	Broadcast(msg []byte)
	BroadcastLossy(msg []byte)
}

// ExecutionGate serializes live host mutations (such as approved in-place
// legacy restores) against Vault's main backup/restore runner execution slot.
type ExecutionGate interface {
	Acquire(ctx context.Context) (release func(), err error)
}

// Option configures a migration Service.
type Option func(*Service)

// WithPluginCandidates overrides the well-known plugin config paths searched during auto-discovery.
func WithPluginCandidates(candidates []PluginCandidate) Option {
	return func(s *Service) {
		s.candidates = append([]PluginCandidate(nil), candidates...)
	}
}

// WithBroadcaster attaches an optional WebSocket event broadcaster for progress notifications.
func WithBroadcaster(b EventBroadcaster) Option {
	return func(s *Service) {
		s.broadcaster = b
	}
}

// WithVerifyConcurrency sets the maximum concurrent verification workers (default 2).
func WithVerifyConcurrency(n int) Option {
	return func(s *Service) {
		if n > 0 {
			s.verifyConcurrency = n
		}
	}
}

// WithContainerLister injects a Docker container lister for Production Job reconstruction
// and Stale Item detection (#761).
func WithContainerLister(lister ContainerLister) Option {
	return func(s *Service) {
		s.containers = lister
	}
}

// WithScheduleReloader injects the scheduler reload hook invoked after
// creating or updating migrated Jobs.
func WithScheduleReloader(fn func() error) Option {
	return func(s *Service) {
		s.schedReload = fn
	}
}

// WithContainerLifecycle injects Docker container inspection/stop/start hooks
// used by in-place legacy restoration (#764).
func WithContainerLifecycle(lc ContainerLifecycle) Option {
	return func(s *Service) {
		s.containerLifecycle = lc
	}
}

// WithInPlaceHostRoot overrides the host root filesystem directory used when
// resolving and pinning in-place legacy restore targets (defaults to "/").
// Intended for isolated tests while preserving full logical path-policy and symlink checks.
func WithInPlaceHostRoot(root string) Option {
	return func(s *Service) {
		if strings.TrimSpace(root) != "" {
			s.inPlaceHostRoot = filepath.Clean(root)
		}
	}
}

// WithInPlaceClock overrides the clock used for approval timestamps and expiry (#764).
func WithInPlaceClock(clock func() time.Time) Option {
	return func(s *Service) {
		if clock != nil {
			s.inPlaceClock = clock
		}
	}
}

// WithInPlaceApprovalTTL overrides the validity window for in-place restore approvals (#764).
func WithInPlaceApprovalTTL(ttl time.Duration) Option {
	return func(s *Service) {
		if ttl > 0 {
			s.inPlaceApprovalTTL = ttl
		}
	}
}

// WithExecutionGate injects a shared execution slot gate (typically backed by
// *runner.Runner) so live in-place restores cannot overlap with native backups
// or restores.
func WithExecutionGate(gate ExecutionGate) Option {
	return func(s *Service) {
		s.executionGate = gate
	}
}

// WithBaseContext sets the parent lifecycle context for background migration
// operations (such as asynchronous verification). Cancelling ctx cancels all
// background migration work.
func WithBaseContext(ctx context.Context) Option {
	return func(s *Service) {
		if ctx != nil {
			if s.baseCancel != nil {
				s.baseCancel()
			}
			s.baseCtx, s.baseCancel = context.WithCancel(ctx)
		}
	}
}

type activeOp struct {
	id     uint64
	name   string
	cancel context.CancelFunc
	done   chan struct{}
}

// Service coordinates AppData Backup discovery, inventory persistence, verification, browsing, reconstruction, validation, and cancellation.
type Service struct {
	db                 *db.DB
	candidates         []PluginCandidate
	broadcaster        EventBroadcaster
	verifyConcurrency  int
	containers         ContainerLister
	containerLifecycle ContainerLifecycle
	inPlaceHostRoot    string
	inPlaceClock       func() time.Time
	inPlaceApprovalTTL time.Duration
	schedReload        func() error
	executionGate      ExecutionGate

	baseCtx    context.Context
	baseCancel context.CancelFunc

	liveRestoreMu sync.Mutex
	mu            sync.Mutex
	nextOpID      uint64
	cancels       map[int64]activeOp
	bgWG          sync.WaitGroup
}

// NewService creates a new migration Service backed by database.
func NewService(database *db.DB, opts ...Option) *Service {
	baseCtx, baseCancel := context.WithCancel(context.Background())
	s := &Service{
		db:                 database,
		candidates:         DefaultPluginCandidates(),
		verifyConcurrency:  defaultVerifyConcurrency,
		inPlaceHostRoot:    string(filepath.Separator),
		inPlaceClock:       time.Now,
		inPlaceApprovalTTL: defaultInPlaceApprovalTTL,
		baseCtx:            baseCtx,
		baseCancel:         baseCancel,
		cancels:            make(map[int64]activeOp),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

func (s *Service) baseContext() context.Context {
	if s.baseCtx != nil {
		return s.baseCtx
	}
	return context.Background()
}

// CancelBackground cancels the service's lifecycle context and any in-flight
// operations so background migration work begins shutting down immediately.
func (s *Service) CancelBackground() {
	if s.baseCancel != nil {
		s.baseCancel()
	}
	s.mu.Lock()
	for _, op := range s.cancels {
		if op.cancel != nil {
			op.cancel()
		}
	}
	s.mu.Unlock()
}

// WaitBackground waits for any active background migration operations to finish.
func (s *Service) WaitBackground() {
	s.bgWG.Wait()
}

// Close cancels all background migration operations and waits for them to finish.
func (s *Service) Close() {
	s.CancelBackground()
	s.WaitBackground()
}

// Detect inspects well-known local AppData Backup plugin configuration paths without mutating state.
func (s *Service) Detect(ctx context.Context) (DetectResult, error) {
	if err := ctx.Err(); err != nil {
		return DetectResult{}, ErrOperationCancelled
	}
	res := DetectResult{
		Sources: []DetectedSource{},
	}
	for _, cand := range s.candidates {
		if err := ctx.Err(); err != nil {
			return DetectResult{}, ErrOperationCancelled
		}
		if _, err := os.Lstat(cand.ConfigPath); err != nil {
			continue
		}
		ds := DetectedSource{
			SourceKind: cand.SourceKind,
			ConfigPath: cand.ConfigPath,
			Schedules:  []DetectedScheduleSummary{},
			Warnings:   []Warning{},
		}
		parsed, err := ParseConfigFile(cand.ConfigPath)
		if err != nil {
			ds.Readable = false
			ds.Warnings = append(ds.Warnings, Warning{
				Code:     "config_unreadable",
				Severity: WarningSeverityError,
				Message:  fmt.Sprintf("Detected %s configuration could not be parsed safely.", cand.SourceKind),
				Subject:  cand.SourceKind,
			})
		} else {
			ds.Readable = true
			ds.Warnings = append(ds.Warnings, parsed.Warnings...)
			for _, sched := range parsed.Schedules {
				accessible := false
				if sched.Destination != "" {
					if fi, statErr := os.Stat(sched.Destination); statErr == nil && fi.IsDir() {
						accessible = true
					}
				}
				ds.Schedules = append(ds.Schedules, DetectedScheduleSummary{
					ScheduleKey: sched.ScheduleKey,
					Label:       sched.Label,
					SourceRoot:  sched.Destination,
					Accessible:  accessible,
				})
			}
		}
		res.Sources = append(res.Sources, ds)
	}
	res.Detected = len(res.Sources) > 0
	return res, nil
}

// Discover performs automatic or manual AppData Backup discovery, persists or resumes
// the MigrationSession by stable source identity, and returns the hydrated SessionView.
func (s *Service) Discover(ctx context.Context, req DiscoverRequest) (SessionView, error) {
	if err := ctx.Err(); err != nil {
		return SessionView{}, ErrOperationCancelled
	}

	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		if strings.TrimSpace(req.ConfigPath) != "" || strings.TrimSpace(req.SourcePath) != "" {
			mode = "manual"
		} else {
			mode = "auto"
		}
	}

	var (
		sourceKind string
		configPath string
		schedules  []ScheduleSettingsSummary
		warnings   []Warning
	)

	switch mode {
	case "auto":
		found := false
		for _, cand := range s.candidates {
			if _, err := os.Lstat(cand.ConfigPath); err != nil {
				continue
			}
			parsed, err := ParseConfigFile(cand.ConfigPath)
			if err != nil {
				return SessionView{}, fmt.Errorf("parse detected config: %w", err)
			}
			sourceKind = cand.SourceKind
			configPath = filepath.Clean(cand.ConfigPath)
			schedules = parsed.Schedules
			warnings = append(warnings, parsed.Warnings...)
			found = true
			break
		}
		if !found {
			return SessionView{}, fmt.Errorf("%w: no local AppData Backup configuration found", ErrSourceNotFound)
		}

	case "manual":
		cfgRaw := strings.TrimSpace(req.ConfigPath)
		srcRaw := strings.TrimSpace(req.SourcePath)
		if cfgRaw == "" && srcRaw == "" {
			return SessionView{}, fmt.Errorf("%w: provide config_path or source_path for manual discovery", ErrInvalidInput)
		}
		sourceKind = SourceKindManual

		if cfgRaw != "" {
			validCfg, err := ValidateConfigPath(cfgRaw)
			if err != nil {
				return SessionView{}, err
			}
			parsed, err := ParseConfigFile(validCfg)
			if err != nil {
				return SessionView{}, err
			}
			configPath = validCfg
			schedules = parsed.Schedules
			warnings = append(warnings, parsed.Warnings...)
		}

		if srcRaw != "" {
			validSrc, err := ValidateSourceDir(srcRaw)
			if err != nil {
				return SessionView{}, err
			}
			if len(schedules) == 0 {
				schedules = []ScheduleSettingsSummary{{
					ScheduleKey: "main",
					Label:       "Manual backup source",
					Destination: validSrc,
				}}
			} else {
				// Override main schedule destination with validated manual source path.
				schedules[0].Destination = validSrc
			}
		}

	default:
		return SessionView{}, fmt.Errorf("%w: mode must be \"auto\" or \"manual\"", ErrInvalidInput)
	}

	sourceRoots := make([]string, 0, len(schedules))
	for _, sc := range schedules {
		sourceRoots = append(sourceRoots, sc.Destination)
	}
	identity := ComputeSourceIdentity(sourceKind, configPath, sourceRoots)

	// Create or resume session row first so we have a stable session ID for cancellation tracking.
	sess, err := s.db.UpsertMigrationSession(ctx, db.MigrationSession{
		SourceIdentity: identity,
		SourceKind:     sourceKind,
		ConfigPath:     configPath,
		Status:         SessionStatusDiscovered,
	})
	if err != nil {
		return SessionView{}, fmt.Errorf("persist migration session: %w", err)
	}

	opCtx, cleanup := s.registerNamedOperation(ctx, sess.ID, "discover")
	defer cleanup()

	return s.syncSessionInventory(opCtx, sess, schedules, warnings)
}

// RefreshSession re-scans a persisted MigrationSession's config (if present) and backup sets.
// Source loss marks sets unavailable and flags needs_attention without erasing prior history.
func (s *Service) RefreshSession(ctx context.Context, id int64) (SessionView, error) {
	sess, err := s.db.GetMigrationSession(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return SessionView{}, ErrNotFound
		}
		return SessionView{}, err
	}

	opCtx, cleanup := s.registerNamedOperation(ctx, sess.ID, "refresh")
	defer cleanup()

	existingSchedules, err := s.db.ListMigrationSchedules(opCtx, sess.ID)
	if err != nil {
		return SessionView{}, err
	}

	var schedules []ScheduleSettingsSummary
	var warnings []Warning

	if sess.ConfigPath != "" {
		parsed, parseErr := ParseConfigFile(sess.ConfigPath)
		if parseErr != nil {
			warnings = append(warnings, Warning{
				Code:     "config_unavailable",
				Severity: WarningSeverityError,
				Message:  fmt.Sprintf("Configuration file %q is currently unavailable; retaining previously recorded schedules.", sess.ConfigPath),
				Subject:  "config",
			})
			schedules = schedulesFromDB(existingSchedules)
		} else {
			schedules = parsed.Schedules
			warnings = append(warnings, parsed.Warnings...)
			// If manual discovery overrode main schedule's source root, preserve the stored root.
			if sess.SourceKind == SourceKindManual && len(existingSchedules) > 0 && len(schedules) > 0 {
				if existingSchedules[0].SourceRoot != "" {
					schedules[0].Destination = existingSchedules[0].SourceRoot
				}
			}
		}
	} else {
		schedules = schedulesFromDB(existingSchedules)
	}

	return s.syncSessionInventory(opCtx, sess, schedules, warnings)
}

// CancelOperation cancels an in-flight discovery or refresh operation for the given session.
func (s *Service) CancelOperation(ctx context.Context, id int64) (bool, error) {
	if _, err := s.db.GetMigrationSession(ctx, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return false, ErrNotFound
		}
		return false, err
	}
	s.mu.Lock()
	op, ok := s.cancels[id]
	s.mu.Unlock()
	if ok && op.cancel != nil {
		op.cancel()
		return true, nil
	}
	return false, nil
}

// ListSessions returns all persisted migration sessions ordered by most recently updated.
func (s *Service) ListSessions(ctx context.Context) ([]SessionListItem, error) {
	rows, err := s.db.ListMigrationSessions(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]SessionListItem, 0, len(rows))
	for _, row := range rows {
		var summary SessionSummary
		_ = json.Unmarshal([]byte(row.SummaryJSON), &summary)
		hasImportedHistory, hasLinkedVaultJob := s.sessionConversionFlags(ctx, row.ID)
		out = append(out, SessionListItem{
			ID:                 row.ID,
			SourceIdentity:     row.SourceIdentity,
			SourceKind:         row.SourceKind,
			ConfigPath:         row.ConfigPath,
			Status:             row.Status,
			NeedsAttention:     row.NeedsAttention,
			HasImportedHistory: hasImportedHistory,
			HasLinkedVaultJob:  hasLinkedVaultJob,
			Summary:            summary,
			CreatedAt:          row.CreatedAt,
			UpdatedAt:          row.UpdatedAt,
		})
	}
	return out, nil
}

func (s *Service) sessionConversionFlags(ctx context.Context, sessionID int64) (hasImportedHistory bool, hasLinkedVaultJob bool) {
	schedules, err := s.db.ListMigrationSchedules(ctx, sessionID)
	if err != nil || len(schedules) == 0 {
		return false, false
	}
	legacyCount := 0
	legacyLinkedCount := 0
	allLinked := true
	for _, sc := range schedules {
		hasLegacy := false
		if sc.LegacyJobID > 0 {
			if _, err := s.db.GetJobContext(ctx, sc.LegacyJobID); err == nil {
				hasLegacy = true
				legacyCount++
			}
		}
		hasProd := false
		if sc.ProductionJobID > 0 {
			if _, err := s.db.GetJobContext(ctx, sc.ProductionJobID); err == nil {
				hasProd = true
			}
		}
		if hasLegacy && hasProd {
			legacyLinkedCount++
		}
		if !hasProd {
			allLinked = false
		}
	}
	if legacyCount > 0 {
		return true, legacyLinkedCount == legacyCount
	}
	return false, allLinked
}

// GetSession returns the full hydrated SessionView for a persisted session.
func (s *Service) GetSession(ctx context.Context, id int64) (SessionView, error) {
	sess, err := s.db.GetMigrationSession(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return SessionView{}, ErrNotFound
		}
		return SessionView{}, err
	}
	return s.hydrateSession(ctx, sess)
}

func (s *Service) activeOperationName(sessionID int64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if op, ok := s.cancels[sessionID]; ok {
		return op.name
	}
	return ""
}

func (s *Service) registerNamedOperation(parent context.Context, sessionID int64, name string) (context.Context, func()) {
	opCtx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	s.mu.Lock()
	s.nextOpID++
	myID := s.nextOpID
	if prev, ok := s.cancels[sessionID]; ok && prev.cancel != nil {
		prev.cancel()
	}
	s.cancels[sessionID] = activeOp{id: myID, name: name, cancel: cancel, done: done}
	s.mu.Unlock()

	var once sync.Once
	return opCtx, func() {
		once.Do(func() {
			cancel()
			s.mu.Lock()
			if cur, ok := s.cancels[sessionID]; ok && cur.id == myID {
				delete(s.cancels, sessionID)
			}
			s.mu.Unlock()
			close(done)
		})
	}
}

// registerExclusiveNamedOperation cancels any in-flight operation on sessionID and
// waits for it to finish before registering the new operation, preventing
// overlapping live host mutations on the same session.
func (s *Service) registerExclusiveNamedOperation(parent context.Context, sessionID int64, name string) (context.Context, func(), error) {
	for {
		s.mu.Lock()
		prev, ok := s.cancels[sessionID]
		if !ok {
			opCtx, cancel := context.WithCancel(parent)
			done := make(chan struct{})
			s.nextOpID++
			myID := s.nextOpID
			s.cancels[sessionID] = activeOp{id: myID, name: name, cancel: cancel, done: done}
			s.mu.Unlock()

			var once sync.Once
			return opCtx, func() {
				once.Do(func() {
					cancel()
					s.mu.Lock()
					if cur, exists := s.cancels[sessionID]; exists && cur.id == myID {
						delete(s.cancels, sessionID)
					}
					s.mu.Unlock()
					close(done)
				})
			}, nil
		}
		if prev.cancel != nil {
			prev.cancel()
		}
		prevDone := prev.done
		s.mu.Unlock()

		if prevDone == nil {
			continue
		}
		select {
		case <-prevDone:
		case <-parent.Done():
			return nil, nil, ErrOperationCancelled
		}
	}
}

func (s *Service) syncSessionInventory(
	ctx context.Context,
	sess db.MigrationSession,
	schedules []ScheduleSettingsSummary,
	sessionWarnings []Warning,
) (SessionView, error) {
	anySourceAccessible := false

	for _, sc := range schedules {
		if err := ctx.Err(); err != nil {
			return SessionView{}, ErrOperationCancelled
		}

		settingsBytes, err := json.Marshal(sc)
		if err != nil {
			return SessionView{}, fmt.Errorf("marshal schedule settings summary: %w", err)
		}

		legacyName := "AppData Backup (Imported)"
		prodName := "AppData Backup"
		destName := "Vault AppData Backups"
		if sc.ScheduleKey != "main" {
			capKey := strings.ToUpper(sc.ScheduleKey[:1]) + sc.ScheduleKey[1:]
			label := strings.TrimSpace(sc.Label)
			if label == "" {
				label = capKey
			}
			legacyName = fmt.Sprintf("AppData Backup — %s (Imported)", label)
			prodName = fmt.Sprintf("AppData Backup %s", capKey)
		}

		_, err = s.db.UpsertMigrationSchedule(ctx, db.MigrationSchedule{
			SessionID:                 sess.ID,
			ScheduleKey:               sc.ScheduleKey,
			SourceRoot:                sc.Destination,
			Label:                     sc.Label,
			ProposedLegacyJobName:     legacyName,
			ProposedProductionJobName: prodName,
			ProposedDestName:          destName,
			SettingsSummaryJSON:       string(settingsBytes),
		})
		if err != nil {
			return SessionView{}, err
		}

		scannedSets, scanWarnings, accessible, err := scanScheduleSource(ctx, sc.ScheduleKey, sc.Destination)
		if err != nil {
			return SessionView{}, err
		}
		sessionWarnings = append(sessionWarnings, scanWarnings...)
		if accessible {
			anySourceAccessible = true
		}

		keepSetIDs := make([]int64, 0, len(scannedSets))
		for _, scanned := range scannedSets {
			if err := ctx.Err(); err != nil {
				return SessionView{}, ErrOperationCancelled
			}
			setWarnJSON, _ := json.Marshal(nonNilWarnings(scanned.Warnings))
			persistedSet, err := s.db.UpsertMigrationSet(ctx, db.MigrationSet{
				SessionID:         sess.ID,
				ScheduleKey:       scanned.ScheduleKey,
				SetName:           scanned.SetName,
				SetPath:           scanned.SetPath,
				OriginalTimestamp: scanned.OriginalTimestamp,
				SetState:          scanned.SetState,
				FlashOnly:         scanned.FlashOnly,
				SizeBytes:         scanned.SizeBytes,
				Available:         true,
				WarningsJSON:      string(setWarnJSON),
			})
			if err != nil {
				return SessionView{}, err
			}
			keepSetIDs = append(keepSetIDs, persistedSet.ID)

			keepArtIDs := make([]int64, 0, len(scanned.Artifacts))
			for _, art := range scanned.Artifacts {
				if err := ctx.Err(); err != nil {
					return SessionView{}, ErrOperationCancelled
				}
				artWarnJSON, _ := json.Marshal(nonNilWarnings(art.Warnings))
				integrityStatus := ""
				if !art.Available {
					integrityStatus = IntegrityStatusMissing
				}
				persistedArt, err := s.db.UpsertMigrationArtifact(ctx, db.MigrationArtifact{
					SetID:           persistedSet.ID,
					SessionID:       sess.ID,
					ArtifactName:    art.ArtifactName,
					ArtifactType:    art.ArtifactType,
					ContainerName:   art.ContainerName,
					Compression:     art.Compression,
					SizeBytes:       art.SizeBytes,
					SHA256Expected:  art.SHA256Expected,
					IntegrityStatus: integrityStatus,
					Available:       art.Available,
					Supported:       art.Supported,
					WarningsJSON:    string(artWarnJSON),
				})
				if err != nil {
					return SessionView{}, err
				}
				keepArtIDs = append(keepArtIDs, persistedArt.ID)
			}
			if err := s.db.MarkMigrationArtifactsUnavailable(ctx, persistedSet.ID, keepArtIDs); err != nil {
				return SessionView{}, err
			}
		}

		// Mark previously known sets that are no longer on disk as unavailable
		// without deleting them, so source loss never destroys session history.
		if err := s.db.MarkMigrationSetsUnavailable(ctx, sess.ID, sc.ScheduleKey, keepSetIDs); err != nil {
			return SessionView{}, err
		}
	}

	// Keep imported legacy Restore Points in sync with set availability so source
	// loss marks legacy_available = 0 without deleting records or integrity evidence,
	// and reconnection restores legacy_available = 1.
	if err := s.db.SyncLegacyRestorePointsAvailability(ctx, sess.ID); err != nil {
		return SessionView{}, err
	}

	// Recompute summary & status from persisted state.
	view, err := s.hydrateSession(ctx, sess)
	if err != nil {
		return SessionView{}, err
	}

	summary := computeSessionSummary(view.Schedules, view.Sets, sessionWarnings)
	needsAttention := !anySourceAccessible || summary.SetsUnavailable > 0 || summary.SetsFailed > 0 || summary.SetsIncomplete > 0 || summary.UnsupportedCount > 0 || summary.ArtifactsFailed > 0 || summary.ArtifactsUnavailable > 0 || hasWarningSeverity(sessionWarnings, WarningSeverityWarning, WarningSeverityError)

	status := SessionStatusDiscovered
	if sess.Status == SessionStatusCompleted && sess.CutoverConfirmedAt != nil {
		status = SessionStatusCompleted
	} else if !anySourceAccessible && len(schedules) > 0 {
		status = SessionStatusSourceUnavailable
	} else if needsAttention {
		status = SessionStatusNeedsAttention
	} else if sess.Status == SessionStatusReadyForCutover ||
		sess.Status == SessionStatusNeedsReview ||
		sess.Status == SessionStatusReadyForBackup ||
		sess.Status == SessionStatusValidationRequired {
		status = sess.Status
	}

	warnJSON, _ := json.Marshal(nonNilWarnings(sessionWarnings))
	summaryJSON, _ := json.Marshal(summary)
	schedKeys := make([]string, 0, len(schedules))
	for _, sc := range schedules {
		schedKeys = append(schedKeys, sc.ScheduleKey)
	}
	schedKeysJSON, _ := json.Marshal(schedKeys)

	sess.Status = status
	sess.NeedsAttention = needsAttention
	sess.WarningsJSON = string(warnJSON)
	sess.SummaryJSON = string(summaryJSON)
	sess.DetectedSchedulesJSON = string(schedKeysJSON)
	if err := s.db.UpdateMigrationSession(ctx, sess); err != nil {
		return SessionView{}, err
	}

	updated, err := s.db.GetMigrationSession(ctx, sess.ID)
	if err != nil {
		return SessionView{}, err
	}
	return s.hydrateSession(ctx, updated)
}

func (s *Service) hydrateSession(ctx context.Context, sess db.MigrationSession) (SessionView, error) {
	dbSchedules, err := s.db.ListMigrationSchedules(ctx, sess.ID)
	if err != nil {
		return SessionView{}, err
	}
	dbSets, err := s.db.ListMigrationSets(ctx, sess.ID)
	if err != nil {
		return SessionView{}, err
	}
	dbArtifacts, err := s.db.ListMigrationArtifactsBySession(ctx, sess.ID)
	if err != nil {
		return SessionView{}, err
	}
	dbReviews, err := s.db.ListMigrationReviews(ctx, sess.ID)
	if err != nil {
		return SessionView{}, err
	}

	artsBySet := make(map[int64][]ArtifactView)
	for _, a := range dbArtifacts {
		var aw []Warning
		_ = json.Unmarshal([]byte(a.WarningsJSON), &aw)
		artsBySet[a.SetID] = append(artsBySet[a.SetID], ArtifactView{
			ID:              a.ID,
			SetID:           a.SetID,
			ArtifactName:    a.ArtifactName,
			ArtifactType:    a.ArtifactType,
			ContainerName:   a.ContainerName,
			Compression:     a.Compression,
			SizeBytes:       a.SizeBytes,
			SHA256Expected:  a.SHA256Expected,
			IntegrityStatus: a.IntegrityStatus,
			IntegrityError:  a.IntegrityError,
			Available:       a.Available,
			Supported:       a.Supported,
			Warnings:        nonNilWarnings(aw),
			VerifiedAt:      a.VerifiedAt,
		})
	}

	var (
		liveContainers     map[string]ContainerInfo
		liveList           []ContainerInfo
		liveContainersOnce bool
	)
	hasConfig := strings.TrimSpace(sess.ConfigPath) != ""
	var inferredBySched map[string][]string
	if !hasConfig {
		inferredBySched = inferredContainersBySchedule(dbSets, dbArtifacts)
	}
	legacyRoots := make([]string, 0, len(dbSchedules))
	for _, sc := range dbSchedules {
		if root := strings.TrimSpace(sc.SourceRoot); root != "" {
			legacyRoots = append(legacyRoots, filepath.Clean(root))
		}
	}

	schedViews := make([]ScheduleView, 0, len(dbSchedules))
	for _, sc := range dbSchedules {
		var summary ScheduleSettingsSummary
		if err := json.Unmarshal([]byte(sc.SettingsSummaryJSON), &summary); err != nil || summary.ScheduleKey == "" {
			summary = ScheduleSettingsSummary{
				ScheduleKey: sc.ScheduleKey,
				Label:       sc.Label,
				Destination: sc.SourceRoot,
			}
		}
		summaryPtr := &summary
		notes := []TranslationNote{}
		missingContainers := []string{}
		var previewContainers []string
		previewItems := []PreviewItem{}
		inferred := inferredBySched[sc.ScheduleKey]
		canInfer := hasConfig || len(inferred) > 0
		if canInfer {
			eff := effectiveScheduleSummary(*summaryPtr, hasConfig, inferred)
			if hasConfig {
				notes = collectTranslationNotes(eff, legacyRoots)
			}
			if s.containers != nil {
				if !liveContainersOnce {
					liveContainersOnce = true
					if listed, listErr := s.containers.ListContainers(ctx); listErr == nil {
						liveList = listed
						liveContainers = make(map[string]ContainerInfo, len(listed))
						for _, c := range listed {
							if name := strings.TrimSpace(c.Name); name != "" {
								liveContainers[name] = c
							}
						}
					}
				}
				if liveContainers != nil {
					missingContainers = missingContainersForSchedule(eff, liveContainers, liveList)
				}
			}
			previewContainers = orderedSelectedContainers(eff, liveList)
			previewItems = previewItemsForSchedule(eff, legacyRoots, liveContainers, liveList)
		}
		sv := ScheduleView{
			ID:                        sc.ID,
			ScheduleKey:               sc.ScheduleKey,
			SourceRoot:                sc.SourceRoot,
			Label:                     sc.Label,
			LegacyJobID:               sc.LegacyJobID,
			ProductionJobID:           sc.ProductionJobID,
			ProductionDestID:          sc.ProductionDestID,
			ProposedLegacyJobName:     sc.ProposedLegacyJobName,
			ProposedProductionJobName: sc.ProposedProductionJobName,
			ProposedDestName:          sc.ProposedDestName,
			SettingsSummary:           summaryPtr,
			ReviewStatus:              sc.ReviewStatus,
			ValidationStatus:          sc.ValidationStatus,
			ReadinessStatus:           sc.ReadinessStatus,
			Notes:                     notes,
			MissingContainers:         missingContainers,
			PreviewContainers:         previewContainers,
			PreviewItems:              previewItems,
		}
		if sc.ProductionJobID > 0 {
			if job, jobErr := s.db.GetJobContext(ctx, sc.ProductionJobID); jobErr == nil {
				sv.ScheduleLocked = job.ScheduleLocked
				sv.ScheduleEnabled = job.Enabled
			} else if errors.Is(jobErr, db.ErrNotFound) {
				sv.ProductionJobID = 0
			}
		}
		schedViews = append(schedViews, sv)
	}

	setViews := make([]SetView, 0, len(dbSets))
	for _, ms := range dbSets {
		var sw []Warning
		_ = json.Unmarshal([]byte(ms.WarningsJSON), &sw)
		arts := artsBySet[ms.ID]
		if arts == nil {
			arts = []ArtifactView{}
		}
		setViews = append(setViews, SetView{
			ID:                     ms.ID,
			ScheduleKey:            ms.ScheduleKey,
			SetName:                ms.SetName,
			SetPath:                ms.SetPath,
			OriginalTimestamp:      ms.OriginalTimestamp,
			SetState:               ms.SetState,
			FlashOnly:              ms.FlashOnly,
			SizeBytes:              ms.SizeBytes,
			Available:              ms.Available,
			ImportedRestorePointID: ms.ImportedRestorePointID,
			Warnings:               nonNilWarnings(sw),
			Artifacts:              arts,
		})
	}

	reviewViews := make([]ReviewView, 0, len(dbReviews))
	for _, r := range dbReviews {
		reviewViews = append(reviewViews, ReviewView{
			ID:          r.ID,
			SessionID:   r.SessionID,
			ScheduleKey: r.ScheduleKey,
			ReviewKey:   r.ReviewKey,
			Category:    r.Category,
			Title:       r.Title,
			Description: r.Description,
			Resolution:  r.Resolution,
			ResolvedAt:  r.ResolvedAt,
		})
	}

	var sessWarnings []Warning
	_ = json.Unmarshal([]byte(sess.WarningsJSON), &sessWarnings)
	var sessSummary SessionSummary
	_ = json.Unmarshal([]byte(sess.SummaryJSON), &sessSummary)

	return SessionView{
		ID:                 sess.ID,
		SourceIdentity:     sess.SourceIdentity,
		SourceKind:         sess.SourceKind,
		ConfigPath:         sess.ConfigPath,
		Status:             sess.Status,
		ActiveOperation:    s.activeOperationName(sess.ID),
		NeedsAttention:     sess.NeedsAttention,
		Warnings:           nonNilWarnings(sessWarnings),
		Summary:            sessSummary,
		Schedules:          schedViews,
		Sets:               setViews,
		Reviews:            reviewViews,
		CutoverConfirmedAt: sess.CutoverConfirmedAt,
		CreatedAt:          sess.CreatedAt,
		UpdatedAt:          sess.UpdatedAt,
	}, nil
}

func schedulesFromDB(rows []db.MigrationSchedule) []ScheduleSettingsSummary {
	out := make([]ScheduleSettingsSummary, 0, len(rows))
	for _, row := range rows {
		var sc ScheduleSettingsSummary
		if err := json.Unmarshal([]byte(row.SettingsSummaryJSON), &sc); err != nil || sc.ScheduleKey == "" {
			sc = ScheduleSettingsSummary{
				ScheduleKey: row.ScheduleKey,
				Label:       row.Label,
				Destination: row.SourceRoot,
			}
		}
		out = append(out, sc)
	}
	return out
}

func computeSessionSummary(schedules []ScheduleView, sets []SetView, sessionWarnings []Warning) SessionSummary {
	s := SessionSummary{
		ScheduleCount: len(schedules),
		SetCount:      len(sets),
		WarningCount:  len(sessionWarnings),
	}
	for _, set := range sets {
		s.WarningCount += len(set.Warnings)
		s.TotalSizeBytes += set.SizeBytes
		if !set.Available {
			s.SetsUnavailable++
		}
		if set.ImportedRestorePointID != 0 {
			s.ImportedSetCount++
		}
		switch set.SetState {
		case SetStateOK:
			s.SetsOK++
		case SetStateFailed:
			s.SetsFailed++
		case SetStateIncomplete:
			s.SetsIncomplete++
		case SetStateFlashOnly:
			s.SetsFlashOnly++
		}
		for _, a := range set.Artifacts {
			s.ArtifactCount++
			s.WarningCount += len(a.Warnings)
			if !a.Supported {
				s.UnsupportedCount++
			}
			switch a.ArtifactType {
			case ArtifactTypeContainerArchive:
				s.ContainerArchives++
			case ArtifactTypeTemplate:
				s.Templates++
			case ArtifactTypeExtraFiles:
				s.ExtraFiles++
			case ArtifactTypeVMMetadata:
				s.VMMetadata++
			case ArtifactTypeFlashBackup:
				s.FlashBackups++
			}
			switch a.IntegrityStatus {
			case IntegrityStatusUnchecked, "":
				s.ArtifactsUnchecked++
			case IntegrityStatusChecking:
				s.ArtifactsChecking++
			case IntegrityStatusVerified:
				s.ArtifactsVerified++
			case IntegrityStatusUnverified:
				s.ArtifactsUnverified++
			case IntegrityStatusFailed:
				s.ArtifactsFailed++
			case IntegrityStatusUnavailable:
				s.ArtifactsUnavailable++
			}
		}
	}
	return s
}

func hasWarningSeverity(warnings []Warning, severities ...string) bool {
	for _, w := range warnings {
		for _, sev := range severities {
			if w.Severity == sev {
				return true
			}
		}
	}
	return false
}

func nonNilWarnings(w []Warning) []Warning {
	if w == nil {
		return []Warning{}
	}
	return w
}
