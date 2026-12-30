package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	containertypes "github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
)

// A running container writes its last files while it stops, and a volume that was
// unchanged before the stop is written until then. The next run must have the
// second change, and must not stop the container again for the first (#1131).
func TestNextRunHasWhatChangedAroundTheStop(t *testing.T) {
	config, media := t.TempDir(), t.TempDir()
	write := func(dir, name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(config, "app.conf", "a")
	write(media, "film", "a")
	old := time.Now().Add(-time.Hour)
	for _, p := range []string{filepath.Join(config, "app.conf"), config, filepath.Join(media, "film"), media} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	mock := chunkedMockWithVolume(t, media)
	mock.inspectResp.Container.State.Running = true
	mock.inspectResp.Container.Mounts = append(mock.inspectResp.Container.Mounts,
		containertypes.MountPoint{Type: mounttypes.TypeBind, Source: config, Destination: "/config"})
	atStop := func() {}
	h := &ContainerHandler{cli: stopHookClient{mock, func() { atStop() }}}

	since, volumes := time.Now().Add(-time.Minute), map[string]string{}
	run := func() (stopped bool, archived []string) {
		t.Helper()
		mock.stopCalled = false
		var got ReadStart
		ctx := WithReadStartReporter(t.Context(), func(s ReadStart) { got = s })
		result, err := h.Backup(ctx, BackupItem{Name: "test", Type: "container", Settings: map[string]any{
			"appdata_only": false, "id": "abc123",
			"changed_since":             since.Format(time.RFC3339Nano),
			SettingVolumesChangedSince:  volumes,
			"prev_volume_listing_paths": listedNow(t, media, config),
		}}, t.TempDir(), noopProgress)
		if err != nil {
			t.Fatal(err)
		}
		since, volumes = got.Item, map[string]string{}
		for source, from := range got.Volumes {
			volumes[source] = from.Format(time.RFC3339Nano)
		}
		for _, f := range result.Files {
			for name, dir := range map[string]string{"config": config, "media": media} {
				if strings.HasPrefix(f.Name, volumeArchiveBase(dir)) && !strings.HasSuffix(f.Name, IndexSuffix) && !strings.HasSuffix(f.Name, ListingSuffix) {
					archived = append(archived, name)
				}
			}
		}
		return mock.stopCalled, archived
	}
	wait := func() { time.Sleep(20 * time.Millisecond) } // the clock of file times has steps, which the runner allows for

	write(config, "app.conf", "b")
	atStop = func() {
		wait()
		write(config, "last-words", "written while it stops")
		write(media, "film", "b")
		wait()
	}
	if stopped, archived := run(); !stopped || len(archived) != 1 || archived[0] != "config" {
		t.Fatalf("first run: stopped %v, archived %v", stopped, archived)
	}
	if len(volumes) != 1 || volumes[media] == "" {
		t.Fatalf("volumes with an earlier time = %v", volumes)
	}
	atStop = wait
	if stopped, archived := run(); !stopped || len(archived) != 1 || archived[0] != "media" {
		t.Fatalf("second run: stopped %v, archived %v, want the film", stopped, archived)
	}
	// The config volume was unchanged in the second run. Nothing changed since.
	if stopped, archived := run(); stopped || len(archived) != 0 {
		t.Errorf("third run: stopped %v, archived %v", stopped, archived)
	}
}

// The files of a shared snapshot are from before the container started again.
func TestReadStartOfASharedSnapshot(t *testing.T) {
	f := newSnapFixture(t)
	f.item.Settings["no_stop"] = true
	taken := time.Now().Add(-time.Hour)
	ctx := WithSnapshotView(context.Background(), &fakeSession{f: f.snaps}, taken)
	var got ReadStart
	if _, err := f.h.Backup(WithReadStartReporter(ctx, func(s ReadStart) { got = s }), f.item, t.TempDir(), f.progress()); err != nil {
		t.Fatal(err)
	}
	if !got.Item.Equal(taken) {
		t.Errorf("read from %v, want %v", got.Item, taken)
	}
}

func TestVolumeSince(t *testing.T) {
	since := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	earlier := volumeSince(map[string]any{SettingVolumesChangedSince: map[string]string{
		"/earlier": "2026-12-30T09:00:00.5Z", "/later": "2026-12-30T11:00:00Z", "/bad": "x",
	}}, since)
	for source, want := range map[string]time.Time{"/earlier": since.Add(-time.Hour + 500*time.Millisecond), "/later": since, "/bad": since, "/none": since} {
		if got := earlier(source); !got.Equal(want) {
			t.Errorf("%s: %v, want %v", source, got, want)
		}
	}
}

// The list of files has whole seconds, so a change in the second of the reference
// time counts, also when that time has a fraction.
func TestDeriveIncrementalKeepsAChangeInTheSameSecond(t *testing.T) {
	src, full, out := t.TempDir(), t.TempDir(), t.TempDir()
	second := time.Now().Add(-time.Hour).Truncate(time.Second)
	for name, at := range map[string]time.Time{"same": second.Add(-time.Minute), "changed": second.Add(700 * time.Millisecond)} {
		p := filepath.Join(src, name)
		if err := os.WriteFile(p, []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	item := BackupItem{Name: "docs", Type: "folder", Settings: map[string]any{"path": src}}
	result, err := (&FolderHandler{}).Backup(t.Context(), item, full, noopProgress)
	if err != nil {
		t.Fatal(err)
	}
	item.Settings["changed_since"] = second.Add(500 * time.Millisecond).UTC().Format(time.RFC3339Nano)
	item.Settings["prev_listing_paths"] = listedNow(t, src)[src]
	if _, err := DeriveIncremental(t.Context(), item, result, full, out, func() {}); err != nil {
		t.Fatal(err)
	}
	archive, err := findArchive(out, "data.tar")
	if err != nil {
		t.Fatal(err)
	}
	idx, err := readStagedList(archive + IndexSuffix)
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, e := range idx.Files {
		if !e.IsDir {
			files = append(files, e.Path)
		}
	}
	if len(files) != 1 || files[0] != "changed" {
		t.Errorf("the step has %v, want only the changed file", files)
	}
}
