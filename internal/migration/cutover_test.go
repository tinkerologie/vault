package migration

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCompleteSession_SucceedsWithoutGatesAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	tmp := t.TempDir()
	backupDir := filepath.Join(tmp, "backups")
	setDir := filepath.Join(backupDir, "ab_20261206_153052")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(tmp, "config.json")
	cfgBody := `{"settingsVersion":3,"destination":"` + filepath.ToSlash(backupDir) + `"}`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o644); err != nil {
		t.Fatal(err)
	}

	fixedNow := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	svc := NewService(
		database,
		WithPluginCandidates([]PluginCandidate{{SourceKind: SourceKindAppdataBackup, ConfigPath: cfgPath}}),
		WithInPlaceClock(func() time.Time { return fixedNow }),
	)

	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	// Complete immediately without running validation, restore drills, or cutover checks (#807).
	res, err := svc.CompleteSession(ctx, sess.ID, CompleteSessionRequest{})
	if err != nil {
		t.Fatalf("CompleteSession: %v", err)
	}
	if res.Session.Status != SessionStatusCompleted {
		t.Fatalf("session status = %q, want %q", res.Session.Status, SessionStatusCompleted)
	}
	if res.Session.NeedsAttention {
		t.Fatal("expected NeedsAttention=false after completion")
	}
	if res.CutoverConfirmedAt == nil || !res.CutoverConfirmedAt.Equal(fixedNow) {
		t.Fatalf("CutoverConfirmedAt = %v, want %v", res.CutoverConfirmedAt, fixedNow)
	}
	if res.AlreadyCompleted {
		t.Fatal("expected AlreadyCompleted=false on first completion")
	}

	// Second call is idempotent.
	res2, err := svc.CompleteSession(ctx, sess.ID, CompleteSessionRequest{Confirmed: true})
	if err != nil {
		t.Fatalf("CompleteSession (second): %v", err)
	}
	if !res2.AlreadyCompleted {
		t.Fatal("expected AlreadyCompleted=true on second completion")
	}
	if res2.Session.Status != SessionStatusCompleted {
		t.Fatalf("second session status = %q, want %q", res2.Session.Status, SessionStatusCompleted)
	}

	// Third-party config.json was never modified.
	afterCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("ReadFile(cfgPath): %v", err)
	}
	if string(afterCfg) != cfgBody {
		t.Fatal("expected third-party config.json to remain untouched")
	}
}

func TestCompleteSession_Errors(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	svc := NewService(database, WithPluginCandidates(nil))

	if _, err := svc.CompleteSession(ctx, 99999, CompleteSessionRequest{Confirmed: true}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing session: got %v, want ErrNotFound", err)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := svc.CompleteSession(canceledCtx, 1, CompleteSessionRequest{Confirmed: true}); !errors.Is(err, ErrOperationCancelled) {
		t.Fatalf("canceled context: got %v, want ErrOperationCancelled", err)
	}
}
