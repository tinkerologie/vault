package db

import (
	"strings"
	"unicode"
)

// MaxContainerGroupNameRunes bounds a Container Group name (#800).
const MaxContainerGroupNameRunes = 64

// NormalizeContainerGroupName turns a group name from elsewhere (an AppData
// Backup config) into one Job validation accepts: control characters become
// spaces, runs of white space collapse to one, and the name is trimmed and
// cut to MaxContainerGroupNameRunes runes. changed reports whether that
// altered anything beyond surrounding white space.
func NormalizeContainerGroupName(name string) (normalized string, changed bool) {
	fields := strings.FieldsFunc(name, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
	out := strings.Join(fields, " ")
	if r := []rune(out); len(r) > MaxContainerGroupNameRunes {
		out = strings.TrimSpace(string(r[:MaxContainerGroupNameRunes]))
	}
	return out, out != strings.TrimSpace(name)
}

// ContainerGroupName returns the trimmed Container Group name in a
// container item's settings, or "" when the item is not grouped (or the
// value is not a string).
func ContainerGroupName(settings map[string]any) string {
	s, _ := settings["group"].(string)
	return strings.TrimSpace(s)
}

// CoordinateOnly reports whether a container item is in a Container Group
// with skip_backup set: Vault stops and starts it with its group but never
// archives it. skip_backup without a group has no effect.
func CoordinateOnly(settings map[string]any) bool {
	skip, _ := settings["skip_backup"].(bool)
	return skip && ContainerGroupName(settings) != ""
}

// ContainerGroup returns the item's Container Group name ("" when none).
func (i JobItem) ContainerGroup() string {
	if i.ItemType != "container" {
		return ""
	}
	s, _ := i.ParsedSettings()
	return ContainerGroupName(s)
}

// IsCoordinateOnly reports whether the item is a container that is only
// stopped and started with its Container Group, never backed up.
func (i JobItem) IsCoordinateOnly() bool {
	if i.ItemType != "container" {
		return false
	}
	s, _ := i.ParsedSettings()
	return CoordinateOnly(s)
}
