package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

const userID801 = "user000000000000000000000000000000000000000000000000000000000000"

// userRecreates801 does what the Docker tab's edit or re-create does: the
// container named app is removed and a new one, Vault's or not, takes the
// name.
func userRecreates801(d *updateDaemon801) {
	if c := d.byName("app"); c != nil {
		delete(d.containers, c.inspect.ID)
	}
	d.addContainer(containertypes.InspectResponse{ID: userID801, Name: "/app", Image: oldImageID,
		State:      &containertypes.State{Running: true, Status: "running"},
		Config:     &containertypes.Config{Image: appRef801, Labels: map[string]string{}},
		HostConfig: &containertypes.HostConfig{}})
}

func assertUserContainerKept801(t *testing.T, d *updateDaemon801, res ReconcileResult) {
	t.Helper()
	user := d.find(userID801)
	if user == nil || user.name() != "app" || !user.inspect.State.Running {
		t.Fatalf("the operator's container was touched: %+v", user)
	}
	if res.Err != nil || res.Attention == "" {
		t.Fatalf("reconcile = %+v, want Attention and no retry", res)
	}
}

// The operator re-created the container from the Docker tab while the
// repair was pending: Vault touches nothing of theirs, at any phase (R2-1).
func TestReconcileLeavesAContainerTheOperatorRecreated(t *testing.T) {
	for _, phase := range []string{JournalStopping, JournalRenaming, JournalCreating, JournalStarting, JournalVerified} {
		t.Run(phase, func(t *testing.T) {
			d := appDaemon801(t)
			entry, _ := runUntilCrash(t, d, phase)
			userRecreates801(d)
			res := (&ContainerHandler{cli: d}).ReconcileContainerUpdate(context.Background(), entry)
			assertUserContainerKept801(t, d, res)
			again := (&ContainerHandler{cli: d}).ReconcileContainerUpdate(context.Background(), entry)
			assertUserContainerKept801(t, d, again)
		})
	}
}

// A Hold row never removes anything, even a container Vault did not create
// holding the name.
func TestReconcileHoldRowWithAForeignHolder(t *testing.T) {
	d := appDaemon801(t)
	userRecreates801(d)
	res := (&ContainerHandler{cli: d}).ReconcileContainerUpdate(context.Background(),
		UpdateJournalEntry{Phase: JournalStopping, Name: "app", OriginalID: appID801, Hold: true})
	assertUserContainerKept801(t, d, res)
}

// The operator deleted the renamed-aside original: the unverified
// replacement stays (it is now the only container) and the operator is told.
func TestReconcileAfterTheOperatorDeletedTheRollbackContainer(t *testing.T) {
	d := appDaemon801(t)
	entry, _ := runUntilCrash(t, d, JournalStarting)
	delete(d.containers, appID801)
	res := (&ContainerHandler{cli: d}).ReconcileContainerUpdate(context.Background(), entry)
	if res.Err != nil || res.Attention == "" || !res.Down {
		t.Fatalf("reconcile = %+v", res)
	}
	if c := d.byName("app"); c == nil || c.inspect.ID != entry.NewID {
		t.Fatalf("the replacement was removed: %+v", c)
	}
}

// A stale row (an older snapshot of the journal) for an update that in fact
// succeeded leaves the healthy new container alone.
func TestReconcileStaleRowOfASuccessfulUpdate(t *testing.T) {
	d := appDaemon801(t)
	var entries []UpdateJournalEntry
	target := updateTarget801()
	target.Journal = func(e UpdateJournalEntry) error { entries = append(entries, e); return nil }
	h := &ContainerHandler{cli: d}
	p, _ := h.NewUpdater(d).Prepare(context.Background(), target)
	if err := p.Stop(context.Background(), context.Background()); err != nil {
		t.Fatal(err)
	}
	if out := p.Replace(context.Background()); out.Status != UpdateUpdated {
		t.Fatalf("outcome = %+v", out)
	}
	for _, e := range entries {
		res := h.ReconcileContainerUpdate(context.Background(), e)
		app := d.byName("app")
		if res.Err != nil || res.Attention != "" || res.Down || app == nil || app.inspect.ID == appID801 || !app.inspect.State.Running {
			t.Fatalf("stale %s row: reconcile = %+v, app = %+v", e.Phase, res, app)
		}
	}
}

// The replacement carries Vault's owner label, so a crash between its
// create and the journal of its ID is still repaired; an unlabelled holder
// is not Vault's.
func TestReconcileUsesTheOwnerLabel(t *testing.T) {
	d := appDaemon801(t)
	entry, _ := runUntilCrash(t, d, JournalStarting)
	newC := d.find(entry.NewID)
	if newC.inspect.Config.Labels[UpdateOwnerLabel] != appID801 {
		t.Fatalf("labels = %v", newC.inspect.Config.Labels)
	}
	entry.NewID = ""
	res := (&ContainerHandler{cli: d}).ReconcileContainerUpdate(context.Background(), entry)
	if res.Err != nil || res.Attention != "" || d.byName("app").inspect.ID != appID801 || !d.byName("app").inspect.State.Running {
		t.Fatalf("reconcile = %+v", res)
	}

	d = appDaemon801(t)
	entry, _ = runUntilCrash(t, d, JournalStarting)
	delete(d.find(entry.NewID).inspect.Config.Labels, UpdateOwnerLabel)
	entry.NewID = ""
	res = (&ContainerHandler{cli: d}).ReconcileContainerUpdate(context.Background(), entry)
	if res.Attention == "" || d.byName("app") == nil || d.byName("app").inspect.ID == appID801 {
		t.Fatalf("an unlabelled holder was removed: %+v", res)
	}
}

// A stale row restores the name but starts nothing (R2-5).
func TestReconcileStaleRowLeavesContainersStopped(t *testing.T) {
	d := appDaemon801(t)
	entry, _ := runUntilCrash(t, d, JournalCreating)
	entry.LeaveStopped = true
	res := (&ContainerHandler{cli: d}).ReconcileContainerUpdate(context.Background(), entry)
	app := d.byName("app")
	if app == nil || app.inspect.ID != appID801 || app.inspect.State.Running {
		t.Fatalf("app = %+v", app)
	}
	if !res.Down || !strings.Contains(res.Attention, "left stopped") || res.Err != nil {
		t.Fatalf("reconcile = %+v", res)
	}

	d = appDaemon801(t)
	entry, _ = runUntilCrash(t, d, JournalVerified)
	d.byName("app").inspect.State.Running = false
	entry.LeaveStopped = true
	res = (&ContainerHandler{cli: d}).ReconcileContainerUpdate(context.Background(), entry)
	if d.byName("app").inspect.State.Running || res.Attention == "" {
		t.Fatalf("verified stale row started it: %+v", res)
	}
}

// A Docker that does not answer is a retry that does not count, and each
// step is bounded by the caller's deadline (R2-3, R2-6).
func TestReconcileDockerNotAnswering(t *testing.T) {
	d := appDaemon801(t)
	entry, _ := runUntilCrash(t, d, JournalStarting)
	d.inspectErr = func(string) error { return context.DeadlineExceeded }
	res := (&ContainerHandler{cli: d}).ReconcileContainerUpdate(context.Background(), entry)
	if res.Err == nil || !res.Unreachable {
		t.Fatalf("reconcile = %+v", res)
	}

	d.inspectErr = nil
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	<-ctx.Done()
	start := time.Now()
	res = (&ContainerHandler{cli: d}).ReconcileContainerUpdate(ctx, entry)
	if res.Err == nil || !res.Unreachable || time.Since(start) > time.Second {
		t.Fatalf("reconcile past its deadline = %+v after %v", res, time.Since(start))
	}
	// Docker refusing (not unreachable) counts.
	d.removeErr = func(string) error { return errors.New("driver busy") }
	res = (&ContainerHandler{cli: d}).ReconcileContainerUpdate(context.Background(), entry)
	if res.Err == nil || res.Unreachable {
		t.Fatalf("refusal = %+v", res)
	}
}

// The original was renamed by someone else meanwhile: left alone.
func TestReconcileLeavesAnOriginalRenamedByTheOperator(t *testing.T) {
	d := appDaemon801(t)
	entry, _ := runUntilCrash(t, d, JournalCreating)
	d.find(appID801).inspect.Name = "/app-old"
	res := (&ContainerHandler{cli: d}).ReconcileContainerUpdate(context.Background(), entry)
	if res.Attention == "" || d.find(appID801).name() != "app-old" {
		t.Fatalf("reconcile = %+v", res)
	}
}

// The tag's digest may be any RepoDigest of the image's repository: no pull
// when the registry names one already here (R2-4).
func TestContainerUpdateMatchesAnyLocalRepoDigest(t *testing.T) {
	d := appDaemon801(t)
	other := "lscr.io/linuxserver/app@sha256:" + strings.Repeat("c", 64)
	d.images[oldImageID].RepoDigests = []string{oldDigest801, other}
	d.registry[appRef801].RepoDigests = []string{other}
	p, out := (&ContainerHandler{cli: d}).NewUpdater(d).Prepare(context.Background(), updateTarget801())
	if p != nil || out.Status != UpdateUpToDate {
		t.Fatalf("outcome = %+v", out)
	}
	for _, c := range d.calls {
		if strings.HasPrefix(c, "pull") {
			t.Fatalf("pulled: %v", d.calls)
		}
	}
	if got := repoDigestsFor("bad ref!", []string{other}); got != nil {
		t.Fatalf("invalid ref = %v", got)
	}
}

// Shutdown during a long stop cuts it short and starts the container again
// (R2-7); a stop after shutdown began is refused.
func TestContainerUpdateStopIsCutShortOnShutdown(t *testing.T) {
	d := appDaemon801(t)
	d.stopHook = func(ctx context.Context, opts client.ContainerStopOptions) error {
		if opts.Timeout != nil && *opts.Timeout == updateShutdownStopSeconds {
			return nil
		}
		<-ctx.Done()
		return ctx.Err()
	}
	target := updateTarget801()
	target.StopTimeoutSeconds = 600
	p, _ := (&ContainerHandler{cli: d}).NewUpdater(d).Prepare(context.Background(), target)
	abort, shutdown := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, shutdown)
	start := time.Now()
	err := p.Stop(context.Background(), abort)
	if err == nil || !strings.Contains(err.Error(), "shutting down") || time.Since(start) > 10*time.Second {
		t.Fatalf("Stop = %v after %v", err, time.Since(start))
	}
	if !d.byName("app").inspect.State.Running {
		t.Fatal("the container was left stopped")
	}
	if err := p.Stop(context.Background(), abort); err == nil || !strings.Contains(err.Error(), "shutting down") {
		t.Fatalf("Stop after shutdown = %v", err)
	}
}
