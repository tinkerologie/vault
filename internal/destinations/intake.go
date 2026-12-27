// Package destinations implements Destination Intake, the policy REST and MCP
// share for changing a Destination (ADR 0021). Each change is validated, saved
// and then followed by its effects. Migration, recovery sessions and database
// restores write Destinations through separate paths.
package destinations

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/safepath"
	"github.com/tinkerologie/vault/internal/storage"
)

// ScheduleReloader reloads the scheduler, which never reloads on its own.
type ScheduleReloader = func() error

// ConfigChangeHook schedules a configuration flush after a change.
type ConfigChangeHook = func()

// Runner is the slice of *runner.Runner that Destination Intake needs.
type Runner interface {
	Broadcast(data map[string]any)
	// CleanupStorageDestinationHeld deletes the Destination's backup files for
	// a caller that holds its exclusive claim.
	CleanupStorageDestinationHeld(dest db.StorageDestination) error
}

// Intake is the Destination Intake module. Construct one per process with New
// and share it between every adapter, so that all of them apply one policy.
type Intake struct {
	db       *db.DB
	runner   Runner
	reload   ScheduleReloader
	onChange ConfigChangeHook

	// mu makes a change's checks and its write one step, so two simultaneous
	// changes cannot both find a location free. It is never held while backup
	// files are deleted or effects run.
	mu sync.Mutex
	// emptying holds, by ID, each Destination whose backup files are being
	// deleted. Guarded by mu.
	emptying map[int64]db.StorageDestination
}

// New builds the Destination Intake module. r, reload and onChange may each be
// nil, in which case that effect is skipped. Without r, backup files cannot be
// deleted.
func New(database *db.DB, r Runner, reload ScheduleReloader, onChange ConfigChangeHook) *Intake {
	return &Intake{db: database, runner: r, reload: reload, onChange: onChange, emptying: map[int64]db.StorageDestination{}}
}

// Change is a partial edit of a Destination: a nil field keeps the saved value.
type Change struct {
	Name *string
	// Type and DedupEnabled are fixed at creation. A caller may send the saved
	// value back; any other value is refused.
	Type         *string
	DedupEnabled *bool
	// Config may hold the redaction marker where a read masked a secret. The
	// saved secret is kept, unless the edit sends it to another server.
	Config                 *string
	BackupDatabaseEnabled  *bool
	StageBesideDestination *bool
	HealthCheckOnDemand    *bool
	CountsAsOffsite        *OffsiteOverride
}

// OffsiteOverride is a new counts_as_offsite setting. A nil Value clears the
// override, so the backend default applies again.
type OffsiteOverride struct {
	Value *bool
}

// Create validates and saves a new Destination, runs the effects and returns
// it as saved.
func (i *Intake) Create(dest db.StorageDestination) (db.StorageDestination, error) {
	dest.Name = strings.TrimSpace(dest.Name)
	dest.Type = strings.TrimSpace(dest.Type)
	if dest.Name == "" {
		return db.StorageDestination{}, invalid("name", "name is required")
	}
	if dest.Type == "" {
		return db.StorageDestination{}, invalid("type", "type is required")
	}
	if err := checkStaging(dest); err != nil {
		return db.StorageDestination{}, err
	}
	// Building the adapter catches an unknown type, a malformed config and an
	// unsafe local root (#514) before the Destination is saved.
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		return db.StorageDestination{}, invalidCause("config", err)
	}
	storage.CloseAdapter(adapter)
	var id int64
	err = i.locked(func() error {
		if err := i.checkLocation(dest); err != nil {
			return err
		}
		id, err = i.db.CreateStorageDestination(dest)
		return err
	})
	if err != nil {
		return db.StorageDestination{}, err
	}
	i.applyEffects()
	return i.db.GetStorageDestination(id)
}

// CheckEditable returns the error Update gives for a Destination that takes no
// change at all: ErrNotFound or ErrReadOnlyLegacy.
func (i *Intake) CheckEditable(id int64) error {
	_, err := i.editable(id)
	return err
}

// Update applies change to the Destination at id, runs the effects and returns
// it as saved.
func (i *Intake) Update(id int64, change Change) (db.StorageDestination, error) {
	err := i.locked(func() error {
		dest, err := i.editable(id)
		if err != nil {
			return err
		}
		if err := i.apply(&dest, change); err != nil {
			return err
		}
		return i.db.UpdateStorageDestination(dest)
	})
	if err != nil {
		return db.StorageDestination{}, err
	}
	i.applyEffects()
	return i.db.GetStorageDestination(id)
}

// Remap points a local Destination at newPath, for a server whose disks differ
// from the ones the configuration was saved on, and runs the effects. Unlike
// Update it accepts a read-only legacy Destination: recovery needs to find the
// imported history too.
func (i *Intake) Remap(id int64, newPath string) error {
	err := i.locked(func() error {
		dest, err := i.find(id)
		if err != nil {
			return err
		}
		if dest.Type != "local" {
			return invalid("type", "only local destinations can be remapped")
		}
		cleaned, err := safepath.ValidateLocalStorageRoot(newPath)
		if err != nil {
			return invalidCause("path", err)
		}
		var cfg map[string]any
		if err := json.Unmarshal([]byte(dest.Config), &cfg); err != nil || cfg == nil {
			return &ValidationError{Field: "config", Message: "could not read destination config", Err: err}
		}
		cfg["path"] = cleaned
		raw, err := json.Marshal(cfg)
		if err != nil {
			return fmt.Errorf("encode destination config: %w", err)
		}
		before := dest
		dest.Config = string(raw)
		if err := i.checkMove(before, dest); err != nil {
			return err
		}
		return i.db.UpdateStorageDestination(dest)
	})
	if err != nil {
		return err
	}
	i.applyEffects()
	return nil
}

// locked runs change with mu held.
func (i *Intake) locked(change func() error) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	return change()
}

func (i *Intake) editable(id int64) (db.StorageDestination, error) {
	dest, err := i.find(id)
	if err != nil {
		return db.StorageDestination{}, err
	}
	if dest.IsReadOnlyLegacy() {
		return db.StorageDestination{}, ErrReadOnlyLegacy
	}
	return dest, nil
}

func (i *Intake) find(id int64) (db.StorageDestination, error) {
	dest, err := i.db.GetStorageDestination(id)
	if errors.Is(err, db.ErrNotFound) {
		return db.StorageDestination{}, ErrNotFound
	}
	if err != nil {
		// REST has always answered 404 when the read itself fails.
		return db.StorageDestination{}, fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return dest, nil
}

// apply checks change against the saved dest and merges it in.
func (i *Intake) apply(dest *db.StorageDestination, change Change) error {
	if change.Type != nil && strings.TrimSpace(*change.Type) != dest.Type {
		return invalid("type", "type cannot be changed after creation")
	}
	if change.DedupEnabled != nil && *change.DedupEnabled != dest.DedupEnabled {
		return invalid("dedup_enabled", "dedup_enabled cannot be changed after creation")
	}
	if change.Name != nil {
		name := strings.TrimSpace(*change.Name)
		if name == "" {
			return invalid("name", "name cannot be empty")
		}
		dest.Name = name
	}
	if change.Config != nil {
		if err := i.applyConfig(dest, *change.Config); err != nil {
			return err
		}
	}
	if change.BackupDatabaseEnabled != nil {
		dest.BackupDatabaseEnabled = *change.BackupDatabaseEnabled
	}
	if change.StageBesideDestination != nil {
		dest.StageBesideDestination = *change.StageBesideDestination
		if err := checkStaging(*dest); err != nil {
			return err
		}
	}
	if change.CountsAsOffsite != nil {
		dest.CountsAsOffsite = change.CountsAsOffsite.Value
	}
	if change.HealthCheckOnDemand != nil {
		// Saving a switch to on also clears the periodic check's stale
		// failure and breaker (#961).
		dest.HealthCheckOnDemand = *change.HealthCheckOnDemand
	}
	return nil
}

func (i *Intake) applyConfig(dest *db.StorageDestination, config string) error {
	// Reads never return sealed values, so one in a request is not ours to
	// keep: it would be stored as if it were already encrypted.
	if credentials.IsLocked(config) {
		return invalid("config", "config must not contain sealed values")
	}
	merged, err := credentials.MergeStorageEdit(dest.Type, dest.Type, config, dest.Config)
	if err != nil {
		return invalidCause("config", err)
	}
	before := *dest
	dest.Config = merged
	// Secrets that stay locked don't block saving the other fields.
	if err := storage.ValidateConfig(dest.Type, dest.Config); err != nil {
		return invalidCause("config", err)
	}
	return i.checkMove(before, *dest)
}

// checkMove checks the new location of a changed Destination. One that already
// shares its location can still be edited in place.
func (i *Intake) checkMove(before, after db.StorageDestination) error {
	if runner.SameStorageLocation(before, after) {
		return nil
	}
	return i.checkLocation(after)
}

// checkLocation refuses a location that dest must not use. The caller holds mu
// until dest is saved.
func (i *Intake) checkLocation(dest db.StorageDestination) error {
	for _, going := range i.emptying {
		if runner.SameStorageLocation(going, dest) {
			return ErrLocationEmptying
		}
	}
	return runner.CheckDedupLocation(i.db, dest)
}

func checkStaging(dest db.StorageDestination) error {
	if dest.StageBesideDestination && dest.Type != "local" {
		return invalid("stage_beside_destination", "stage_beside_destination is only supported for local storage destinations")
	}
	return nil
}

// applyEffects runs after the change is saved, in Job Intake's order: the
// configuration flush is scheduled, then open pages are told to refresh. also
// holds the further events of this change.
func (i *Intake) applyEffects(also ...map[string]any) {
	if i.onChange != nil {
		i.onChange()
	}
	if i.runner == nil {
		return
	}
	i.runner.Broadcast(map[string]any{"type": "config_changed", "entity": "storage"})
	for _, event := range also {
		i.runner.Broadcast(event)
	}
}
