package replication

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

type effectLog []string

func (l *effectLog) Broadcast(data map[string]any) { *l = append(*l, data["type"].(string)) }

func TestSourcesDelete(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	var log effectLog
	// A failed reload does not undo the delete or stop the other effects.
	s := NewSources(d, &log, func() error {
		left, err := d.ListReplicationSources()
		if err != nil || len(left) != 0 {
			t.Errorf("reloaded with %d sources (err %v), want the delete saved first", len(left), err)
		}
		log = append(log, "reload")
		return errors.New("reload failed")
	}, func() { log = append(log, "flush") })
	seed := func() int64 {
		t.Helper()
		id, err := d.CreateReplicationSource(db.ReplicationSource{Name: "peer", Type: "remote_vault", URL: "http://fixture.invalid", Config: "{}"})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	id := seed()
	jobID, err := d.CreateReplicatedJob(db.Job{Name: "copied", SourceID: id})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(id); err != nil {
		t.Fatal(err)
	}
	if want := []string{"reload", "flush", "config_changed", "anomaly.bulk_resolved"}; !slices.Equal(log, want) {
		t.Errorf("effects = %v, want %v", log, want)
	}
	if _, err := d.GetJob(jobID); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("replicated job read = %v, want it deleted", err)
	}

	if err := NewSources(d, nil, nil, nil).Delete(seed()); err != nil {
		t.Errorf("Delete without effects = %v", err)
	}

	log = nil
	_ = d.Close()
	if err := s.Delete(id); err == nil || len(log) != 0 {
		t.Errorf("failed delete = %v with effects %v, want an error and none", err, log)
	}
}
