package jobs

import (
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

func groupItem(settings string) []db.JobItem {
	return []db.JobItem{{ItemType: "container", ItemName: "app", Settings: settings}}
}

// Container Group membership (#800): group is a short name, skip_backup
// (Coordinate stop/start only) needs a group, and both are 400s with the
// field named when malformed.
func TestValidateContainerGroupSettings(t *testing.T) {
	for _, tc := range []struct {
		settings, field string
	}{
		{`{"group":"media"}`, ""},
		{`{"group":"media","skip_backup":true}`, "skip_backup"}, // the group backs nothing up
		{`{"group":"","skip_backup":false}`, ""},
		{`{"group":null}`, ""},
		{`{"group":" Media Stack "}`, ""},
		{`{"group":7}`, "group"},
		{`{"group":"` + strings.Repeat("g", 65) + `"}`, "group"},
		{`{"group":"bad\u0007name"}`, "group"},
		{`{"skip_backup":"yes","group":"g"}`, "skip_backup"},
		{`{"skip_backup":true}`, "skip_backup"},
		{`{"skip_backup":true,"group":"   "}`, "skip_backup"},
	} {
		err := validateContainerItemSettings(groupItem(tc.settings))
		if tc.field == "" {
			if err != nil {
				t.Errorf("%s: unexpected error %v", tc.settings, err)
			}
			continue
		}
		ve, ok := IsValidation(err)
		if !ok || ve.Field != tc.field {
			t.Errorf("%s: err = %v, want a validation error on %s", tc.settings, err, tc.field)
		}
	}
	// A 64-rune name in a multi-byte script is still allowed.
	if err := validateContainerItemSettings(groupItem(`{"group":"` + strings.Repeat("é", 64) + `"}`)); err != nil {
		t.Errorf("64 runes must be allowed: %v", err)
	}
}

// A Container Group must back up at least one container: a group made only
// of Coordinate stop/start only containers would run without archiving
// anything.
func TestValidateContainerGroupBacksSomethingUp(t *testing.T) {
	items := []db.JobItem{
		{ItemType: "container", ItemName: "vpn", Settings: `{"group":"dl","skip_backup":true}`},
		{ItemType: "container", ItemName: "qbit", Settings: `{"group":" dl "}`},
		{ItemType: "container", ItemName: "proxy", Settings: `{"group":"edge","skip_backup":true}`},
		{ItemType: "container", ItemName: "auth", Settings: `{"group":"edge","skip_backup":true}`},
	}
	ve, ok := IsValidation(validateContainerItemSettings(items))
	if !ok || ve.Field != "skip_backup" || !strings.Contains(ve.Message, `"edge"`) {
		t.Fatalf("err = %+v", ve)
	}
	if err := validateContainerItemSettings(items[:2]); err != nil {
		t.Fatalf("dl backs up qbit: %v", err)
	}
}
