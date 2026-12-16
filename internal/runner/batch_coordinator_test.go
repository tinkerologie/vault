package runner

import (
	"context"
	"slices"
	"sort"
	"sync"
	"testing"

	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/snapresume"
)

// strictSnaps is a batchSnapshotter whose sessions do NOT hide duplicate
// Release calls behind sync.Once, so tests can verify the coordinator itself
// enforces the release-once invariant.
type strictSnaps struct {
	ev         *orchEvents
	ineligible map[string]string
	mu         sync.Mutex
	releases   int
}

func (s *strictSnaps) Plan(sources []string) (batchSnapshotPlan, error) {
	sorted := slices.Clone(sources)
	sort.Strings(sorted)
	for _, src := range sorted {
		if reason, ok := s.ineligible[src]; ok {
			return nil, &snapresume.IneligibleError{Reason: reason}
		}
	}
	return &strictSnapPlan{s: s, sources: sorted}, nil
}

type strictSnapPlan struct {
	s       *strictSnaps
	sources []string
}

func (p *strictSnapPlan) Filesystem() snapresume.Filesystem { return snapresume.ZFS }
func (p *strictSnapPlan) Targets() []string                 { return []string{"cache/appdata"} }
func (p *strictSnapPlan) Take(context.Context) (batchSnapshotSession, error) {
	p.s.ev.add("snapshot")
	return &strictSnapSession{p: p}, nil
}

type strictSnapSession struct {
	p *strictSnapPlan
}

func (s *strictSnapSession) ReadPath(src string) (string, bool) {
	if slices.Contains(s.p.sources, src) {
		return "/snap" + src, true
	}
	return "", false
}
func (s *strictSnapSession) Filesystem() snapresume.Filesystem { return snapresume.ZFS }
func (s *strictSnapSession) Release() {
	s.p.s.ev.add("release")
	s.p.s.mu.Lock()
	s.p.s.releases++
	s.p.s.mu.Unlock()
}

func (s *strictSnaps) releaseCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.releases
}

// TestBatchCoordinatorSafetyInvariants verifies the shared ADR 0017 safety
// invariants across both Container Groups (one_by_one) and stop_all mode:
//   - never start a container Vault did not stop
//   - restart stopped containers in start order with autostart waits
//   - restart stopped containers in start order after run cancellation
//   - release every shared snapshot exactly once, after its last reader
func TestBatchCoordinatorSafetyInvariants(t *testing.T) {
	modes := []struct {
		name string
		mode string
	}{
		{name: "container_group", mode: "one_by_one"},
		{name: "stop_all", mode: "stop_all"},
	}

	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			t.Run("never_start_container_vault_did_not_stop", func(t *testing.T) {
				f := newGroupFixture(t, m.mode, "0=\"db\"\n1=\"app\"\n2=\"idle\"\n", "", [][2]string{
					{"app", `{"group":"stack","no_stop":true}`},
					{"db", `{"group":"stack"}`},
					{"idle", `{"group":"stack"}`},
				})
				f.docker.running["id-idle"] = false
				run := f.run(t)
				if run.Status != "completed" || run.ItemsDone != 3 {
					t.Fatalf("run = %s done=%d failed=%d", run.Status, run.ItemsDone, run.ItemsFailed)
				}
				if got := f.ev.only("stop:", "start:"); got != "stop:db start:db" {
					t.Fatalf("stops/starts = %q, want %q", got, "stop:db start:db")
				}
				if f.running("idle") {
					t.Fatal("idle container was never stopped by Vault and must not be started")
				}
				for _, untouched := range []string{"app", "idle"} {
					if _, set := f.backup.settings[untouched][engine.SettingRunningBeforeStop]; set {
						t.Errorf("%s was not stopped by Vault: %v", untouched, f.backup.settings[untouched])
					}
					if f.backup.views[untouched] {
						t.Errorf("%s must not read a shared snapshot", untouched)
					}
				}
			})

			t.Run("start_order_restart_with_autostart_waits", func(t *testing.T) {
				f := newGroupFixture(t, m.mode, "0=\"db\"\n1=\"cache\"\n2=\"app\"\n", "db 5\ncache 7\napp 9\n", [][2]string{
					{"app", `{"group":"stack","snapshot_resume":"off"}`},
					{"cache", `{"group":"stack","snapshot_resume":"off"}`},
					{"db", `{"group":"stack","snapshot_resume":"off"}`},
				})
				run := f.run(t)
				if run.Status != "completed" || run.ItemsDone != 3 {
					t.Fatalf("run = %s done=%d failed=%d", run.Status, run.ItemsDone, run.ItemsFailed)
				}
				want := "stop:app stop:cache stop:db archive:db archive:cache archive:app start:db wait:5s start:cache wait:7s start:app"
				if got := f.ev.only("stop:", "start:", "wait:", "archive:"); got != want {
					t.Fatalf("sequence =\n %s\nwant\n %s", got, want)
				}
				for _, name := range []string{"db", "cache", "app"} {
					if !f.running(name) {
						t.Errorf("%s left down", name)
					}
				}
			})

			t.Run("restart_after_cancellation", func(t *testing.T) {
				f := newGroupFixture(t, m.mode, "0=\"db\"\n1=\"app\"\n2=\"web\"\n", "db 30\napp 15\n", [][2]string{
					{"app", `{"group":"stack","snapshot_resume":"off"}`},
					{"db", `{"group":"stack","snapshot_resume":"off"}`},
					{"web", `{"snapshot_resume":"off"}`},
				})
				f.backup.cancelOn = "db"
				f.backup.cancel = func() { _ = f.r.CancelJob(f.jobID) }
				run := f.run(t)
				if run.Status != "cancelled" {
					t.Fatalf("status = %s, want cancelled", run.Status)
				}
				wantStarts := "start:db start:app"
				if m.mode == "stop_all" {
					wantStarts = "start:db start:app start:web"
				}
				if got := f.ev.only("start:"); got != wantStarts {
					t.Fatalf("starts = %q, want %q", got, wantStarts)
				}
				if got := f.ev.only("wait:"); got != "" {
					t.Fatalf("cancelled restart must skip autostart waits, got %q", got)
				}
				if got := f.ev.only("archive:"); got != "archive:db" {
					t.Fatalf("nothing after cancelled item may archive, got %q", got)
				}
				for _, name := range []string{"db", "app", "web"} {
					if !f.running(name) {
						t.Errorf("%s left down after cancel", name)
					}
				}
			})

			t.Run("release_once_after_last_reader", func(t *testing.T) {
				f := newGroupFixture(t, m.mode, "0=\"db\"\n1=\"app\"\n2=\"media\"\n3=\"tail\"\n", "", [][2]string{
					{"tail", ""},
					{"media", ""},
					{"app", `{"group":"stack"}`},
					{"db", `{"group":"stack"}`},
				})
				strict := &strictSnaps{
					ev: f.ev,
					ineligible: map[string]string{
						"/mnt/cache/appdata/media": "media is on XFS",
						"/mnt/cache/appdata/tail":  "tail is on XFS",
					},
				}
				f.r.batchSnapshots = strict
				run := f.run(t)
				if run.Status != "completed" || run.ItemsDone != 4 {
					t.Fatalf("run = %s done=%d failed=%d", run.Status, run.ItemsDone, run.ItemsFailed)
				}
				if got := strict.releaseCount(); got != 1 {
					t.Fatalf("raw Release() calls = %d, want exactly 1 (events: %s)", got, f.ev.only("snapshot", "archive:", "release"))
				}
				seq := f.ev.only("snapshot", "archive:", "release")
				want := "snapshot archive:db archive:app release archive:media archive:tail"
				if seq != want {
					t.Fatalf("sequence =\n %s\nwant\n %s", seq, want)
				}
			})

			t.Run("release_once_and_restart_on_panic", func(t *testing.T) {
				f := newGroupFixture(t, m.mode, "0=\"db\"\n1=\"app\"\n", "", [][2]string{
					{"app", `{"group":"stack"}`},
					{"db", `{"group":"stack"}`},
				})
				strict := &strictSnaps{ev: f.ev}
				f.r.batchSnapshots = strict
				f.backup.panicOn = "app"
				run := f.run(t)
				if run.Status != "failed" {
					t.Fatalf("status = %s, want failed", run.Status)
				}
				if got := strict.releaseCount(); got != 1 {
					t.Fatalf("raw Release() calls on panic = %d, want exactly 1", got)
				}
				for _, name := range []string{"db", "app"} {
					if !f.running(name) {
						t.Errorf("%s left down after panic", name)
					}
				}
			})

			t.Run("release_once_after_cancellation_with_snapshot", func(t *testing.T) {
				f := newGroupFixture(t, m.mode, "0=\"db\"\n1=\"app\"\n", "", [][2]string{
					{"app", `{"group":"stack"}`},
					{"db", `{"group":"stack"}`},
				})
				strict := &strictSnaps{ev: f.ev}
				f.r.batchSnapshots = strict
				f.backup.cancelOn = "db"
				f.backup.cancel = func() { _ = f.r.CancelJob(f.jobID) }
				run := f.run(t)
				if run.Status != "cancelled" {
					t.Fatalf("status = %s, want cancelled", run.Status)
				}
				if got := strict.releaseCount(); got != 1 {
					t.Fatalf("raw Release() calls on cancel = %d, want exactly 1", got)
				}
				for _, name := range []string{"db", "app"} {
					if !f.running(name) {
						t.Errorf("%s left down after cancel", name)
					}
				}
			})
		})
	}
}

func TestStopAllBatchNilSafe(t *testing.T) {
	var b *stopAllBatch
	if errs := b.begin(context.Background(), nil, nil); len(errs) != 0 {
		t.Fatalf("nil begin = %v", errs)
	}
	ctx := context.Background()
	if got := b.prepare(ctx, "x", map[string]any{}); got != ctx {
		t.Fatal("nil prepare altered context")
	}
	b.step("x")
	b.release()
	if got := b.remainingDown(); got != nil {
		t.Fatalf("nil remainingDown = %v", got)
	}
	if errs := b.restartRemaining(ctx); errs != nil {
		t.Fatalf("nil restartRemaining = %v", errs)
	}
	b.abandon()
}

