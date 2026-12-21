package drill

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// A container item's Drill Target (#856) reaches the driller with the
// container ID recorded when it was designated and every backed-up
// container's name; the item records the designated container.
func TestDockerDrillReplaysIntoTheItemsDrillTarget(t *testing.T) {
	d := &fakeDriller{res: engine.DumpDrillResult{Status: engine.DumpDrillPassed, DesignatedContainer: "pg-drill", ImageRef: "postgres:16", ProbeDetail: "ok"}}
	f := dockerFixture(t, d, "postgres", []byte("CREATE DATABASE app;\n"))
	ctx := context.Background()
	if _, err := f.db.AddDrillTarget(ctx, db.DrillTarget{ContainerName: "pg-drill", ContainerID: "abc", DBKind: "postgres", ConfirmedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`INSERT INTO job_items (job_id, item_type, item_name, item_id, settings) VALUES (?, 'container', 'nextcloud-db', 'nextcloud-db', '{"database_dump":true,"drill_target":"pg-drill"}')`, f.jobID); err != nil {
		t.Fatal(err)
	}
	run := f.drill(f.restorePoint(item{"nextcloud-db", "container", "postgres", 1 << 20}))
	if run.Status != db.DrillStatusPassed || len(run.Items) != 1 || run.Items[0].DesignatedContainer != "pg-drill" {
		t.Fatalf("run = %+v", run)
	}
	got := d.reqs[0].Target
	if got.Name != "pg-drill" || got.ID != "abc" || !slices.Contains(got.JobContainers, "nextcloud-db") {
		t.Fatalf("target = %+v", got)
	}
}

// A target no longer designated, or designated for another database, is
// never handed to Docker.
func TestDockerDrillRefusesAnUndesignatedOrMismatchedTarget(t *testing.T) {
	for _, tc := range []struct {
		name, kind, want string
	}{
		{"no longer designated", "", "no longer a drill target"},
		{"another database", "mongodb", "designated for mongodb dumps"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &fakeDriller{res: engine.DumpDrillResult{Status: engine.DumpDrillPassed}}
			f := dockerFixture(t, d, "postgres", []byte("CREATE DATABASE app;\n"))
			if tc.kind != "" {
				if _, err := f.db.AddDrillTarget(context.Background(), db.DrillTarget{ContainerName: "pg-drill", ContainerID: "abc", DBKind: tc.kind, ConfirmedAt: time.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.db.Exec(`INSERT INTO job_items (job_id, item_type, item_name, item_id, settings) VALUES (?, 'container', 'nextcloud-db', 'nextcloud-db', '{"drill_target":"pg-drill"}')`, f.jobID); err != nil {
				t.Fatal(err)
			}
			run := f.drill(f.restorePoint(item{"nextcloud-db", "container", "postgres", 1 << 20}))
			if len(run.Items) != 1 || run.Items[0].Status != db.DrillItemSkipped || !strings.Contains(run.Items[0].ErrorSummary, tc.want) ||
				run.Items[0].DesignatedContainer != "pg-drill" {
				t.Fatalf("items = %+v", run.Items)
			}
			if len(d.reqs) != 0 {
				t.Fatalf("the driller was called: %+v", d.reqs)
			}
		})
	}
}
