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
	if _, err := d.CreateStorageDestination(StorageDestination{Name: "s", Type: "local", Config: "{}"}); err != nil {
		t.Fatal(err)
	}
	if got, err := d.IsUnconfiguredAutoCreated(ctx); err != nil || got {
		t.Fatalf("configured marked DB = (%v, %v), want (false, nil)", got, err)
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

// TestAutoCreatedEmptyMarkClearedByFirstConfiguration: the first job or
// destination clears the mark through the schema triggers, so configuring
// and then emptying a database in one session counts as deliberate.
func TestAutoCreatedEmptyMarkClearedByFirstConfiguration(t *testing.T) {
	ctx := context.Background()
	for name, add := range map[string]func(d *DB) error{
		"storage": func(d *DB) error {
			_, err := d.CreateStorageDestination(StorageDestination{Name: "s", Type: "local", Config: "{}"})
			return err
		},
		"job": func(d *DB) error {
			_, err := d.CreateJob(Job{Name: "j"})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := setupTestDB(t)
			if err := d.MarkAutoCreatedEmpty(); err != nil {
				t.Fatal(err)
			}
			if err := add(d); err != nil {
				t.Fatal(err)
			}
			if _, err := d.Exec(`DELETE FROM jobs; DELETE FROM storage_destinations`); err != nil {
				t.Fatal(err)
			}
			if got, err := d.IsUnconfiguredAutoCreated(ctx); err != nil || got {
				t.Fatalf("configured then emptied = (%v, %v), want (false, nil)", got, err)
			}
		})
	}
}
