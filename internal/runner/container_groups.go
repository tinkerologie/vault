package runner

import (
	"github.com/tinkerologie/vault/internal/db"
)

// Container Groups (#800). A Container Group is a per-Job set of container
// items that stop, back up and start together. In one_by_one mode each group
// runs as one unit at its first member's position in the resolved container
// order; in stop_all mode every container is one batch and a group only
// decides which members may restart early from a shared snapshot.

// containerUnit is one stop/start unit of a run: a Container Group, or a
// single ungrouped container (Group ""). Members are in start order.
// Post-backup auto-update (#801) reuses this layout to update a group's
// members together.
type containerUnit struct {
	Group   string
	Members []db.JobItem
}

// groupContainerUnits collapses a start order into units. A group's members
// keep their relative start order and the unit takes the first member's
// position; group names are compared after trimming.
func groupContainerUnits(start []db.JobItem) []containerUnit {
	var units []containerUnit
	byGroup := map[string]int{}
	for _, it := range start {
		g := it.ContainerGroup()
		if g == "" {
			units = append(units, containerUnit{Members: []db.JobItem{it}})
			continue
		}
		if idx, ok := byGroup[g]; ok {
			units[idx].Members = append(units[idx].Members, it)
			continue
		}
		byGroup[g] = len(units)
		units = append(units, containerUnit{Group: g, Members: []db.JobItem{it}})
	}
	return units
}

// layoutContainerUnits fills the container slots of items with the units'
// members, each unit's members back to back starting at the first free
// slot, so nothing else runs while a group is stopped. Other items keep
// their places. Without groups this is applyContainerOrder.
func layoutContainerUnits(items []db.JobItem, units []containerUnit) []db.JobItem {
	out := make([]db.JobItem, 0, len(items))
	slot, emitted, next := 0, 0, 0
	for _, it := range items {
		if it.ItemType != "container" {
			out = append(out, it)
			continue
		}
		if emitted <= slot && next < len(units) {
			out = append(out, units[next].Members...)
			emitted += len(units[next].Members)
			next++
		}
		slot++
	}
	return out
}
