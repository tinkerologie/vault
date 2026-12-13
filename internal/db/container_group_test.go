package db

import (
	"strings"
	"testing"
)

func TestContainerGroupMembership(t *testing.T) {
	cases := []struct {
		item      JobItem
		group     string
		coordOnly bool
	}{
		{JobItem{ItemType: "container", Settings: `{"group":"  media "}`}, "media", false},
		{JobItem{ItemType: "container", Settings: `{"group":"dl","skip_backup":true}`}, "dl", true},
		{JobItem{ItemType: "container", Settings: `{"skip_backup":true}`}, "", false},
		{JobItem{ItemType: "container", Settings: `{"group":"   ","skip_backup":true}`}, "", false},
		{JobItem{ItemType: "container", Settings: `{"group":7}`}, "", false},
		{JobItem{ItemType: "container", Settings: `not json`}, "", false},
		{JobItem{ItemType: "folder", Settings: `{"group":"media","skip_backup":true}`}, "", false},
	}
	for _, c := range cases {
		if got := c.item.ContainerGroup(); got != c.group {
			t.Errorf("%s %s: group = %q, want %q", c.item.ItemType, c.item.Settings, got, c.group)
		}
		if got := c.item.IsCoordinateOnly(); got != c.coordOnly {
			t.Errorf("%s %s: coordinate-only = %v, want %v", c.item.ItemType, c.item.Settings, got, c.coordOnly)
		}
	}
}

func TestNormalizeContainerGroupName(t *testing.T) {
	for in, want := range map[string][2]any{
		" media ":               {"media", false},
		"a\u0000b\n\nc":         {"a b c", true},
		"":                      {"", false},
		strings.Repeat("x", 70): {strings.Repeat("x", 64), true},
	} {
		got, changed := NormalizeContainerGroupName(in)
		if got != want[0] || changed != want[1] {
			t.Errorf("%q: got %q, %v", in, got, changed)
		}
	}
}
