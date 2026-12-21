package drill

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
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

// ErrDrillTargetRecoveryPending is returned when a recovery record for the
// container is already kept: an earlier drill did not finish putting it
// back.
var ErrDrillTargetRecoveryPending = errors.New("an earlier Restore Drill did not finish putting this container back; Vault tries again when it starts")

// targetJournalDirName is the folder, inside the journal directory, that
// holds one recovery record file per Drill Target being drilled.
const targetJournalDirName = "drill-target-recovery"

// containerIDPattern is a full Docker container ID, the record's file name.
var containerIDPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// targetRecord is a recovery record file.
type targetRecord struct {
	ContainerID   string                               `json:"container_id"`
	ContainerName string                               `json:"container_name"`
	Networks      map[string]*network.EndpointSettings `json:"networks"`
	WasRunning    bool                                 `json:"was_running"`
	// DrillRunID is the drill that wrote it, 0 when unknown.
	DrillRunID int64     `json:"drill_run_id,omitempty"`
	WrittenAt  time.Time `json:"written_at"`
}

// SetDrillTargetJournalDir sets the persistent directory for Drill Target
// recovery records: beside the database the daemon restores from (the
// pool's .vault directory in hybrid mode, the flash config directory
// otherwise), never the RAM-backed working directory. A hybrid-mode start
// restores the database from a snapshot that may predate a drill, so the
// record cannot live in the database (#856). Without it, drills into a
// Drill Target are refused.
func (s *Service) SetDrillTargetJournalDir(dir string) { s.journalDir = dir }

func (s *Service) targetJournalPath(containerID string) (string, error) {
	if s.journalDir == "" {
		return "", errors.New("there is nowhere persistent to record how to put the drill target back")
	}
	if !containerIDPattern.MatchString(containerID) {
		return "", fmt.Errorf("container ID %q is not a full Docker container ID", containerID)
	}
	return filepath.Join(s.journalDir, targetJournalDirName, containerID+".json"), nil
}

// writeTargetRecord writes rec to path durably: a temporary file in the same
// directory, synced, renamed over path, and the directory synced, so after
// a crash or power loss the record is either whole or absent.
func writeTargetRecord(path string, rec targetRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encoding the drill target recovery record: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating the drill target recovery directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".record-*")
	if err != nil {
		return fmt.Errorf("writing the drill target recovery record: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		return fmt.Errorf("writing the drill target recovery record: %w", err)
	}
	return syncDir(dir)
}

// syncDir makes a rename or removal in dir durable.
func syncDir(dir string) error {
	d, err := os.Open(dir) // #nosec G304 -- the daemon's own journal directory
	if err == nil {
		err = d.Sync()
		_ = d.Close()
	}
	if err != nil {
		return fmt.Errorf("syncing the drill target recovery directory: %w", err)
	}
	return nil
}

func (s *Service) newTargetRecord(rec engine.DrillTargetRecovery) targetRecord {
	r := targetRecord{ContainerID: rec.ContainerID, ContainerName: rec.ContainerName, Networks: rec.Networks, WasRunning: rec.WasRunning, WrittenAt: s.now().UTC()}
	s.mu.Lock()
	if s.active != nil {
		r.DrillRunID = s.active.run.ID
	}
	s.mu.Unlock()
	return r
}

// BeginDrillTargetRecovery durably records how to put a Drill Target back,
// before a drill changes it (engine.DrillTargetJournal). It refuses a
// second record for the container.
func (s *Service) BeginDrillTargetRecovery(_ context.Context, rec engine.DrillTargetRecovery) error {
	path, err := s.targetJournalPath(rec.ContainerID)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(path); err == nil {
		return ErrDrillTargetRecoveryPending
	}
	return writeTargetRecord(path, s.newTargetRecord(rec))
}

// UpdateDrillTargetRecovery replaces the kept record.
func (s *Service) UpdateDrillTargetRecovery(_ context.Context, rec engine.DrillTargetRecovery) error {
	path, err := s.targetJournalPath(rec.ContainerID)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(path); err != nil {
		return fmt.Errorf("the drill target recovery record is missing: %w", err)
	}
	return writeTargetRecord(path, s.newTargetRecord(rec))
}

// EndDrillTargetRecovery drops the record once the target is back.
func (s *Service) EndDrillTargetRecovery(_ context.Context, containerID string) error {
	path, err := s.targetJournalPath(containerID)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("clearing the drill target recovery record: %w", err)
	}
	return syncDir(filepath.Dir(path))
}

// readTargetRecords reads every record file. A file that cannot be read is
// removed and logged: nothing is done from it.
func (s *Service) readTargetRecords() ([]targetRecord, error) {
	if s.journalDir == "" {
		return nil, nil
	}
	dir := filepath.Join(s.journalDir, targetJournalDirName)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the drill target recovery records: %w", err)
	}
	var out []targetRecord
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !e.Type().IsRegular() || !containerIDPattern.MatchString(id) {
			continue
		}
		path := filepath.Join(dir, e.Name())
		var r targetRecord
		data, err := os.ReadFile(path) // #nosec G304 -- a record file in the daemon's journal directory
		if err == nil {
			err = json.Unmarshal(data, &r)
		}
		if err == nil && r.ContainerID != id {
			err = errors.New("it names another container")
		}
		if err != nil {
			log.Printf("drill: discarding the unreadable drill target recovery record %s: %v", e.Name(), err)
			s.dropTargetRecord(id)
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

func (s *Service) dropTargetRecord(containerID string) {
	if err := s.EndDrillTargetRecovery(context.Background(), containerID); err != nil {
		log.Printf("drill: %v", err)
	}
}

// SetDrillTargetRestorer installs what puts back a Drill Target a crash left
// mid-drill (engine.ContainerHandler.RestoreInterruptedDrillTarget). It
// reports false, changing nothing, when the container is not mid-drill.
// Call it during start-up, before Startup.
func (s *Service) SetDrillTargetRestorer(fn func(ctx context.Context, rec engine.DrillTargetRecovery) (bool, error)) {
	s.restoreTarget = fn
}

// targetRestoreTimeout bounds putting back the targets at start-up.
const targetRestoreTimeout = 5 * time.Minute

// restoreInterruptedTargets acts on the recovery records a previous daemon
// left. Run it before interrupted drills are marked cancelled: a record is
// stale, and dropped untouched, when the drill history shows its drill
// finished. Otherwise the restorer decides from the container itself and
// changes nothing unless it is mid-drill; a lost or older database (a
// hybrid-mode restore) is judged by the container alone. A record is
// cleared after a successful put-back or when found stale, and kept, to try
// at the next start, when Docker fails.
func (s *Service) restoreInterruptedTargets(ctx context.Context) {
	if s.restoreTarget == nil {
		return
	}
	recs, err := s.readTargetRecords()
	if err != nil {
		log.Printf("drill: %v", err)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, targetRestoreTimeout)
	defer cancel()
	for _, r := range recs {
		if r.DrillRunID != 0 {
			run, err := s.db.GetRestoreDrillRun(ctx, r.DrillRunID)
			if err == nil && run.Status != db.DrillStatusRunning {
				log.Printf("drill: discarding the recovery record of drill target %s: its Restore Drill %d finished", r.ContainerName, r.DrillRunID)
				s.dropTargetRecord(r.ContainerID)
				continue
			}
		}
		rec := engine.DrillTargetRecovery{ContainerID: r.ContainerID, ContainerName: r.ContainerName, Networks: r.Networks, WasRunning: r.WasRunning}
		restored, err := s.restoreTarget(ctx, rec)
		switch {
		case err != nil:
			log.Printf("drill: putting back drill target %s, which a Restore Drill was using when Vault stopped (tried again at the next start): %v", r.ContainerName, err)
			continue
		case restored:
			log.Printf("drill: put back drill target %s, which a Restore Drill was using when Vault stopped", r.ContainerName)
		default:
			log.Printf("drill: discarding the stale recovery record of drill target %s: the container is not mid-drill", r.ContainerName)
		}
		s.dropTargetRecord(r.ContainerID)
	}
}
