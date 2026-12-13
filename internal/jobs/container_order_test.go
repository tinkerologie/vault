package jobs

import (
	"errors"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

func boolPtr(b bool) *bool { return &b }

func intPtr(n int) *int { return &n }

func TestCreateDefaultsContainerOrderToUnraidWithDelays(t *testing.T) {
	i, _, _ := newIntake(t)
	job, _, err := i.Create(validJob(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if job.ContainerOrder != db.ContainerOrderUnraid {
		t.Errorf("container_order = %q, want unraid", job.ContainerOrder)
	}
	if !job.AutostartDelaysEnabled() {
		t.Error("respect_autostart_delays should default to true for unraid order")
	}
}

func TestCreateCustomOrderDefaultsDelaysOff(t *testing.T) {
	i, _, _ := newIntake(t)
	j := validJob()
	j.ContainerOrder = db.ContainerOrderCustom
	job, _, err := i.Create(j, nil)
	if err != nil {
		t.Fatal(err)
	}
	if job.ContainerOrder != db.ContainerOrderCustom || job.AutostartDelaysEnabled() {
		t.Errorf("got order=%q delays=%v, want custom/false", job.ContainerOrder, job.AutostartDelaysEnabled())
	}
}

func TestCreateKeepsExplicitDelayChoice(t *testing.T) {
	i, _, _ := newIntake(t)
	j := validJob()
	j.RespectAutostartDelays = boolPtr(false)
	job, _, err := i.Create(j, nil)
	if err != nil {
		t.Fatal(err)
	}
	if job.ContainerOrder != db.ContainerOrderUnraid || job.AutostartDelaysEnabled() {
		t.Errorf("explicit false must survive: order=%q delays=%v", job.ContainerOrder, job.AutostartDelaysEnabled())
	}
}

// An older client (or MCP caller) that omits the new fields on update must not
// flip an existing Job's behaviour.
func TestUpdateOmittingFieldsPreservesThem(t *testing.T) {
	i, d, _ := newIntake(t)
	j := validJob()
	j.DefaultStopTimeoutSeconds = intPtr(30)
	created, _, err := i.Create(j, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The update omits all three #798 fields.
	upd := validJob()
	if _, _, err := i.Update(created.ID, upd, nil); err != nil {
		t.Fatal(err)
	}
	got, _ := d.GetJob(created.ID)
	if got.ContainerOrder != db.ContainerOrderUnraid || !got.AutostartDelaysEnabled() || got.DefaultStopTimeout() != 30 {
		t.Errorf("update without fields changed them: order=%q delays=%v timeout=%d", got.ContainerOrder, got.AutostartDelaysEnabled(), got.DefaultStopTimeout())
	}

	upd.ContainerOrder = db.ContainerOrderCustom
	upd.RespectAutostartDelays = boolPtr(false)
	if _, _, err := i.Update(created.ID, upd, nil); err != nil {
		t.Fatal(err)
	}
	got, _ = d.GetJob(created.ID)
	if got.ContainerOrder != db.ContainerOrderCustom || got.AutostartDelaysEnabled() {
		t.Errorf("explicit update ignored: order=%q delays=%v", got.ContainerOrder, got.AutostartDelaysEnabled())
	}
}

func TestContainerOrderValidation(t *testing.T) {
	cases := []struct {
		name  string
		edit  func(*db.Job)
		items []db.JobItem
		field string
	}{
		{"bad order", func(j *db.Job) { j.ContainerOrder = "random" }, nil, "container_order"},
		{"negative default timeout", func(j *db.Job) { j.DefaultStopTimeoutSeconds = intPtr(-1) }, nil, "default_stop_timeout_seconds"},
		{"default timeout too high", func(j *db.Job) { j.DefaultStopTimeoutSeconds = intPtr(601) }, nil, "default_stop_timeout_seconds"},
		{"item timeout too high", nil, []db.JobItem{{ItemType: "container", ItemName: "c", Settings: `{"stop_timeout_seconds":601}`}}, "stop_timeout_seconds"},
		{"item timeout negative", nil, []db.JobItem{{ItemType: "container", ItemName: "c", Settings: `{"stop_timeout_seconds":-3}`}}, "stop_timeout_seconds"},
		{"item timeout fractional", nil, []db.JobItem{{ItemType: "container", ItemName: "c", Settings: `{"stop_timeout_seconds":1.5}`}}, "stop_timeout_seconds"},
		{"item timeout string", nil, []db.JobItem{{ItemType: "container", ItemName: "c", Settings: `{"stop_timeout_seconds":"10"}`}}, "stop_timeout_seconds"},
		{"no_stop not bool", nil, []db.JobItem{{ItemType: "container", ItemName: "c", Settings: `{"no_stop":"yes"}`}}, "no_stop"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			i, _, _ := newIntake(t)
			j := validJob()
			if tc.edit != nil {
				tc.edit(&j)
			}
			_, _, err := i.Create(j, tc.items)
			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("want ValidationError, got %v", err)
			}
			if ve.Field != tc.field {
				t.Errorf("field = %q, want %q (%v)", ve.Field, tc.field, err)
			}
		})
	}
}

func TestContainerOrderValidationAccepts(t *testing.T) {
	i, _, _ := newIntake(t)
	j := validJob()
	j.DefaultStopTimeoutSeconds = intPtr(600)
	items := []db.JobItem{
		{ItemType: "container", ItemName: "a", Settings: `{"stop_timeout_seconds":1,"no_stop":false}`},
		{ItemType: "container", ItemName: "b", Settings: `{"stop_timeout_seconds":0}`},
		{ItemType: "container", ItemName: "c", Settings: ``},
		{ItemType: "container", ItemName: "d", Settings: `{"stop_timeout_seconds":null}`},
	}
	if _, _, err := i.Create(j, items); err != nil {
		t.Fatalf("valid values rejected: %v", err)
	}
}
