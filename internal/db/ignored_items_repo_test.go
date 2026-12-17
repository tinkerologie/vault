package db

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
)

func TestIgnoredItemsCRUDAndOrdering(t *testing.T) {
	t.Parallel()
	d, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	// Empty list returns non-nil slice and encodes as JSON [].
	items, err := d.ListIgnoredItems()
	if err != nil {
		t.Fatalf("ListIgnoredItems empty: %v", err)
	}
	if items == nil || len(items) != 0 {
		t.Fatalf("empty ListIgnoredItems = %#v, want empty non-nil slice", items)
	}
	raw, err := json.Marshal(items)
	if err != nil || string(raw) != "[]" {
		t.Fatalf("marshal empty items = %q (err=%v), want []", string(raw), err)
	}

	keys, err := d.ListIgnoredItemKeysContext(t.Context())
	if err != nil {
		t.Fatalf("ListIgnoredItemKeysContext empty: %v", err)
	}
	if keys == nil || len(keys) != 0 {
		t.Fatalf("empty keys = %#v, want empty non-nil slice", keys)
	}

	// Add in unsorted order.
	addedVM, created, err := d.AddIgnoredItem("vm", "ubuntu-test")
	if err != nil || !created {
		t.Fatalf("AddIgnoredItem vm: item=%+v created=%v err=%v", addedVM, created, err)
	}
	if addedVM.ItemType != "vm" || addedVM.ItemName != "ubuntu-test" || addedVM.CreatedAt.IsZero() {
		t.Fatalf("unexpected addedVM = %+v", addedVM)
	}

	if _, created, err := d.AddIgnoredItem("container", "sabnzbd"); err != nil || !created {
		t.Fatalf("AddIgnoredItem sabnzbd: created=%v err=%v", created, err)
	}
	if _, created, err := d.AddIgnoredItem("container", "gluetun"); err != nil || !created {
		t.Fatalf("AddIgnoredItem gluetun: created=%v err=%v", created, err)
	}

	// Duplicate insert is idempotent and preserves original created_at.
	dup, created, err := d.AddIgnoredItem("vm", "ubuntu-test")
	if err != nil {
		t.Fatalf("duplicate AddIgnoredItem: %v", err)
	}
	if created {
		t.Errorf("duplicate AddIgnoredItem created = true, want false")
	}
	if !dup.CreatedAt.Equal(addedVM.CreatedAt) {
		t.Errorf("duplicate created_at = %v, want %v", dup.CreatedAt, addedVM.CreatedAt)
	}

	// Deterministic ordering by (item_type, item_name).
	listed, err := d.ListIgnoredItems()
	if err != nil {
		t.Fatalf("ListIgnoredItems: %v", err)
	}
	gotPairs := make([]string, len(listed))
	for i, it := range listed {
		gotPairs[i] = it.ItemType + ":" + it.ItemName
	}
	wantPairs := []string{"container:gluetun", "container:sabnzbd", "vm:ubuntu-test"}
	if !reflect.DeepEqual(gotPairs, wantPairs) {
		t.Fatalf("ListIgnoredItems order = %v, want %v", gotPairs, wantPairs)
	}

	gotKeys, err := d.ListIgnoredItemKeysContext(t.Context())
	if err != nil {
		t.Fatalf("ListIgnoredItemKeysContext: %v", err)
	}
	if !reflect.DeepEqual(gotKeys, wantPairs) {
		t.Fatalf("ListIgnoredItemKeysContext = %v, want %v", gotKeys, wantPairs)
	}

	// Delete existing succeeds, deleting again returns ErrNotFound.
	if err := d.DeleteIgnoredItem("container", "sabnzbd"); err != nil {
		t.Fatalf("DeleteIgnoredItem: %v", err)
	}
	if err := d.DeleteIgnoredItem("container", "sabnzbd"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second DeleteIgnoredItem err = %v, want ErrNotFound", err)
	}

	remaining, err := d.ListIgnoredItemKeysContext(t.Context())
	if err != nil {
		t.Fatalf("ListIgnoredItemKeysContext after delete: %v", err)
	}
	if !reflect.DeepEqual(remaining, []string{"container:gluetun", "vm:ubuntu-test"}) {
		t.Fatalf("remaining = %v, want [container:gluetun vm:ubuntu-test]", remaining)
	}
}

func TestIgnoredItemsMigrationIsIdempotentAndSurvivesSnapshot(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "working.db")
	snapPath := filepath.Join(dir, "snapshot.db")

	d, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, _, err := d.AddIgnoredItem("container", "gluetun"); err != nil {
		t.Fatalf("AddIgnoredItem: %v", err)
	}
	if _, _, err := d.AddIgnoredItem("vm", "scratch-vm"); err != nil {
		t.Fatalf("AddIgnoredItem vm: %v", err)
	}

	sm := NewSnapshotManager(d, snapPath, "")
	if err := sm.SaveSnapshot(); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close working: %v", err)
	}

	// Reopen the snapshot database directly (runs schema migration idempotently)
	// and verify ignored_items survived.
	restored, err := Open(snapPath)
	if err != nil {
		t.Fatalf("Open snapshot: %v", err)
	}
	t.Cleanup(func() { _ = restored.Close() })

	keys, err := restored.ListIgnoredItemKeysContext(t.Context())
	if err != nil {
		t.Fatalf("ListIgnoredItemKeysContext restored: %v", err)
	}
	want := []string{"container:gluetun", "vm:scratch-vm"}
	if !reflect.DeepEqual(keys, want) {
		t.Fatalf("restored ignored keys = %v, want %v", keys, want)
	}
}

func TestJobAggregateUnignoresAddedItemsAtomically(t *testing.T) {
	t.Parallel()
	d, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	for _, pair := range [][2]string{
		{"container", "gluetun"},
		{"container", "keep-ignored"},
		{"vm", "ubuntu"},
		{"vm", "keep-vm"},
	} {
		if _, _, err := d.AddIgnoredItem(pair[0], pair[1]); err != nil {
			t.Fatalf("AddIgnoredItem %v: %v", pair, err)
		}
	}

	// Failed create (check error) must roll back and leave ignored_items untouched.
	_, _, err = d.CreateJobWithItems(t.Context(), Job{Name: "rejected"}, []JobItem{
		{ItemType: "container", ItemName: "gluetun", ItemID: "c1", Settings: "{}"},
	}, func(JobMutationState) error { return errors.New("boom") })
	if err == nil {
		t.Fatal("expected check error")
	}
	keys, _ := d.ListIgnoredItemKeysContext(t.Context())
	if len(keys) != 4 {
		t.Fatalf("ignored keys after rollback = %v, want all 4 preserved", keys)
	}

	// Legacy History Job must NOT un-ignore live containers.
	_, _, err = d.CreateJobWithItems(t.Context(), Job{
		Name:    "imported-legacy",
		JobKind: JobKindLegacyHistory,
	}, []JobItem{
		{ItemType: "container", ItemName: "gluetun", ItemID: "c1", Settings: "{}"},
	}, nil)
	if err != nil {
		t.Fatalf("CreateJobWithItems legacy: %v", err)
	}
	keys, _ = d.ListIgnoredItemKeysContext(t.Context())
	if len(keys) != 4 {
		t.Fatalf("ignored keys after legacy job = %v, want all 4 preserved", keys)
	}

	// Standard Job Create removes its container items from ignored_items.
	job, _, err := d.CreateJobWithItems(t.Context(), Job{Name: "nightly"}, []JobItem{
		{ItemType: "container", ItemName: "gluetun", ItemID: "c1", Settings: "{}"},
		{ItemType: "folder", ItemName: "/mnt/user/docs", ItemID: "/mnt/user/docs", Settings: "{}"},
	}, nil)
	if err != nil {
		t.Fatalf("CreateJobWithItems: %v", err)
	}
	keys, _ = d.ListIgnoredItemKeysContext(t.Context())
	wantAfterCreate := []string{"container:keep-ignored", "vm:keep-vm", "vm:ubuntu"}
	if !reflect.DeepEqual(keys, wantAfterCreate) {
		t.Fatalf("ignored keys after create = %v, want %v", keys, wantAfterCreate)
	}

	// Update with nil items preserves existing ignored items.
	if _, _, err := d.UpdateJobWithItems(t.Context(), job.ID, job, nil, nil); err != nil {
		t.Fatalf("UpdateJobWithItems nil items: %v", err)
	}
	keys, _ = d.ListIgnoredItemKeysContext(t.Context())
	if !reflect.DeepEqual(keys, wantAfterCreate) {
		t.Fatalf("ignored keys after nil update = %v, want %v", keys, wantAfterCreate)
	}

	// Update adding a VM un-ignores that VM while preserving others.
	_, _, err = d.UpdateJobWithItems(t.Context(), job.ID, job, []JobItem{
		{ItemType: "container", ItemName: "gluetun", ItemID: "c1", Settings: "{}"},
		{ItemType: "vm", ItemName: "ubuntu", ItemID: "vm1", Settings: "{}"},
	}, nil)
	if err != nil {
		t.Fatalf("UpdateJobWithItems with vm: %v", err)
	}
	keys, _ = d.ListIgnoredItemKeysContext(t.Context())
	wantAfterUpdate := []string{"container:keep-ignored", "vm:keep-vm"}
	if !reflect.DeepEqual(keys, wantAfterUpdate) {
		t.Fatalf("ignored keys after update = %v, want %v", keys, wantAfterUpdate)
	}
}

func TestDeleteIgnoredItemsForJobItemsTxAndClosedDBErrors(t *testing.T) {
	t.Parallel()
	d, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if _, _, err := d.AddIgnoredItem("container", "tx-app"); err != nil {
		t.Fatalf("AddIgnoredItem: %v", err)
	}
	tx, err := d.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if err := DeleteIgnoredItemsForJobItemsTx(t.Context(), tx, []JobItem{
		{ItemType: "container", ItemName: "tx-app"},
		{ItemType: "folder", ItemName: "/mnt/user/data"},
	}); err != nil {
		_ = tx.Rollback()
		t.Fatalf("DeleteIgnoredItemsForJobItemsTx: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	keys, err := d.ListIgnoredItemKeysContext(t.Context())
	if err != nil || len(keys) != 0 {
		t.Fatalf("keys after tx delete = %v (err=%v), want empty", keys, err)
	}

	// Closed DB returns errors on all repo operations.
	_ = d.Close()
	ctx := context.Background()
	if _, err := d.ListIgnoredItemsContext(ctx); err == nil {
		t.Error("ListIgnoredItemsContext on closed DB = nil, want error")
	}
	if _, err := d.ListIgnoredItemKeysContext(ctx); err == nil {
		t.Error("ListIgnoredItemKeysContext on closed DB = nil, want error")
	}
	if _, _, err := d.AddIgnoredItemContext(ctx, "container", "x"); err == nil {
		t.Error("AddIgnoredItemContext on closed DB = nil, want error")
	}
	if err := d.DeleteIgnoredItemContext(ctx, "container", "x"); err == nil {
		t.Error("DeleteIgnoredItemContext on closed DB = nil, want error")
	}
}

func TestIgnoredItemsMissingTableErrors(t *testing.T) {
	t.Parallel()
	d, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	if _, err := d.Exec(`DROP TABLE ignored_items`); err != nil {
		t.Fatalf("drop table: %v", err)
	}
	if _, _, err := d.AddIgnoredItem("container", "plex"); err == nil {
		t.Error("AddIgnoredItem without table = nil, want error")
	}
	if _, _, err := d.CreateJobWithItems(t.Context(), Job{Name: "j"}, []JobItem{
		{ItemType: "container", ItemName: "plex", ItemID: "c1", Settings: "{}"},
	}, nil); err == nil {
		t.Error("CreateJobWithItems without ignored_items table = nil, want error")
	}
}
