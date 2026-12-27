package replication

import (
	"log"

	"github.com/tinkerologie/vault/internal/anomaly"
	"github.com/tinkerologie/vault/internal/db"
)

// Broadcaster sends an event to every open page. *runner.Runner is one.
type Broadcaster interface {
	Broadcast(data map[string]any)
}

// Sources is the one path REST and MCP share for deleting a Replication Source,
// and for the effects that follow any saved change to one.
type Sources struct {
	db          *db.DB
	broadcaster Broadcaster
	reload      func() error
	onChange    func()
}

// NewSources builds the module. b, reload (which reloads the scheduler) and
// onChange (which schedules a configuration flush) may each be nil, in which
// case that effect is skipped.
func NewSources(database *db.DB, b Broadcaster, reload func() error, onChange func()) *Sources {
	return &Sources{db: database, broadcaster: b, reload: reload, onChange: onChange}
}

// Delete removes the Replication Source at id with the Jobs replicated from it,
// and runs the effects. A source that does not exist is not an error.
func (s *Sources) Delete(id int64) error {
	if err := s.db.DeleteReplicatedJobs(id); err != nil {
		log.Printf("Warning: failed to delete replicated jobs for source %d: %v", id, err)
	}
	if err := s.db.DeleteReplicationSource(id); err != nil {
		return err
	}
	s.Changed()
	if s.broadcaster != nil {
		s.broadcaster.Broadcast(anomaly.ScopeDeletedEvent("replication_source_id", id))
	}
	return nil
}

// Changed runs the effects of a saved change, in Job Intake's order: the
// scheduler is reloaded, the configuration flush is scheduled, then open pages
// are told to refresh. A failed reload is logged, as the change is saved.
func (s *Sources) Changed() {
	if s.reload != nil {
		if err := s.reload(); err != nil {
			log.Printf("Warning: scheduler reload failed: %v", err)
		}
	}
	if s.onChange != nil {
		s.onChange()
	}
	if s.broadcaster != nil {
		s.broadcaster.Broadcast(map[string]any{"type": "config_changed", "entity": "replication"})
	}
}
