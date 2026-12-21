package drill

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/moby/moby/api/types/network"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// ErrDrillTargetInUse is returned when a Drill Target cannot be removed
// because a Restore Drill holds it (#856).
var ErrDrillTargetInUse = errors.New("a Restore Drill is using this drill target; remove it once the drill finishes")

// HoldDrillTarget holds a Drill Target for a drill, right before the drill
// looks at the container: it rechecks the target is still designated, for
// the same container and database family, and returns the containers the
// Jobs back up now. While any hold is kept, WithDrillTargetFree refuses, so
// the target cannot be removed (and then claimed by a Job, whose validation
// refuses a designated target) mid-drill. release is safe to call twice.
func (s *Service) HoldDrillTarget(ctx context.Context, name, id string, kind engine.DatabaseKind) ([]string, func(), error) {
	s.targetsMu.Lock()
	defer s.targetsMu.Unlock()
	t, err := s.db.GetDrillTargetByName(ctx, name)
	switch {
	case errors.Is(err, db.ErrNotFound):
		return nil, nil, fmt.Errorf("%s is no longer a drill target", name)
	case err != nil:
		return nil, nil, fmt.Errorf("reading the drill target: %w", err)
	case t.ContainerID != id:
		return nil, nil, fmt.Errorf("%s was designated again for a new container since the drill started", name)
	case !engine.SameDrillFamily(engine.DatabaseKind(t.DBKind), kind):
		return nil, nil, fmt.Errorf("%s is designated for %s dumps, not %s", name, t.DBKind, kind)
	}
	items, err := s.db.ListJobItems(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("reading the Job items: %w", err)
	}
	var jobs []string
	for _, it := range items {
		if it.ItemType == "container" {
			jobs = append(jobs, it.ItemName)
		}
	}
	if s.heldTargets == nil {
		s.heldTargets = map[string]int{}
	}
	s.heldTargets[name]++
	released := false
	return jobs, func() {
		s.targetsMu.Lock()
		defer s.targetsMu.Unlock()
		if released {
			return
		}
		released = true
		if s.heldTargets[name]--; s.heldTargets[name] <= 0 {
			delete(s.heldTargets, name)
		}
	}, nil
}

// WithDrillTargetFree runs fn, such as removing the Drill Target name, only
// while no Restore Drill holds it, and keeps drills from taking it until fn
// returns. It returns ErrDrillTargetInUse when a drill holds it.
func (s *Service) WithDrillTargetFree(name string, fn func() error) error {
	s.targetsMu.Lock()
	defer s.targetsMu.Unlock()
	if s.heldTargets[name] > 0 {
		return ErrDrillTargetInUse
	}
	return fn()
}

// recoveryRecord encodes rec for the database.
func recoveryRecord(rec engine.DrillTargetRecovery) (db.DrillTargetRecoveryRecord, error) {
	nets, err := json.Marshal(rec.Networks)
	if err != nil {
		return db.DrillTargetRecoveryRecord{}, fmt.Errorf("encoding the drill target's networks: %w", err)
	}
	return db.DrillTargetRecoveryRecord{ContainerID: rec.ContainerID, ContainerName: rec.ContainerName, Networks: string(nets), WasRunning: rec.WasRunning}, nil
}

// BeginDrillTargetRecovery keeps how to put a Drill Target back before a
// drill changes it (engine.DrillTargetJournal).
func (s *Service) BeginDrillTargetRecovery(ctx context.Context, rec engine.DrillTargetRecovery) error {
	r, err := recoveryRecord(rec)
	if err != nil {
		return err
	}
	return s.db.BeginDrillTargetRecovery(ctx, r)
}

// UpdateDrillTargetRecovery replaces the kept record.
func (s *Service) UpdateDrillTargetRecovery(ctx context.Context, rec engine.DrillTargetRecovery) error {
	r, err := recoveryRecord(rec)
	if err != nil {
		return err
	}
	return s.db.UpdateDrillTargetRecovery(ctx, r)
}

// EndDrillTargetRecovery drops the record once the target is back.
func (s *Service) EndDrillTargetRecovery(ctx context.Context, containerID string) error {
	return s.db.EndDrillTargetRecovery(ctx, containerID)
}

// SetDrillTargetRestorer installs what puts back a Drill Target a crash left
// mid-drill (engine.ContainerHandler.RestoreInterruptedDrillTarget). Call it
// during start-up, before Startup.
func (s *Service) SetDrillTargetRestorer(fn func(ctx context.Context, rec engine.DrillTargetRecovery) error) {
	s.restoreTarget = fn
}

// targetRestoreTimeout bounds putting back the targets at start-up.
const targetRestoreTimeout = 5 * time.Minute

// restoreInterruptedTargets puts back every Drill Target a previous daemon
// left mid-drill, and drops each record it finished. A record it cannot read
// or finish is kept, logged, and tried again at the next start; a drill into
// that container is refused until then.
func (s *Service) restoreInterruptedTargets(ctx context.Context) {
	if s.restoreTarget == nil {
		return
	}
	recs, err := s.db.ListDrillTargetRecoveries(ctx)
	if err != nil {
		log.Printf("drill: reading drill target recovery records: %v", err)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, targetRestoreTimeout)
	defer cancel()
	for _, r := range recs {
		rec := engine.DrillTargetRecovery{ContainerID: r.ContainerID, ContainerName: r.ContainerName, WasRunning: r.WasRunning}
		if err := json.Unmarshal([]byte(r.Networks), &rec.Networks); err != nil {
			log.Printf("drill: the recovery record of drill target %s cannot be read; check its networks and state by hand: %v", r.ContainerName, err)
			continue
		}
		if rec.Networks == nil {
			rec.Networks = map[string]*network.EndpointSettings{}
		}
		if err := s.restoreTarget(ctx, rec); err != nil {
			log.Printf("drill: putting back drill target %s, which a Restore Drill was using when Vault stopped: %v", r.ContainerName, err)
			continue
		}
		if err := s.db.EndDrillTargetRecovery(ctx, r.ContainerID); err != nil {
			log.Printf("drill: clearing the recovery record of drill target %s: %v", r.ContainerName, err)
			continue
		}
		log.Printf("drill: put back drill target %s, which a Restore Drill was using when Vault stopped", r.ContainerName)
	}
}
