package drill

import (
	"slices"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// Engines lists every kind the daemon runs, so it tracks AllKinds rather
// than a list of its own.
func TestEnginesFollowAllKinds(t *testing.T) {
	got := Engines()
	for _, k := range AllKinds(nil, nil) {
		if !slices.Contains(got, k.Engine()) {
			t.Errorf("Engines() = %v, missing %s", got, k.Engine())
		}
	}
	for _, want := range []engine.DatabaseKind{engine.DatabaseSQLite, engine.DatabasePostgres, engine.DatabaseMySQL,
		engine.DatabaseMariaDB, engine.DatabaseMongoDB, engine.DatabaseRedis, engine.DatabaseValkey} {
		if !Drillable(string(want)) {
			t.Errorf("%s is not drillable", want)
		}
	}
	if Drillable("influxdb") {
		t.Error("a kind without a drill is drillable")
	}
}

func TestDrillableItems(t *testing.T) {
	in := []db.DrillItemStatus{
		{ItemName: "pg", DumpKind: "postgres"},
		{ItemName: "influx", DumpKind: "influxdb"},
		{ItemName: "history-only", DumpKind: ""},
	}
	got := DrillableItems(in)
	var names []string
	for _, s := range got {
		names = append(names, s.ItemName)
	}
	if !slices.Equal(names, []string{"pg", "history-only"}) {
		t.Fatalf("DrillableItems = %v", names)
	}
	if DrillableItems(nil) != nil {
		t.Fatal("nil in, non-nil out")
	}
}
