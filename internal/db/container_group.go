package db

import "strings"

// MaxContainerGroupNameRunes bounds a Container Group name (#800).
const MaxContainerGroupNameRunes = 64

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
