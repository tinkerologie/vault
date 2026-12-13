package runner

import (
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

func unitNames(units []containerUnit) string {
	var parts []string
	for _, u := range units {
		var names []string
		for _, m := range u.Members {
			names = append(names, m.ItemName)
		}
		parts = append(parts, u.Group+":"+strings.Join(names, "+"))
	}
	return strings.Join(parts, " ")
}

// A Container Group runs as one unit at its first member's position in the
// start order; its members keep their relative start order. Ungrouped
// containers are units of one.
func TestGroupContainerUnits(t *testing.T) {
	start := []db.JobItem{
		ctr("db", 0, `{"group":"media"}`), ctr("vpn", 1, ""), ctr("qbit", 2, `{"group":"dl"}`),
		ctr("plex", 3, `{"group":" media "}`), ctr("sab", 4, `{"group":"dl","skip_backup":true}`), ctr("solo", 5, ""),
	}
	got := unitNames(groupContainerUnits(start))
	want := "media:db+plex :vpn dl:qbit+sab :solo"
	if got != want {
		t.Fatalf("units = %q, want %q", got, want)
	}
}

// In one_by_one the run's item list puts each unit's members next to each
// other in the container slots, so no folder or VM item runs while a group
// is stopped; other items keep their places.
func TestLayoutContainerUnits(t *testing.T) {
	folder := db.JobItem{ItemType: "folder", ItemName: "docs"}
	vm := db.JobItem{ItemType: "vm", ItemName: "win"}
	start := []db.JobItem{ctr("db", 0, `{"group":"g"}`), ctr("web", 1, ""), ctr("app", 2, `{"group":"g"}`)}
	items := []db.JobItem{start[1], folder, start[0], vm, start[2]}
	got := names(layoutContainerUnits(items, groupContainerUnits(start)))
	if got != "db,app,docs,win,web" {
		t.Fatalf("layout = %s, want db,app,docs,win,web", got)
	}
	// Without groups it is exactly the #798 container order.
	plain := []db.JobItem{ctr("b", 0, ""), ctr("a", 1, "")}
	if got := names(layoutContainerUnits([]db.JobItem{plain[1], folder, plain[0]}, groupContainerUnits(plain))); got != "b,docs,a" {
		t.Fatalf("plain layout = %s", got)
	}
}
