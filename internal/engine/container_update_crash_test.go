package engine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	containertypes "github.com/moby/moby/api/types/container"
)

// crash801 is the panic a journal hook raises to simulate the daemon dying
// right before a step.
type crash801 struct{}

// runUntilCrash runs one update whose journal dies at phase (after that
// phase is recorded) and returns the last journal entry, as the database
// would hold it.
func runUntilCrash(t *testing.T, d *updateDaemon801, phase string) (UpdateJournalEntry, bool) {
	t.Helper()
	var last UpdateJournalEntry
	target := updateTarget801()
	target.Journal = func(e UpdateJournalEntry) error {
		last = e
		if e.Phase == phase {
			panic(crash801{})
		}
		return nil
	}
	crashed := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(crash801); !ok {
					panic(r)
				}
				crashed = true
			}
		}()
		p, out := (&ContainerHandler{cli: d}).NewUpdater(d).Prepare(context.Background(), target)
		if p == nil {
			t.Fatalf("outcome = %+v", out)
		}
		if err := p.Stop(context.Background(), context.Background()); err != nil {
			t.Fatal(err)
		}
		p.Replace(context.Background())
	}()
	return last, crashed
}

// The daemon can die before any step of an update. Whatever was done, the
// next start puts the original container back under its name and running,
// or keeps the verified new one, and leaves nothing renamed aside (#801).
func TestContainerUpdateRecoversFromACrashAtEveryPhase(t *testing.T) {
	cases := []struct {
		phase      string
		failCreate bool
		keepsNew   bool
	}{
		{JournalStopping, false, false},
		{JournalRenaming, false, false},
		{JournalCreating, false, false},
		{JournalStarting, false, false},
		{JournalVerified, false, true},
		{JournalRollingBack, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.phase, func(t *testing.T) {
			d := appDaemon801(t)
			if tc.failCreate {
				d.createErr = errors.New("bad config")
			}
			entry, crashed := runUntilCrash(t, d, tc.phase)
			if !crashed || entry.Phase != tc.phase {
				t.Fatalf("crashed=%v at %q", crashed, entry.Phase)
			}
			d.createErr = nil

			res := (&ContainerHandler{cli: d}).ReconcileContainerUpdate(context.Background(), entry)
			if res.Err != nil || res.Down {
				t.Fatalf("reconcile = %+v", res)
			}
			app := d.byName("app")
			if app == nil || !app.inspect.State.Running {
				t.Fatalf("app = %+v, want running", app)
			}
			if tc.keepsNew != (app.inspect.ID != appID801) {
				t.Fatalf("app is %s, keepsNew=%v", app.inspect.ID, tc.keepsNew)
			}
			if len(d.containers) != 1 {
				names := []string{}
				for _, c := range d.containers {
					names = append(names, c.name())
				}
				t.Fatalf("containers left: %v", names)
			}
			// Repairing twice changes nothing.
			if again := (&ContainerHandler{cli: d}).ReconcileContainerUpdate(context.Background(), entry); again.Err != nil || again.Down {
				t.Fatalf("second reconcile = %+v", again)
			}
		})
	}
}

// A Container Group member held down while another is replaced is started
// again after a crash.
func TestContainerUpdateRecoversAHeldGroupMember(t *testing.T) {
	d := appDaemon801(t)
	var entry UpdateJournalEntry
	target := updateTarget801()
	target.Journal = func(e UpdateJournalEntry) error { entry = e; return nil }
	p, err := (&ContainerHandler{cli: d}).NewUpdater(d).Hold(context.Background(), target)
	if err != nil || p == nil {
		t.Fatalf("Hold = %v, %v", p, err)
	}
	if err := p.Stop(context.Background(), context.Background()); err != nil {
		t.Fatal(err)
	}
	if !entry.Hold || entry.Phase != JournalStopping || d.byName("app").inspect.State.Running {
		t.Fatalf("entry = %+v", entry)
	}
	res := (&ContainerHandler{cli: d}).ReconcileContainerUpdate(context.Background(), entry)
	if res.Err != nil || !d.byName("app").inspect.State.Running {
		t.Fatalf("reconcile = %+v", res)
	}
}

func TestContainerUpdateHoldOfAStoppedContainerIsNothing(t *testing.T) {
	d := appDaemon801(t)
	d.find(appID801).inspect.State.Running = false
	p, err := (&ContainerHandler{cli: d}).NewUpdater(d).Hold(context.Background(), updateTarget801())
	if p != nil || err != nil {
		t.Fatalf("Hold = %v, %v", p, err)
	}
	if _, err := (&ContainerHandler{cli: d}).NewUpdater(d).Hold(context.Background(), ContainerUpdateTarget{ID: "gone", Name: "gone"}); err == nil {
		t.Fatal("Hold of a missing container succeeded")
	}
}

func TestContainerUpdateHeldMemberStartsAgain(t *testing.T) {
	d := appDaemon801(t)
	p, _ := (&ContainerHandler{cli: d}).NewUpdater(d).Hold(context.Background(), updateTarget801())
	if err := p.Stop(context.Background(), context.Background()); err != nil {
		t.Fatal(err)
	}
	if out := p.Replace(context.Background()); out.ContainerDown || !d.byName("app").inspect.State.Running {
		t.Fatalf("outcome = %+v", out)
	}
}

func TestReconcileReportsALostContainer(t *testing.T) {
	d := appDaemon801(t)
	delete(d.containers, appID801)
	res := (&ContainerHandler{cli: d}).ReconcileContainerUpdate(context.Background(),
		UpdateJournalEntry{Phase: JournalRenaming, Name: "app", OriginalID: appID801})
	if !res.Down || res.Err != nil || !strings.Contains(res.Attention, "no longer exists") {
		t.Fatalf("reconcile = %+v", res)
	}
	res = (&ContainerHandler{cli: d}).ReconcileContainerUpdate(context.Background(),
		UpdateJournalEntry{Phase: JournalVerified, Name: "app", OriginalID: appID801})
	if !res.Down || res.Err != nil || res.Attention == "" {
		t.Fatalf("verified reconcile = %+v", res)
	}
	if res := (&ContainerHandler{cli: &mockDockerClient{}}).ReconcileContainerUpdate(context.Background(), UpdateJournalEntry{}); res.Err == nil {
		t.Fatal("reconcile without a full client succeeded")
	}
}

// A verified update whose new container is down after the crash is started.
func TestReconcileStartsAVerifiedContainerThatIsDown(t *testing.T) {
	d := appDaemon801(t)
	entry, _ := runUntilCrash(t, d, JournalVerified)
	d.byName("app").inspect.State.Running = false
	res := (&ContainerHandler{cli: d}).ReconcileContainerUpdate(context.Background(), entry)
	if res.Err != nil || !d.byName("app").inspect.State.Running {
		t.Fatalf("reconcile = %+v", res)
	}
}

// A journal that cannot be written before the stop cancels the update.
func TestContainerUpdateNeedsItsJournalBeforeTheStop(t *testing.T) {
	d := appDaemon801(t)
	target := updateTarget801()
	target.Journal = func(UpdateJournalEntry) error { return errors.New("disk full") }
	p, _ := (&ContainerHandler{cli: d}).NewUpdater(d).Prepare(context.Background(), target)
	if err := p.Stop(context.Background(), context.Background()); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("Stop = %v", err)
	}
	if !d.byName("app").inspect.State.Running {
		t.Fatal("stopped without a journal")
	}
}

func TestContainerUpdateJournalsEveryStepInOrder(t *testing.T) {
	d := appDaemon801(t)
	var phases []string
	target := updateTarget801()
	target.Journal = func(e UpdateJournalEntry) error {
		phases = append(phases, e.Phase)
		if e.Phase == JournalStarting && e.NewID == "" {
			t.Error("starting journalled without the new ID")
		}
		if e.RollbackName != rollbackName("app", appID801) || e.OriginalID != appID801 {
			t.Errorf("entry = %+v", e)
		}
		return nil
	}
	p, _ := (&ContainerHandler{cli: d}).NewUpdater(d).Prepare(context.Background(), target)
	_ = p.Stop(context.Background(), context.Background())
	if out := p.Replace(context.Background()); out.Status != UpdateUpdated {
		t.Fatalf("outcome = %+v", out)
	}
	want := []string{JournalStopping, JournalRenaming, JournalCreating, JournalStarting, JournalVerified}
	if !slices.Equal(phases, want) {
		t.Fatalf("phases = %v", phases)
	}
}

// The daemon shutting down during the health check rolls back at once.
func TestContainerUpdateRollsBackWhenTheDaemonStops(t *testing.T) {
	d := appDaemon801(t)
	orig := updateObserveDefault
	updateObserveDefault = time.Minute
	t.Cleanup(func() { updateObserveDefault = orig })
	abort, shutdown := context.WithCancel(context.Background())
	d.afterStart = func(c *fakeContainer801) {
		if c.inspect.Image == newImageID {
			shutdown()
		}
	}
	p, _ := (&ContainerHandler{cli: d}).NewUpdater(d).Prepare(context.Background(), updateTarget801())
	_ = p.Stop(context.Background(), context.Background())
	start := time.Now()
	out := p.Replace(abort)
	assertRolledBack801(t, d, out, "shutting down")
	if time.Since(start) > 10*time.Second {
		t.Fatal("shutdown rollback took too long")
	}
	// Already shutting down before the start: the new container never runs.
	d = appDaemon801(t)
	p, _ = (&ContainerHandler{cli: d}).NewUpdater(d).Prepare(context.Background(), updateTarget801())
	_ = p.Stop(context.Background(), context.Background())
	assertRolledBack801(t, d, p.Replace(abort), "shutting down")
}

// A container that restarted before the first poll fails: the baseline is
// the count before the start, not the first one seen.
func TestContainerUpdateCountsRestartsFromBeforeTheStart(t *testing.T) {
	d := appDaemon801(t)
	d.afterStart = func(c *fakeContainer801) {
		if c.inspect.Image == newImageID {
			c.inspect.RestartCount = 1
		}
	}
	assertRolledBack801(t, d, runUpdate801(t, &ContainerHandler{cli: d}), "restarted 1 time")
}

func TestContainerUpdateWaitsForAHealthcheckStartPeriod(t *testing.T) {
	origMin, origMax := updateHealthTimeout, updateHealthMax
	updateHealthTimeout, updateHealthMax = 2*time.Minute, 10*time.Minute
	t.Cleanup(func() { updateHealthTimeout, updateHealthMax = origMin, origMax })
	if got := healthcheckWait(&containertypes.HealthConfig{StartPeriod: 5 * time.Minute, Interval: 10 * time.Second, Retries: 3}); got != 5*time.Minute+70*time.Second {
		t.Fatalf("wait = %v", got)
	}
	if got := healthcheckWait(&containertypes.HealthConfig{}); got != 2*time.Minute+30*time.Second {
		t.Fatalf("default wait = %v", got)
	}
	if got := healthcheckWait(&containertypes.HealthConfig{StartPeriod: time.Hour}); got != 10*time.Minute {
		t.Fatalf("capped wait = %v", got)
	}
	if !hasHealthcheck(&containertypes.HealthConfig{Test: []string{"CMD", "true"}}) || hasHealthcheck(&containertypes.HealthConfig{Test: []string{"NONE"}}) || hasHealthcheck(nil) {
		t.Fatal("hasHealthcheck")
	}
}

func TestContainerUpdateHealthyHealthcheckPasses(t *testing.T) {
	d := appDaemon801(t)
	d.afterStart = func(c *fakeContainer801) {
		if c.inspect.Image == newImageID {
			c.inspect.State.Health = &containertypes.Health{Status: containertypes.Healthy}
		}
	}
	if out := runUpdate801(t, &ContainerHandler{cli: d}); out.Status != UpdateUpdated {
		t.Fatalf("outcome = %+v", out)
	}
}

// A HEALTHCHECK that never decides times out and rolls back.
func TestContainerUpdateHealthcheckTimesOut(t *testing.T) {
	d := appDaemon801(t)
	origMin, origMax := updateHealthTimeout, updateHealthMax
	updateHealthTimeout, updateHealthMax = 20*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { updateHealthTimeout, updateHealthMax = origMin, origMax })
	d.afterStart = func(c *fakeContainer801) {
		if c.inspect.Image == newImageID {
			c.inspect.State.Health = &containertypes.Health{Status: containertypes.Starting}
		}
	}
	assertRolledBack801(t, d, runUpdate801(t, &ContainerHandler{cli: d}), "no healthy HEALTHCHECK")
	// Without one, a container that never runs times out too.
	d = appDaemon801(t)
	d.afterStart = func(c *fakeContainer801) {
		if c.inspect.Image == newImageID {
			c.inspect.State.Running, c.inspect.State.Status = false, "created"
		}
	}
	assertRolledBack801(t, d, runUpdate801(t, &ContainerHandler{cli: d}), "did not keep running")
}

// Repairs Docker refuses are reported, and kept for another try unless the
// container is down for good.
func TestReconcileReportsWhatDockerRefuses(t *testing.T) {
	busy := errors.New("daemon busy")
	h := func(d *updateDaemon801) *ContainerHandler { return &ContainerHandler{cli: d} }

	t.Run("verified: the replaced original cannot be removed", func(t *testing.T) {
		d := appDaemon801(t)
		entry, _ := runUntilCrash(t, d, JournalVerified)
		d.removeErr = func(string) error { return busy }
		res := h(d).ReconcileContainerUpdate(context.Background(), entry)
		if res.Down || res.Err == nil || !strings.Contains(res.Err.Error(), "removing the replaced container") {
			t.Fatalf("reconcile = %+v", res)
		}
	})
	t.Run("verified: inspect fails", func(t *testing.T) {
		d := appDaemon801(t)
		entry, _ := runUntilCrash(t, d, JournalVerified)
		d.inspectErr = func(string) error { return busy }
		res := h(d).ReconcileContainerUpdate(context.Background(), entry)
		if res.Down || res.Err == nil || !strings.Contains(res.Err.Error(), "inspecting") {
			t.Fatalf("reconcile = %+v", res)
		}
	})
	t.Run("verified: the new container will not start", func(t *testing.T) {
		d := appDaemon801(t)
		entry, _ := runUntilCrash(t, d, JournalVerified)
		d.byName("app").inspect.State.Running = false
		d.startErr = func(*fakeContainer801) error { return busy }
		res := h(d).ReconcileContainerUpdate(context.Background(), entry)
		// A start Docker refuses is retried later (R2-3).
		if res.Down || res.Err == nil || !strings.Contains(res.Err.Error(), "starting the updated app") {
			t.Fatalf("reconcile = %+v", res)
		}
	})
	t.Run("unverified replacement cannot be removed", func(t *testing.T) {
		d := appDaemon801(t)
		entry, _ := runUntilCrash(t, d, JournalStarting)
		d.removeErr = func(string) error { return busy }
		res := h(d).ReconcileContainerUpdate(context.Background(), entry)
		if res.Down || res.Err == nil || !strings.Contains(res.Err.Error(), "removing the unverified new app") {
			t.Fatalf("reconcile = %+v", res)
		}
	})
	t.Run("the name cannot be inspected", func(t *testing.T) {
		d := appDaemon801(t)
		entry, _ := runUntilCrash(t, d, JournalStarting)
		d.inspectErr = func(ref string) error {
			if ref == "app" {
				return busy
			}
			return nil
		}
		res := h(d).ReconcileContainerUpdate(context.Background(), entry)
		if res.Down || res.Err == nil || !strings.Contains(res.Err.Error(), "inspecting app") {
			t.Fatalf("reconcile = %+v", res)
		}
	})
	t.Run("the original cannot be inspected", func(t *testing.T) {
		d := appDaemon801(t)
		entry, _ := runUntilCrash(t, d, JournalRenaming)
		d.inspectErr = func(ref string) error {
			if ref == appID801 {
				return busy
			}
			return nil
		}
		res := h(d).ReconcileContainerUpdate(context.Background(), entry)
		if res.Down || res.Err == nil || !strings.Contains(res.Err.Error(), "inspecting the original") {
			t.Fatalf("reconcile = %+v", res)
		}
	})
	t.Run("the original cannot be renamed back or started", func(t *testing.T) {
		d := appDaemon801(t)
		entry, _ := runUntilCrash(t, d, JournalCreating)
		d.renameErr = func(string) error { return busy }
		d.startErr = func(*fakeContainer801) error { return busy }
		res := h(d).ReconcileContainerUpdate(context.Background(), entry)
		if res.Err == nil || !strings.Contains(res.Err.Error(), "renaming") {
			t.Fatalf("reconcile = %+v", res)
		}
	})
}

// A journal that cannot record the create step stops the update before
// the replacement exists: the original is put back under its name and
// started, and the failure is not blamed on the new image.
func TestContainerUpdateNeedsItsJournalBeforeTheCreate(t *testing.T) {
	d := appDaemon801(t)
	target := updateTarget801()
	target.Journal = func(e UpdateJournalEntry) error {
		if e.Phase == JournalCreating {
			return errors.New("disk full")
		}
		return nil
	}
	p, _ := (&ContainerHandler{cli: d}).NewUpdater(d).Prepare(context.Background(), target)
	if err := p.Stop(context.Background(), context.Background()); err != nil {
		t.Fatal(err)
	}
	out := p.Replace(context.Background())
	if out.Status != UpdateFailed || out.ContainerDown || !strings.Contains(out.Error, "disk full") {
		t.Fatalf("outcome = %+v", out)
	}
	app := d.byName("app")
	if app == nil || app.inspect.ID != appID801 || !app.inspect.State.Running {
		t.Fatalf("app = %+v, want the original running", app)
	}
	if len(d.containers) != 1 {
		t.Fatalf("containers = %d, want only the original", len(d.containers))
	}
}
