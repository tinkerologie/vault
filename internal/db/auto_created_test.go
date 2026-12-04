package db

import (
	"context"
	"testing"
)

func TestAutoCreatedEmptyMark(t *testing.T) {
	d := setupTestDB(t)
	ctx := context.Background()

	if got, err := d.IsUnconfiguredAutoCreated(ctx); err != nil || got {
		t.Fatalf("unmarked empty DB = (%v, %v), want (false, nil): only a daemon-created DB is deferred", got, err)
	}
	if err := d.MarkAutoCreatedEmpty(); err != nil {
		t.Fatal(err)
	}
	if got, err := d.IsUnconfiguredAutoCreated(ctx); err != nil || !got {
		t.Fatalf("marked empty DB = (%v, %v), want (true, nil)", got, err)
	}
	// Clearing is a no-op while the database is still empty.
	if err := d.ClearAutoCreatedEmptyIfConfigured(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := d.IsUnconfiguredAutoCreated(ctx); !got {
		t.Fatal("mark cleared on an unconfigured DB")
	}

	if _, err := d.CreateStorageDestination(StorageDestination{Name: "s", Type: "local", Config: "{}"}); err != nil {
		t.Fatal(err)
	}
	if got, err := d.IsUnconfiguredAutoCreated(ctx); err != nil || got {
		t.Fatalf("configured marked DB = (%v, %v), want (false, nil)", got, err)
	}
	if err := d.ClearAutoCreatedEmptyIfConfigured(ctx); err != nil {
		t.Fatal(err)
	}
	// Once configured, emptying it again counts as deliberate.
	if _, err := d.Exec(`DELETE FROM storage_destinations`); err != nil {
		t.Fatal(err)
	}
	if got, err := d.IsUnconfiguredAutoCreated(ctx); err != nil || got {
		t.Fatalf("deliberately emptied DB = (%v, %v), want (false, nil)", got, err)
	}
}

func TestAutoCreatedEmptyMark_ClosedDB(t *testing.T) {
	d := closedTestDB(t)
	ctx := context.Background()
	if err := d.MarkAutoCreatedEmpty(); err == nil {
		t.Error("MarkAutoCreatedEmpty on closed DB: want error")
	}
	if err := d.ClearAutoCreatedEmptyIfConfigured(ctx); err == nil {
		t.Error("ClearAutoCreatedEmptyIfConfigured on closed DB: want error")
	}
	if _, err := d.IsUnconfiguredAutoCreated(ctx); err == nil {
		t.Error("IsUnconfiguredAutoCreated on closed DB: want error")
	}
}

func TestIsUnconfiguredAutoCreated_CountError(t *testing.T) {
	d := setupTestDB(t)
	if err := d.MarkAutoCreatedEmpty(); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`DROP TABLE storage_destinations`); err != nil {
		t.Skipf("cannot drop table: %v", err)
	}
	if _, err := d.IsUnconfiguredAutoCreated(context.Background()); err == nil {
		t.Error("want error when configuration cannot be counted")
	}
}

func TestClearAutoCreatedEmpty_DeleteError(t *testing.T) {
	d := setupTestDB(t)
	if err := d.MarkAutoCreatedEmpty(); err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateStorageDestination(StorageDestination{Name: "s", Type: "local", Config: "{}"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`CREATE TRIGGER no_delete_settings BEFORE DELETE ON settings BEGIN SELECT RAISE(ABORT, 'no delete'); END`); err != nil {
		t.Fatal(err)
	}
	if err := d.ClearAutoCreatedEmptyIfConfigured(context.Background()); err == nil {
		t.Error("want error when the mark cannot be deleted")
	}
}
