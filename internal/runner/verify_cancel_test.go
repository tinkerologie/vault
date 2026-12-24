package runner

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// TestVerifyContextCancelledOnDrain: shutdown (Drain) cancels an in-flight
// verification's context so a long deep verify stops instead of holding
// Drain open until its deadline (#752).
func TestVerifyContextCancelledOnDrain(t *testing.T) {
	r, _, _ := setupTestRunner(t)
	ctx, cancel := r.verifyContext()
	defer cancel()

	drainCtx, drainCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer drainCancel()
	if err := r.Drain(drainCtx); err != nil {
		t.Fatalf("drain: %v", err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("verify context not cancelled after Drain")
	}
}

func TestVerifyContextWithoutDrainChannel(t *testing.T) {
	r := &Runner{}
	ctx, cancel := r.verifyContext()
	if ctx.Err() != nil {
		t.Fatal("context cancelled before cancel()")
	}
	cancel()
	if ctx.Err() == nil {
		t.Fatal("cancel() did not cancel the context")
	}
}

func assertVerifyCancelled(t *testing.T, d *db.DB, id int64) {
	t.Helper()
	run := c458VerifyResult(t, d, id)
	if run.Status != "cancelled" || run.ErrorSummary != verifyCancelledSummary {
		t.Fatalf("verify run = %+v, want cancelled with shutdown summary", run)
	}
}

func TestRunVerifyLoopClassicCancelled(t *testing.T) {
	r, d, storageDir := setupTestRunner(t)
	jobID, dest := seedVerifiableJob(t, d, storageDir, "verify-cancel-classic")
	rps, err := d.ListRestorePoints(jobID)
	if err != nil || len(rps) == 0 {
		t.Fatalf("restore points: %v (%d)", err, len(rps))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rp := rps[0]
	rp.Metadata = `{"checksums":{"item":{"a":"00","b":"00"}}}`
	id := c458VerifyRow(t, d, rp.ID)
	r.runVerifyLoop(ctx, id, rp, VerifyModeDeep, dest, "")
	assertVerifyCancelled(t, d, id)
}

func TestRunVerifyLoopDedupCancelled(t *testing.T) {
	d, r, rp, _ := setupDedupVerifyFixture(t)
	job, err := d.GetJob(rp.JobID)
	if err != nil {
		t.Fatal(err)
	}
	dest, err := d.GetStorageDestination(job.StorageDestID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, mode := range []VerifyMode{VerifyModeDeep, VerifyModeQuick} {
		id := c458VerifyRow(t, d, rp.ID)
		r.runVerifyLoopDedup(ctx, id, rp, mode, dest, "")
		assertVerifyCancelled(t, d, id)
	}
}

func TestVerifyCtxReaderStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	rd := &verifyCtxReader{ctx: ctx, r: strings.NewReader("abcdef")}
	buf := make([]byte, 3)
	if n, err := rd.Read(buf); n != 3 || err != nil {
		t.Fatalf("first read = (%d, %v), want (3, nil)", n, err)
	}
	cancel()
	if _, err := rd.Read(buf); !errors.Is(err, context.Canceled) {
		t.Fatalf("read after cancel err = %v, want context.Canceled", err)
	}
}
