package runner

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

func TestAcquireExclusiveSlot_SerialisesAndHonoursCancelAndDrain(t *testing.T) {
	r, _, _ := setupTestRunner(t)

	// 1. Holding r.mu blocks AcquireExclusiveSlot until released.
	r.mu.Lock()
	acquired := make(chan func(), 1)
	go func() {
		rel, err := r.AcquireExclusiveSlot(context.Background())
		if err != nil {
			t.Errorf("AcquireExclusiveSlot: %v", err)
			return
		}
		acquired <- rel
	}()

	select {
	case <-acquired:
		r.mu.Unlock()
		t.Fatal("AcquireExclusiveSlot succeeded while r.mu was held")
	case <-time.After(100 * time.Millisecond):
	}

	// 2. Context cancellation while waiting returns context.DeadlineExceeded.
	waitCtx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if _, err := r.AcquireExclusiveSlot(waitCtx); !errors.Is(err, context.DeadlineExceeded) {
		r.mu.Unlock()
		t.Fatalf("expected DeadlineExceeded while slot busy, got %v", err)
	}

	// 3. Releasing r.mu lets the first waiter acquire the slot.
	r.mu.Unlock()
	var release func()
	select {
	case release = <-acquired:
	case <-time.After(2 * time.Second):
		t.Fatal("AcquireExclusiveSlot did not acquire after r.mu was released")
	}

	// 4. Holding the slot counts toward Drain.
	drainDone := make(chan error, 1)
	go func() {
		drainDone <- r.Drain(context.Background())
	}()
	select {
	case err := <-drainDone:
		release()
		t.Fatalf("Drain finished while exclusive slot was held: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	select {
	case err := <-drainDone:
		if err != nil {
			t.Fatalf("Drain: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Drain did not finish after exclusive slot release")
	}

	// 5. Once draining, AcquireExclusiveSlot refuses with ErrRunnerDraining.
	if _, err := r.AcquireExclusiveSlot(context.Background()); !errors.Is(err, ErrRunnerDraining) {
		t.Fatalf("expected ErrRunnerDraining, got %v", err)
	}
}

func TestRunIsolatedRestoreDrill_Guards(t *testing.T) {
	r, _, _ := setupTestRunner(t)
	// Empty destination is a safe no-op refusal (never touches production).
	r.RunIsolatedRestoreDrill(db.RestorePoint{ID: 1, JobID: 1}, nil, "", "")
	// Draining refuses without panic or blocking.
	if err := r.Drain(context.Background()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	r.RunIsolatedRestoreDrill(db.RestorePoint{ID: 1, JobID: 1}, nil, t.TempDir(), "")
}
