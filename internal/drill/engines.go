package drill

import (
	"slices"

	"github.com/tinkerologie/vault/internal/db"
)

// AllKinds are every drill kind the daemon runs: the host kinds
// (DefaultKinds) and the Docker kinds (ContainerKinds). open and settings
// are only used when a Docker drill runs, so Engines may pass nil.
func AllKinds(open DrillerFactory, settings SettingsReader) []Kind {
	return append(DefaultKinds(), ContainerKinds(open, settings)...)
}

// Engines returns the Database Dump kinds a Restore Drill can test, from
// AllKinds, in drill order.
func Engines() []string {
	kinds := AllKinds(nil, nil)
	out := make([]string, 0, len(kinds))
	for _, k := range kinds {
		if e := k.Engine(); !slices.Contains(out, e) {
			out = append(out, e)
		}
	}
	return out
}

// Drillable reports whether a Database Dump of kind has a drill kind.
func Drillable(kind string) bool { return slices.Contains(Engines(), kind) }

// DrillableItems keeps the DB-backed items a drill can prove: those whose
// latest Database Dump kind has a drill kind, and items with drill history
// but no recorded dump. A dump kind without a drill is left out, so it never
// holds the Setup Readiness Checklist's drill step open (#795).
func DrillableItems(items []db.DrillItemStatus) []db.DrillItemStatus {
	if items == nil {
		return nil
	}
	engines := Engines()
	out := make([]db.DrillItemStatus, 0, len(items))
	for _, it := range items {
		if it.DumpKind == "" || slices.Contains(engines, it.DumpKind) {
			out = append(out, it)
		}
	}
	return out
}
