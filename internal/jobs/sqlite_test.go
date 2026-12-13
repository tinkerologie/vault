package jobs

import (
	"errors"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

func TestSQLiteOnlineBackupValidation(t *testing.T) {
	for _, typ := range []string{"container", "folder"} {
		i, _, _ := newIntake(t)
		_, _, err := i.Create(validJob(), []db.JobItem{{ItemType: typ, ItemName: "x", Settings: `{"sqlite_online_backup":"yes"}`}})
		var ve *ValidationError
		if !errors.As(err, &ve) || ve.Field != "sqlite_online_backup" {
			t.Fatalf("%s: want a sqlite_online_backup ValidationError, got %v", typ, err)
		}
	}
	i, _, _ := newIntake(t)
	items := []db.JobItem{
		{ItemType: "container", ItemName: "a", Settings: `{"no_stop":true,"sqlite_online_backup":false}`},
		{ItemType: "container", ItemName: "b", Settings: `{"sqlite_online_backup":true}`},
		{ItemType: "container", ItemName: "c", Settings: `{"sqlite_online_backup":null}`},
	}
	if _, _, err := i.Create(validJob(), items); err != nil {
		t.Fatalf("valid values rejected: %v", err)
	}
}

func TestSQLiteOnlineBackupValidationSkipsOtherItems(t *testing.T) {
	err := validateSQLiteItemSettings([]db.JobItem{
		{ItemType: "vm", ItemName: "v", Settings: `{"sqlite_online_backup":"yes"}`},
		{ItemType: "folder", ItemName: "f", Settings: `{bad json`},
	})
	if err != nil {
		t.Fatalf("other item types and unparsable settings are not this check's concern: %v", err)
	}
}
