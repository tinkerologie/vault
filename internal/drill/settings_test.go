package drill

import (
	"context"
	"errors"
	"runtime"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// Restore Drills can be turned off (#855): Enabled reads
// restore_drills_enabled, on unless it says false.
func TestEnabled(t *testing.T) {
	for v, want := range map[string]bool{"": true, "true": true, "1": true, "false": false, "0": false, "nonsense": true} {
		s := mapSettings{}
		if v != "" {
			s[SettingEnabled] = v
		}
		if got := Enabled(s); got != want {
			t.Errorf("%q: Enabled = %v, want %v", v, got, want)
		}
	}
	if !Enabled(nil) {
		t.Error("nil settings: drills off")
	}
}

// With drills off nothing runs, manual or scheduled, and nothing is recorded.
func TestDisabledDrillsRefuseToStart(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	rp := f.restorePoint(item{"plex", "container", "sqlite", 1})
	if err := f.db.SetSetting(SettingEnabled, "false"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Start(ctx, Request{JobID: f.jobID, RestorePoint: rp}); !errors.Is(err, ErrDisabled) {
		t.Errorf("Start = %v", err)
	}
	if _, err := f.svc.Run(ctx, Request{JobID: f.jobID, RestorePoint: rp, Trigger: db.DrillTriggerScheduled}); !errors.Is(err, ErrDisabled) {
		t.Errorf("Run = %v", err)
	}
	if runs, _ := f.db.ListRestoreDrillRunsForJob(ctx, f.jobID, 0); len(runs) != 0 {
		t.Errorf("recorded %d drills", len(runs))
	}
	if err := f.db.SetSetting(SettingEnabled, "true"); err != nil {
		t.Fatal(err)
	}
	if run := f.drill(rp); run.ID == 0 {
		t.Error("turning drills back on did not resume them")
	}
}

// A scheduled drill queued behind another re-checks the switch once it holds
// the slot, so turning drills off while it waits stops it (#855).
func TestQueuedDrillRechecksTheSwitch(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	rp := f.restorePoint(item{"plex", "container", "sqlite", 1})
	f.svc.sem <- struct{}{} // another drill holds the slot
	errc := make(chan error, 1)
	go func() {
		_, err := f.svc.Run(ctx, Request{JobID: f.jobID, RestorePoint: rp, Trigger: db.DrillTriggerScheduled})
		errc <- err
	}()
	// Wait until Run is past prepare and queued on the slot.
	for f.svc.queued.Load() == 0 {
		runtime.Gosched()
	}
	if err := f.db.SetSetting(SettingEnabled, "false"); err != nil {
		t.Fatal(err)
	}
	<-f.svc.sem
	if err := <-errc; !errors.Is(err, ErrDisabled) {
		t.Errorf("Run = %v, want ErrDisabled", err)
	}
	if runs, _ := f.db.ListRestoreDrillRunsForJob(ctx, f.jobID, 0); len(runs) != 0 {
		t.Errorf("recorded %d drills", len(runs))
	}
	select {
	case f.svc.sem <- struct{}{}:
		<-f.svc.sem
	default:
		t.Error("the refused drill kept the slot")
	}
}

// A container item's custom drill image (#855) comes from its Job item
// setting and reaches the driller; the item records that it was used.
func TestDockerDrillUsesTheItemsCustomImage(t *testing.T) {
	d := &fakeDriller{res: engine.DumpDrillResult{Status: engine.DumpDrillPassed, ImageRef: "postgres:17 (image 222222222222)", CustomImage: true, ProbeDetail: "ok"}}
	f := dockerFixture(t, d, "postgres", []byte("CREATE DATABASE app;\n"))
	if _, err := f.db.Exec(`INSERT INTO job_items (job_id, item_type, item_name, item_id, settings) VALUES (?, 'container', 'nextcloud-db', 'nextcloud-db', '{"database_dump":true,"drill_image":"postgres:17"}')`, f.jobID); err != nil {
		t.Fatal(err)
	}
	run := f.drill(f.restorePoint(item{"nextcloud-db", "container", "postgres", 1 << 20}))
	if run.Status != db.DrillStatusPassed || len(run.Items) != 1 || !run.Items[0].CustomImage {
		t.Fatalf("run = %+v", run)
	}
	if got := d.reqs[0].CustomImage; got != "postgres:17" {
		t.Fatalf("custom image = %q", got)
	}
}

// An item without the setting, a folder item, or a setting of the wrong
// shape drills the recorded image.
func TestCustomDrillImageOnlyFromAValidContainerSetting(t *testing.T) {
	d := &fakeDriller{res: engine.DumpDrillResult{Status: engine.DumpDrillPassed, ProbeDetail: "ok"}}
	f := dockerFixture(t, d, "postgres", []byte("CREATE DATABASE app;\n"))
	for _, q := range []string{
		`INSERT INTO job_items (job_id, item_type, item_name, item_id, settings) VALUES (?, 'container', 'a', 'a', '{"drill_image":"bad image"}')`,
		`INSERT INTO job_items (job_id, item_type, item_name, item_id, settings) VALUES (?, 'folder', 'b', 'b', '{"drill_image":"postgres:17"}')`,
		`INSERT INTO job_items (job_id, item_type, item_name, item_id, settings) VALUES (?, 'container', 'c', 'c', '{"drill_image":5}')`,
	} {
		if _, err := f.db.Exec(q, f.jobID); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := f.svc.drillImages(context.Background(), f.jobID)
	if len(got) != 0 {
		t.Fatalf("images = %v", got)
	}
}
