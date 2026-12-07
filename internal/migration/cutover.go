package migration

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// CompleteSessionRequest is the optional JSON body for POST /api/v1/migrations/appdata/sessions/{id}/complete.
type CompleteSessionRequest struct {
	Confirmed bool `json:"confirmed,omitempty"`
}

// CompleteSessionResult is returned by POST /api/v1/migrations/appdata/sessions/{id}/complete.
type CompleteSessionResult struct {
	Session            SessionView `json:"session"`
	CutoverConfirmedAt *time.Time  `json:"cutover_confirmed_at,omitempty"`
	AlreadyCompleted   bool        `json:"already_completed,omitempty"`
}

// CompleteSession marks a MigrationSession completed cleanly without requiring
// validation, restore drill, or cutover gates (#807 / ADR 0012).
// Vault performs zero actions on the AppData Backup plugin, its schedules,
// its config.json, or its archives.
func (s *Service) CompleteSession(
	ctx context.Context,
	sessionID int64,
	_ CompleteSessionRequest,
) (CompleteSessionResult, error) {
	if err := ctx.Err(); err != nil {
		return CompleteSessionResult{}, ErrOperationCancelled
	}

	sess, err := s.db.GetMigrationSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return CompleteSessionResult{}, ErrNotFound
		}
		return CompleteSessionResult{}, fmt.Errorf("load migration session %d: %w", sessionID, err)
	}

	// Idempotent completion if already marked completed.
	if sess.Status == SessionStatusCompleted && sess.CutoverConfirmedAt != nil {
		view, err := s.GetSession(ctx, sessionID)
		if err != nil {
			return CompleteSessionResult{}, err
		}
		return CompleteSessionResult{
			Session:            view,
			CutoverConfirmedAt: sess.CutoverConfirmedAt,
			AlreadyCompleted:   true,
		}, nil
	}

	now := s.inPlaceClock().UTC().Truncate(time.Second)
	sess.CutoverConfirmedAt = &now
	sess.Status = SessionStatusCompleted
	sess.NeedsAttention = false
	if err := s.db.UpdateMigrationSession(ctx, sess); err != nil {
		return CompleteSessionResult{}, fmt.Errorf("mark migration session completed: %w", err)
	}

	updatedView, err := s.GetSession(ctx, sessionID)
	if err != nil {
		return CompleteSessionResult{}, err
	}

	return CompleteSessionResult{
		Session:            updatedView,
		CutoverConfirmedAt: &now,
	}, nil
}
