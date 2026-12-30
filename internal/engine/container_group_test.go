package engine

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/dedup"
)

// A container a batch orchestrator restarted after a shared snapshot (#800)
// must be archived from that snapshot. If the view does not cover it, the
// engine refuses rather than reading the running container's live tree.
func TestSharedViewRequiredRefusesLiveRead(t *testing.T) {
	for _, tc := range []struct {
		name string
		ctx  func(f *snapFixture) context.Context
	}{
		{"view misses the volume", func(f *snapFixture) context.Context {
			return WithSnapshotView(context.Background(), &fakeSession{f: &fakeSnapshotter{ev: f.ev}}, time.Now())
		}},
		{"no view at all", func(*snapFixture) context.Context { return context.Background() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSnapFixture(t)
			f.item.Settings["no_stop"] = true
			f.item.Settings[SettingSnapshotViewRequired] = true
			_, err := f.h.Backup(tc.ctx(f), f.item, t.TempDir(), f.progress())
			if err == nil || !strings.Contains(err.Error(), "refusing to read it live") {
				t.Fatalf("classic err = %v", err)
			}
			repo, _, cleanup := dedup.NewTestRepoForEngine(t)
			defer cleanup()
			_, err = f.h.BackupChunked(tc.ctx(f), f.item, repo, nil, f.progress())
			if err == nil || !strings.Contains(err.Error(), "refusing to read it live") {
				t.Fatalf("chunked err = %v", err)
			}
			if slices.Contains(f.ev.list(), "archive") {
				t.Fatal("must fail before archiving anything")
			}
		})
	}
}

// A container with no volumes needs nothing from a snapshot, so a required
// view is satisfied trivially.
func TestSharedViewRequiredWithoutVolumes(t *testing.T) {
	f := newSnapFixture(t)
	f.docker.inspectResp.Container.Mounts = nil
	f.item.Settings["no_stop"] = true
	f.item.Settings[SettingSnapshotViewRequired] = true
	if _, err := f.h.Backup(context.Background(), f.item, t.TempDir(), f.progress()); err != nil {
		t.Fatalf("Backup: %v", err)
	}
}

// A Database Dump taken before a batch stop is not torn, and neither are
// volumes read from a shared snapshot of the stopped container: no replay
// marker even though the container is running again when archived.
func TestSharedViewWritesNoReplayMarker(t *testing.T) {
	f := newSnapFixture(t)
	f.item.Settings["no_stop"] = true
	f.item.Settings["database_dump"] = true
	f.item.Settings[SettingSnapshotViewRequired] = true
	staged := filepath.Join(t.TempDir(), "vault-dbdump-1-database.sql")
	if err := os.WriteFile(staged, []byte("SQL"), 0o600); err != nil {
		t.Fatal(err)
	}
	dump := capturedDump790(t, staged)
	dump.Report.ItemName = "plex"
	ctx := WithSnapshotView(WithPreStopDatabaseDumps(context.Background(), map[string]*LiveDatabaseDump{"plex": dump}), &fakeSession{f: f.snaps}, time.Now())
	dest := t.TempDir()
	res, err := f.h.Backup(ctx, f.item, dest, f.progress())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dest, DatabaseReplayMarker)); err == nil {
		t.Fatal("replay marker written for a snapshot-consistent backup")
	}
	if !strings.Contains(strings.Join(archivedNames(t, dest, f.live), ","), "snapshot.txt") {
		t.Fatal("not archived from the shared snapshot")
	}
	if rep, _ := SnapshotResumeReportFrom(res); rep.Mode != SnapshotModeZFS {
		t.Fatalf("mode = %q", rep.Mode)
	}

	// Chunked: no replay key either.
	f2 := newSnapFixture(t)
	f2.item.Settings["no_stop"] = true
	f2.item.Settings["database_dump"] = true
	staged2 := filepath.Join(t.TempDir(), "vault-dbdump-2-database.sql")
	if err := os.WriteFile(staged2, []byte("SQL"), 0o600); err != nil {
		t.Fatal(err)
	}
	dump2 := capturedDump790(t, staged2)
	ctx2 := WithSnapshotView(WithPreStopDatabaseDumps(context.Background(), map[string]*LiveDatabaseDump{"plex": dump2}), &fakeSession{f: f2.snaps}, time.Now())
	repo, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()
	id, err := f2.h.BackupChunked(ctx2, f2.item, repo, nil, f2.progress())
	if err != nil {
		t.Fatal(err)
	}
	_ = repo.Flush()
	m, err := repo.GetManifest(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := m.Files[ContainerDBReplayKey]; ok {
		t.Fatal("replay key written for a snapshot-consistent chunked backup")
	}
}

// ProbeContainer tells a batch orchestrator, before anything stops, whether
// a container runs, which volume sources its backup reads (the snapshot
// plan's input) and whether any changed since the reference.
func TestProbeContainer(t *testing.T) {
	f := newSnapFixture(t)
	p, err := f.h.ProbeContainer(context.Background(), f.item)
	if err != nil {
		t.Fatal(err)
	}
	if p.ID != "plex-id" || !p.Running || !p.Changed || !slices.Equal(p.Sources, []string{f.live}) {
		t.Fatalf("probe (full backup) = %+v", p)
	}

	// Differential: nothing newer than changed_since → unchanged.
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(filepath.Join(f.live, "live-only.txt"), old, old)
	_ = os.Chtimes(f.live, old, old)
	f.item.Settings["changed_since"] = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	if p, err = f.h.ProbeContainer(context.Background(), f.item); err != nil || p.Changed {
		t.Fatalf("unchanged probe = %+v, %v", p, err)
	}
	if err := os.WriteFile(filepath.Join(f.live, "new.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if p, _ = f.h.ProbeContainer(context.Background(), f.item); !p.Changed {
		t.Fatal("a new file must count as changed")
	}

	// A stale stored ID is resolved by name, as Backup does.
	f.docker.inspectErrFor = "plex-id"
	if p, err = f.h.ProbeContainer(context.Background(), f.item); err != nil || p.ID != "plex-id" {
		t.Fatalf("resolve by name: %+v %v", p, err)
	}

	// A cancelled change check is an error, never "unchanged".
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = f.h.ProbeContainer(cancelled, f.item); err == nil {
		t.Fatal("a cancelled change check must fail the probe")
	}

	// Without a stored ID the name is used; a container that is gone fails.
	delete(f.item.Settings, "id")
	f.docker.inspectErrFor = f.item.Name
	if _, err = f.h.ProbeContainer(context.Background(), f.item); err == nil || !strings.Contains(err.Error(), "inspecting container") {
		t.Fatalf("missing container: %v", err)
	}
}

func TestLiveCopyBeforeStopExported(t *testing.T) {
	for _, c := range []struct {
		settings map[string]any
		want     bool
	}{
		{map[string]any{}, false},
		{map[string]any{"database_dump": true}, true},
		{map[string]any{SettingSQLiteOnlineBackup: true}, true},
		{map[string]any{"no_stop": true}, true}, // #791 default for a Keep running container
		{map[string]any{"no_stop": true, SettingSQLiteOnlineBackup: false}, false},
	} {
		if got := LiveCopyBeforeStop(c.settings); got != c.want {
			t.Errorf("%v: got %v", c.settings, got)
		}
	}
}
