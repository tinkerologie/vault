package jobs

import (
	"reflect"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

func TestIntakeCreateAndUpdateUnignoreAddedItems(t *testing.T) {
	t.Parallel()
	d, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	destID, err := d.CreateStorageDestination(db.StorageDestination{
		Name:   "local-dest",
		Type:   "local",
		Config: `{"path":"/tmp/vault-ignored-test"}`,
	})
	if err != nil {
		t.Fatalf("CreateStorageDestination: %v", err)
	}

	for _, pair := range [][2]string{
		{"container", "gluetun"},
		{"container", "qbittorrent"},
		{"vm", "test-ubuntu"},
		{"vm", "keep-ignored-vm"},
	} {
		if _, _, err := d.AddIgnoredItem(pair[0], pair[1]); err != nil {
			t.Fatalf("AddIgnoredItem %v: %v", pair, err)
		}
	}

	intake := New(d, &fakeRunner{}, nil, nil, nil)

	// Creating a Job with an ignored container un-ignores it.
	created, _, err := intake.Create(db.Job{
		Name:          "nightly",
		StorageDestID: destID,
		Enabled:       true,
	}, []db.JobItem{
		{ItemType: "container", ItemName: "gluetun", ItemID: "c-gluetun", Settings: "{}"},
	})
	if err != nil {
		t.Fatalf("intake.Create: %v", err)
	}

	keys, err := d.ListIgnoredItemKeysContext(t.Context())
	if err != nil {
		t.Fatalf("ListIgnoredItemKeysContext: %v", err)
	}
	wantAfterCreate := []string{"container:qbittorrent", "vm:keep-ignored-vm", "vm:test-ubuntu"}
	if !reflect.DeepEqual(keys, wantAfterCreate) {
		t.Fatalf("after Create ignored keys = %v, want %v", keys, wantAfterCreate)
	}

	// Updating the Job to include an ignored VM un-ignores the VM too.
	_, _, err = intake.Update(created.ID, created, []db.JobItem{
		{ItemType: "container", ItemName: "gluetun", ItemID: "c-gluetun", Settings: "{}"},
		{ItemType: "vm", ItemName: "test-ubuntu", ItemID: "vm-ubuntu", Settings: "{}"},
	})
	if err != nil {
		t.Fatalf("intake.Update: %v", err)
	}

	keys, err = d.ListIgnoredItemKeysContext(t.Context())
	if err != nil {
		t.Fatalf("ListIgnoredItemKeysContext after update: %v", err)
	}
	wantAfterUpdate := []string{"container:qbittorrent", "vm:keep-ignored-vm"}
	if !reflect.DeepEqual(keys, wantAfterUpdate) {
		t.Fatalf("after Update ignored keys = %v, want %v", keys, wantAfterUpdate)
	}
}
