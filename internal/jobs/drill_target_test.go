package jobs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

func designate(t *testing.T, d *db.DB, name, kind string) {
	t.Helper()
	if _, err := d.AddDrillTarget(context.Background(), db.DrillTarget{ContainerName: name, ContainerID: "id-" + name, DBKind: kind, ConfirmedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

// A Job item may name a designated Drill Target of its database family
// (#856); a Drill Target can never be a Job item.
func TestDrillTargetValidation(t *testing.T) {
	cases := []struct {
		name     string
		items    []db.JobItem
		field    string
		contains string
	}{
		{"target backed up", []db.JobItem{{ItemType: "container", ItemName: "pg-drill"}}, "items", "is a drill target"},
		{"not a string", []db.JobItem{{ItemType: "container", ItemName: "pg", Settings: `{"drill_target":5}`}}, "drill_target", "container name"},
		{"bad name", []db.JobItem{{ItemType: "container", ItemName: "pg", Settings: `{"drill_target":"../x"}`}}, "drill_target", "container name"},
		{"folder", []db.JobItem{{ItemType: "folder", ItemName: "f", Settings: `{"drill_target":"pg-drill"}`}}, "drill_target", "only a container item"},
		{"with a drill image", []db.JobItem{{ItemType: "container", ItemName: "pg", Settings: `{"drill_target":"pg-drill","drill_image":"postgres:16"}`}}, "drill_target", "choose one"},
		{"itself", []db.JobItem{{ItemType: "container", ItemName: "pg", Settings: `{"drill_target":"pg"}`}}, "drill_target", "its own"},
		{"not designated", []db.JobItem{{ItemType: "container", ItemName: "pg", Settings: `{"drill_target":"other"}`}}, "drill_target", "is not a drill target"},
		{"another database", []db.JobItem{{ItemType: "container", ItemName: "mdb", Settings: `{"drill_target":"pg-drill","image":"mariadb:11"}`}}, "drill_target", "for postgres dumps, not mariadb"},
		{"another database by kind", []db.JobItem{{ItemType: "container", ItemName: "r", Settings: `{"drill_target":"pg-drill","database_kind":"redis"}`}}, "drill_target", "not redis"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			i, d, _ := newIntake(t)
			designate(t, d, "pg-drill", "postgres")
			_, _, err := i.Create(validJob(), tc.items)
			var ve *ValidationError
			if !errors.As(err, &ve) || ve.Field != tc.field || !strings.Contains(err.Error(), tc.contains) {
				t.Fatalf("want a %s ValidationError containing %q, got %v", tc.field, tc.contains, err)
			}
		})
	}
	i, d, _ := newIntake(t)
	designate(t, d, "pg-drill", "postgres")
	designate(t, d, "valkey-drill", "valkey")
	items := []db.JobItem{
		{ItemType: "container", ItemName: "pg", Settings: `{"database_dump":true,"drill_target":"pg-drill","image":"postgres:16"}`},
		{ItemType: "container", ItemName: "cache", Settings: `{"drill_target":"valkey-drill","database_kind":"redis"}`},
		{ItemType: "container", ItemName: "b", Settings: `{"drill_target":""}`},
		{ItemType: "container", ItemName: "c", Settings: `{"drill_target":null}`},
	}
	if _, _, err := i.Create(validJob(), items); err != nil {
		t.Fatalf("valid values rejected: %v", err)
	}
}

// A designation that lands between the check and the write is refused by
// the database and still reported as a validation error (#856).
func TestSaveErrorReportsALateDrillTarget(t *testing.T) {
	err := saveError(fmt.Errorf("insert job item: %w", fmt.Errorf("pg-drill: %w", db.ErrContainerIsDrillTarget)))
	var ve *ValidationError
	if !errors.As(err, &ve) || ve.Field != "items" || !errors.Is(err, db.ErrContainerIsDrillTarget) || !strings.Contains(err.Error(), "pg-drill") {
		t.Fatalf("err = %v", err)
	}
	if other := errors.New("disk I/O error"); saveError(other) != other {
		t.Fatal("an unrelated error was rewritten")
	}
}
