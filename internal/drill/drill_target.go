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
//
// It also refuses, with ErrDrillTargetRecoveryPending, while a recovery
// record for containerID is kept: start-up would still put the container
// back from it, even once it is no longer a target.
func (s *Service) WithDrillTargetFree(name, containerID string, fn func() error) error {
	s.targetsMu.Lock()
	defer s.targetsMu.Unlock()
	if s.heldTargets[name] > 0 {
		return ErrDrillTargetInUse
	}
	if s.recordPending(containerID) {
		return ErrDrillTargetRecoveryPending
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
// recovery records: the flash config directory beside vault.db in every
// mode, never the RAM-backed working directory. A hybrid-mode start
// restores the database from a snapshot that may predate a drill, so the
// record cannot live in the database (#856). Without it, drills into a
// Drill Target are refused.
//
// earlier names directories records may have been written to before (an
// earlier Vault kept them beside the pool snapshot): start-up still acts on
// them, and a pending one there still blocks a drill and a removal.
func (s *Service) SetDrillTargetJournalDir(dir string, earlier ...string) {
	s.journalDir = dir
	s.journalEarlier = nil
	for _, d := range earlier {
		if d != "" && filepath.Clean(d) != filepath.Clean(dir) {
			s.journalEarlier = append(s.journalEarlier, d)
		}
	}
}

// journalDirs are the record directories to look in, current first.
func (s *Service) journalDirs() []string {
	if s.journalDir == "" {
		return nil
	}
	return append([]string{s.journalDir}, s.journalEarlier...)
}

func (s *Service) targetJournalPath(containerID string) (string, error) {
	if s.journalDir == "" {
		return "", errors.New("there is nowhere persistent to record how to put the drill target back")
	}
	if !containerIDPattern.MatchString(containerID) {
		return "", fmt.Errorf("container ID %q is not a full Docker container ID", containerID)
	}
	return filepath.Join(s.journalDir, targetJournalDirName, containerID+".json"), nil
}

// recordPaths are where a record for containerID may be, in every journal
// directory.
func (s *Service) recordPaths(containerID string) []string {
	if !containerIDPattern.MatchString(containerID) {
		return nil
	}
	var out []string
	for _, d := range s.journalDirs() {
		out = append(out, filepath.Join(d, targetJournalDirName, containerID+".json"))
	}
	return out
}

// recordPending reports whether a record for containerID is kept anywhere.
func (s *Service) recordPending(containerID string) bool {
	for _, p := range s.recordPaths(containerID) {
		if _, err := os.Lstat(p); err == nil {
			return true
		}
	}
	return false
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
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		if err := os.Mkdir(dir, 0o700); err != nil {
			return fmt.Errorf("creating the drill target recovery directory: %w", err)
		}
		// The new folder's entry must survive a power loss too.
		if err := syncDir(filepath.Dir(dir)); err != nil {
			return err
		}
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

// readRecordFile reads a record file (a seam for tests).
var readRecordFile = func(path string) ([]byte, error) {
	return os.ReadFile(path) // #nosec G304 -- a record file in the daemon's journal directory
}

// syncDir makes a rename or removal in dir durable (a seam for tests).
var syncDir = syncDirEntries

func syncDirEntries(dir string) error {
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
	if s.recordPending(rec.ContainerID) {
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
	if _, err := s.targetJournalPath(containerID); err != nil {
		return err
	}
	for _, path := range s.recordPaths(containerID) {
		if err := os.Remove(path); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return fmt.Errorf("clearing the drill target recovery record: %w", err)
		}
		if err := syncDir(filepath.Dir(path)); err != nil {
			return err
		}
	}
	return nil
}

// readTargetRecords reads every record file, in every journal directory
// (one per container, the current directory's first). A file that cannot be
// read is logged and kept for the next start; one that cannot be parsed, or
// names another container, is renamed to .bad (that file only), so a copy in
// another directory is still used.
func (s *Service) readTargetRecords() []targetRecord {
	var out []targetRecord
	seen := map[string]bool{}
	for _, jd := range s.journalDirs() {
		dir := filepath.Join(jd, targetJournalDirName)
		entries, err := os.ReadDir(dir)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				log.Printf("drill: reading the drill target recovery records in %s: %v", dir, err)
			}
			continue
		}
		for _, e := range entries {
			id, ok := strings.CutSuffix(e.Name(), ".json")
			if !ok || !e.Type().IsRegular() || !containerIDPattern.MatchString(id) || seen[id] {
				continue
			}
			var r targetRecord
			file := filepath.Join(dir, e.Name())
			data, err := readRecordFile(file)
			if err != nil {
				// Perhaps passing: kept for the next start.
				log.Printf("drill: reading the drill target recovery record %s (kept for the next start): %v", file, err)
				continue
			}
			err = json.Unmarshal(data, &r)
			if err == nil && r.ContainerID != id {
				err = errors.New("it names another container")
			}
			if err != nil {
				// Nothing can be done from it; it is set aside, not deleted,
				// and a copy elsewhere is still used.
				log.Printf("drill: setting aside the malformed drill target recovery record %s as .bad: %v", file, err)
				if rerr := os.Rename(file, file+".bad"); rerr != nil {
					log.Printf("drill: %v", rerr)
				}
				continue
			}
			seen[id] = true
			out = append(out, r)
		}
	}
	return out
}

func (s *Service) dropTargetRecord(containerID string) {
	if err := s.EndDrillTargetRecovery(context.Background(), containerID); err != nil {
		log.Printf("drill: %v", err)
	}
}

// SetDrillTargetRestorer installs what puts back a Drill Target a crash left
// mid-drill (engine.ContainerHandler.RestoreInterruptedDrillTarget). Call it
// during start-up, before Startup.
func (s *Service) SetDrillTargetRestorer(fn func(ctx context.Context, rec engine.DrillTargetRecovery) error) {
	s.restoreTarget = fn
}

// targetRestoreTimeout bounds putting back the targets at start-up.
const targetRestoreTimeout = 5 * time.Minute

// restoreInterruptedTargets puts back every Drill Target with a recovery
// record, and clears each record only once its target is back. How the
// drill ended says nothing about the target (a failed cleanup ends it
// failed, a start without Docker marks it cancelled), so the record alone
// decides; the restorer works from the container's own state. A record it
// cannot finish is kept, and tried again at the next start.
func (s *Service) restoreInterruptedTargets(ctx context.Context) {
	if s.restoreTarget == nil {
		return
	}
	recs := s.readTargetRecords()
	ctx, cancel := context.WithTimeout(ctx, targetRestoreTimeout)
	defer cancel()
	for _, r := range recs {
		rec := engine.DrillTargetRecovery{ContainerID: r.ContainerID, ContainerName: r.ContainerName, Networks: r.Networks, WasRunning: r.WasRunning}
		if err := s.restoreTarget(ctx, rec); err != nil {
			log.Printf("drill: putting back drill target %s, which a Restore Drill left changed (tried again at the next start): %v", r.ContainerName, err)
			continue
		}
		log.Printf("drill: drill target %s is back as it was before its Restore Drill", r.ContainerName)
		s.dropTargetRecord(r.ContainerID)
	}
}
