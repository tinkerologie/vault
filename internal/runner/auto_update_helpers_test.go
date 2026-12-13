package runner

import (
	"context"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// Without a container Vault can find, the real updater skips rather than
// touching anything (#801).
func TestEngineUpdaterSkipsAMissingContainer(t *testing.T) {
	u, err := (&Runner{}).newContainerUpdater()
	if err != nil {
		t.Skipf("no Docker client: %v", err)
	}
	defer func() { _ = u.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p, out := u.PrepareContainerUpdate(ctx, engine.ContainerUpdateTarget{ID: "vault-test-missing-801", Name: "vault-test-missing-801"})
	if p != nil || out.Status != engine.UpdateSkipped {
		t.Fatalf("pending = %v, outcome = %+v", p, out)
	}
}

func TestAutoUpdateContainerIDFallsBackToTheItem(t *testing.T) {
	in := autoUpdatePhase{resolvedIDs: map[string]string{"app": "resolved"}}
	cases := map[string]db.JobItem{
		"resolved": {ItemName: "app", ItemID: "saved"},
		"saved":    {ItemName: "db", ItemID: "saved"},
		"cache":    {ItemName: "cache"},
	}
	for want, item := range cases {
		if got := in.containerID(item); got != want {
			t.Errorf("containerID(%+v) = %q, want %q", item, got, want)
		}
	}
}

// A batch member whose restart failed was not brought back by Vault, so it
// is never updated.
func TestMarkBatchRestartedSkipsRestartFailures(t *testing.T) {
	now := time.Now()
	restarted := map[string]bool{}
	markBatchRestarted(restarted, map[string]*memberOutcome{
		"app":  {managed: true, stoppedAt: now, startedAt: now},
		"db":   {managed: true, stoppedAt: now, startedAt: now},
		"idle": {managed: true},
		"gone": nil,
	}, map[string]error{"db": context.DeadlineExceeded})
	if !restarted["app"] || restarted["db"] || restarted["idle"] || restarted["gone"] {
		t.Fatalf("restarted = %v, want only app", restarted)
	}
}

// The update phase does not wait forever for a background health check.
func TestWaitForHealthChecksIsBounded(t *testing.T) {
	r, _ := newTestRunner(t)
	orig := healthWaitBound
	healthWaitBound = 10 * time.Millisecond
	t.Cleanup(func() { healthWaitBound = orig })
	r.healthChecks.Add(1)
	defer r.healthChecks.Done()
	start := time.Now()
	r.waitForHealthChecks(0)
	if time.Since(start) > 5*time.Second {
		t.Fatal("waitForHealthChecks did not give up")
	}
}
