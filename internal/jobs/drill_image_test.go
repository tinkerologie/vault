package jobs

import (
	"errors"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

// A container item may name a custom drill image (#855); its shape is
// checked when the Job is saved, its presence when the drill runs.
func TestDrillImageValidation(t *testing.T) {
	for _, settings := range []string{
		`{"drill_image":5}`, `{"drill_image":"bad image"}`, `{"drill_image":"-x"}`,
	} {
		i, _, _ := newIntake(t)
		_, _, err := i.Create(validJob(), []db.JobItem{{ItemType: "container", ItemName: "pg", Settings: settings}})
		var ve *ValidationError
		if !errors.As(err, &ve) || ve.Field != "drill_image" {
			t.Fatalf("%s: want a drill_image ValidationError, got %v", settings, err)
		}
	}
	i, _, _ := newIntake(t)
	_, _, err := i.Create(validJob(), []db.JobItem{{ItemType: "folder", ItemName: "f", Settings: `{"drill_image":"postgres:16"}`}})
	var ve *ValidationError
	if !errors.As(err, &ve) || ve.Field != "drill_image" {
		t.Fatalf("folder: want a drill_image ValidationError, got %v", err)
	}
	i, _, _ = newIntake(t)
	items := []db.JobItem{
		{ItemType: "container", ItemName: "a", Settings: `{"database_dump":true,"drill_image":"postgres:17"}`},
		{ItemType: "container", ItemName: "b", Settings: `{"drill_image":""}`},
		{ItemType: "container", ItemName: "c", Settings: `{"drill_image":null}`},
		{ItemType: "folder", ItemName: "d", Settings: `{"drill_image":""}`},
	}
	if _, _, err := i.Create(validJob(), items); err != nil {
		t.Fatalf("valid values rejected: %v", err)
	}
}
