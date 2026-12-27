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
	"github.com/tinkerologie/vault/internal/snapresume"
)

// Review findings on #799.

// A volume the session cannot map is never read live from the restarted
// container while the item reports snapshot mode: the item fails.
func TestBackupFailsRatherThanReadingLiveWhenAVolumeIsNotInTheSnapshot(t *testing.T) {
	f := newSnapFixture(t)
	f.snaps.snapDirs = map[string]string{} // the session maps nothing
	_, err := f.h.Backup(context.Background(), f.item, t.TempDir(), f.progress())
	if err == nil || !strings.Contains(err.Error(), "refusing to read it live") {
		t.Fatalf("err = %v, want the missing-volume failure", err)
	}
	ev := f.ev.list()
	if !slices.Contains(ev, "release") || countOf(ev, "start") != 1 {
		t.Fatalf("sequence = %v (one start, snapshot released)", ev)
	}
}

func TestBackupChunkedFailsRatherThanReadingLiveWhenAVolumeIsNotInTheSnapshot(t *testing.T) {
	f := newSnapFixture(t)
	f.snaps.snapDirs = map[string]string{}
	repo, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()
	_, err := f.h.BackupChunked(context.Background(), f.item, repo, nil, f.progress())
	if err == nil || !strings.Contains(err.Error(), "refusing to read it live") {
		t.Fatalf("err = %v, want the missing-volume failure", err)
	}
	if ev := f.ev.list(); !slices.Contains(ev, "release") || countOf(ev, "start") != 1 {
		t.Fatalf("sequence = %v", ev)
	}
}

func countOf(list []string, s string) int {
	n := 0
	for _, v := range list {
		if v == s {
			n++
		}
	}
	return n
}

// Eligibility that changes after the stop is a plain fallback (the reason
// is the re-check's), not a creation failure.
func TestBackupFallsBackWhenEligibilityChangesAfterTheStop(t *testing.T) {
	f := newSnapFixture(t)
	f.snaps.takeErr = &snapresume.IneligibleError{Reason: "/mnt/user/appdata changed after the container stopped: it spans 2 disks or pools"}
	res, err := f.h.Backup(context.Background(), f.item, t.TempDir(), f.progress())
	if err != nil {
		t.Fatal(err)
	}
	rep, _ := SnapshotResumeReportFrom(res)
	if rep.Mode != SnapshotModeFallback || rep.CreateFailed || !strings.Contains(rep.FallbackReason, "changed after the container stopped") {
		t.Fatalf("report = %+v", rep)
	}
}

// The differential "unchanged" check never skips the stop of a container
// whose Database Dump is on: the dump writes while the container runs, so
// the volumes must be archived stopped (the rule #800 shares).
func TestUnchangedCheckNeverSkipsAContainerWithADatabaseDump(t *testing.T) {
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	for name, dump := range map[string]bool{"without dump": false, "with dump": true} {
		t.Run(name, func(t *testing.T) {
			f := newSnapFixture(t)
			f.item.Settings["snapshot_resume"] = false
			f.item.Settings["changed_since"] = future
			f.item.Settings["prev_volume_listing_paths"] = listedNow(t, f.live)
			f.item.Settings["database_dump"] = dump
			if _, err := f.h.Backup(context.Background(), f.item, t.TempDir(), f.progress()); err != nil {
				t.Fatalf("Backup: %v", err)
			}
			stopped := slices.Contains(f.ev.list(), "stop")
			if stopped != dump {
				t.Fatalf("stopped = %v, want %v (events %v)", stopped, dump, f.ev.list())
			}
		})
	}
}

func TestChunkedUnchangedCheckNeverSkipsAContainerWithADatabaseDump(t *testing.T) {
	f := newSnapFixture(t)
	f.item.Settings["snapshot_resume"] = false
	f.item.Settings["changed_since"] = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	f.item.Settings["database_dump"] = true
	repo, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()
	if _, err := f.h.BackupChunked(context.Background(), f.item, repo, nil, f.progress()); err != nil {
		t.Fatalf("BackupChunked: %v", err)
	}
	if !slices.Contains(f.ev.list(), "stop") {
		t.Fatalf("a dump container was not stopped: %v", f.ev.list())
	}
}

// A leftover .vault_snap_* directory never makes a tree look changed.
func TestChangeWalkSkipsVaultSnapshots(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "old.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	snap := filepath.Join(dir, ".vault_snap_20261213_104207_1")
	if err := os.MkdirAll(filepath.Join(snap, "copy"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snap, "copy", "new.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	for _, p := range []string{filepath.Join(dir, "old.txt"), dir} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	since := time.Now().Add(-24 * time.Hour)
	changed, err := pathChangedSinceWithPrev(context.Background(), dir, since, map[string]struct{}{"old.txt": {}})
	if err != nil || changed {
		t.Fatalf("changed = %v, %v; a Vault snapshot must not count", changed, err)
	}
}

// The compression probe ignores a leftover snapshot's contents.
func TestCompressionProbeSkipsVaultSnapshots(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.xml"), make([]byte, 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	snap := filepath.Join(dir, ".vault_snap_20261213_104207_1")
	if err := os.MkdirAll(snap, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snap, "movie.mp4"), make([]byte, 100000), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := MaybeDowngradeCompression(dir, CompressionZstd); got != CompressionZstd {
		t.Fatalf("compression = %q; the snapshot's files must not count", got)
	}
}
