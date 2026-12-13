package db

import (
	"encoding/json"
	"math"
)

// KeepRunning reports a container item's Keep running setting (no_stop):
// the container is backed up without being stopped. Anything but true is
// false.
func KeepRunning(settings map[string]any) bool {
	keep, _ := settings["no_stop"].(bool)
	return keep
}

// ItemStopTimeoutSeconds returns a container item's graceful stop timeout
// (stop_timeout_seconds) in whole seconds, or 0 when it is unset, negative
// or not a whole number. Settings decoded from JSON hold float64 or
// json.Number; settings built in Go hold int or int64.
func ItemStopTimeoutSeconds(settings map[string]any) int {
	var n int64
	switch v := settings["stop_timeout_seconds"].(type) {
	case int:
		n = int64(v)
	case int64:
		n = v
	case float64:
		if v != math.Trunc(v) || v < 0 || v > math.MaxInt32 {
			return 0
		}
		n = int64(v)
	case json.Number:
		i, err := v.Int64()
		if err != nil {
			return 0
		}
		n = i
	}
	if n < 0 || n > math.MaxInt32 {
		return 0
	}
	return int(n)
}

// NoStop reports the item's Keep running setting.
func (i JobItem) NoStop() bool {
	s, _ := i.ParsedSettings()
	return KeepRunning(s)
}

// StopTimeoutSeconds returns the item's own graceful stop timeout in
// seconds, 0 when it has none.
func (i JobItem) StopTimeoutSeconds() int {
	s, _ := i.ParsedSettings()
	return ItemStopTimeoutSeconds(s)
}
