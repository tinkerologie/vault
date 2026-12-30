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
	"github.com/tinkerologie/vault/internal/deststore"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/maintlock"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/safepath"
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
	// files are deleted, effects run or a path is resolved (see probes).
	mu sync.Mutex
	// emptying holds, by ID, the location of each Destination whose backup files
	// are being deleted. It is written with mu held too. Its own lock is never
	// held across a database call, so Job Intake can ask from inside a
	// transaction (see EmptyingFiles).
	emptyingMu sync.Mutex
	emptying   map[int64]string
}

// New builds the Destination Intake module. r, reload and onChange may each be
// nil, in which case that effect is skipped. Without r, backup files cannot be
// deleted.
func New(database *db.DB, r Runner, reload ScheduleReloader, onChange ConfigChangeHook) *Intake {
	return &Intake{db: database, runner: r, reload: reload, onChange: onChange, emptying: map[int64]string{}}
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
	if err := checkFeatures(dest); err != nil {
		return db.StorageDestination{}, err
	}
	// Opening it catches an unknown type, a malformed config and an unsafe local
	// root (#514) before the Destination is saved.
	conn, err := deststore.Connect(dest)
	if err != nil {
		return db.StorageDestination{}, invalidCause("config", err)
	}
	deststore.Close(conn)
	if dest.Config, err = deststore.CheckConfig(dest, ""); err != nil {
		return db.StorageDestination{}, invalidCause("config", err)
	}
	var id int64
	err = i.locked(func(p *probes) error {
		if err := i.checkLocation(p, dest); err != nil {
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
// it as saved. warnings tells the operator what else to do.
func (i *Intake) Update(id int64, change Change) (saved db.StorageDestination, warnings []string, err error) {
	err = i.locked(func(p *probes) error {
		warnings = nil
		dest, err := i.editable(id)
		if err != nil {
			return err
		}
		before := dest
		if err := i.apply(p, &dest, change); err != nil {
			return err
		}
		if from, to, moved := deststore.OwnerChange(before, dest); moved {
			// When the count fails, a warning too many is the safe side.
			if count, err := i.db.CountRestorePointsByStorageDestID(id); err != nil || count > 0 {
				warnings = append(warnings, fmt.Sprintf("The Restore Points of this Destination were made with the login %s. Proxmox Backup Server keeps it as the owner of the backup groups, so %s cannot use them. Select Change Owner for these groups in Proxmox Backup Server (Datastore, Content), or the next backup fails and the Restore Points cannot be restored.", from, to))
			}
		}
		return i.save(before, dest)
	})
	if err != nil {
		return db.StorageDestination{}, nil, err
	}
	i.applyEffects()
	saved, err = i.db.GetStorageDestination(id)
	return saved, warnings, err
}

// save writes a changed Destination. A PBS keyfile that something still needs
// stays: without it, encrypted Jobs would store readable backups, and encrypted
// Restore Points could not be restored.
func (i *Intake) save(before, after db.StorageDestination) error {
	had, has := deststore.KeyFingerprint(before), deststore.KeyFingerprint(after)
	hadKey := deststore.HasKeyfile(before)
	if hadKey == deststore.HasKeyfile(after) && had == has {
		return i.db.UpdateStorageDestination(after)
	}
	if hadKey {
		// A Backup Run that works with the old keyfile records its Restore Point
		// at the end. The claim keeps the change out until then, and a run that
		// starts later reads the Destination again.
		release, claimed := maintlock.TryExclusiveDestination(i.db, before.ID)
		if !claimed {
			return ErrBusy
		}
		defer release()
	}
	return i.db.UpdateStorageDestinationIf(after, func(use db.KeyfileUse) error {
		refusal := &KeyfileInUseError{}
		if hadKey {
			refusal.Jobs = use.EncryptedJobs
		}
		for key, count := range use.RestorePoints {
			if key != has {
				refusal.RestorePoints += count
			}
		}
		if len(refusal.Jobs) > 0 || refusal.RestorePoints > 0 {
			return refusal
		}
		return nil
	})
}

// Remap points a local Destination at newPath, for a server whose disks differ
// from the ones the configuration was saved on, and runs the effects. Unlike
// Update it accepts a read-only legacy Destination: recovery needs to find the
// imported history too.
func (i *Intake) Remap(id int64, newPath string) error {
	local := func() (db.StorageDestination, error) {
		dest, err := i.find(id)
		if err == nil && dest.Type != "local" {
			err = invalid("type", "only local destinations can be remapped")
		}
		return dest, err
	}
	if _, err := local(); err != nil {
		return err
	}
	cleaned, err := safepath.ValidateLocalStorageRoot(newPath) // follows links, so not in locked
	if err != nil {
		return invalidCause("path", err)
	}
	err = i.locked(func(p *probes) error {
		dest, err := local()
		if err != nil {
			return err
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
		if err := i.checkMove(p, before, dest); err != nil {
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

// locate is a variable only so that a test can stand in for a hung mount.
var locate = runner.StorageLocation

// probes answers questions about a Destination's settings that need the file
// system, which can hang. A change asks them with mu held. When an answer is not
// known yet the change stops with errProbe, and locked finds the answer without
// mu and starts the change again. So a hung mount delays only the changes that
// ask about it.
type probes struct {
	locations map[string]string
	configs   map[string]checkedConfig
	pending   []func()
}

type checkedConfig struct {
	config string
	err    error
}

// errProbe stops a change that needs an answer from probes. It never leaves
// locked.
var errProbe = errors.New("a storage path has to be checked first")

// settingsKey identifies what the answers depend on.
func settingsKey(dest db.StorageDestination) string { return dest.Type + "\x00" + dest.Config }

// location is runner.StorageLocation. While it is not known, waiting reports
// true.
func (p *probes) location(dest db.StorageDestination) string {
	key := settingsKey(dest)
	at, known := p.locations[key]
	if !known {
		p.pending = append(p.pending, func() { p.locations[key] = locate(dest) })
	}
	return at
}

// waiting reports whether an answer is missing.
func (p *probes) waiting() bool { return len(p.pending) > 0 }

// checkConfig is deststore.CheckConfig, or errProbe.
func (p *probes) checkConfig(dest db.StorageDestination, saved string) (string, error) {
	key := settingsKey(dest) + "\x00" + saved
	checked, known := p.configs[key]
	if !known {
		p.pending = append(p.pending, func() {
			config, err := deststore.CheckConfig(dest, saved)
			p.configs[key] = checkedConfig{config, err}
		})
		return "", errProbe
	}
	return checked.config, checked.err
}

// locked runs change with mu held, and again each time it needed an answer from
// probes. So change must read what it checks itself, and write last.
func (i *Intake) locked(change func(p *probes) error) error {
	p := &probes{locations: map[string]string{}, configs: map[string]checkedConfig{}}
	for {
		err := func() error {
			i.mu.Lock()
			defer i.mu.Unlock()
			return change(p)
		}()
		if !errors.Is(err, errProbe) {
			return err
		}
		for _, probe := range p.pending {
			probe()
		}
		p.pending = nil
	}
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
func (i *Intake) apply(p *probes, dest *db.StorageDestination, change Change) error {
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
		if err := i.applyConfig(p, dest, *change.Config); err != nil {
			return err
		}
	}
	if change.BackupDatabaseEnabled != nil {
		dest.BackupDatabaseEnabled = *change.BackupDatabaseEnabled
		if err := checkFeatures(*dest); err != nil {
			return err
		}
	}
	if change.StageBesideDestination != nil {
		dest.StageBesideDestination = *change.StageBesideDestination
		if err := checkFeatures(*dest); err != nil {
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

func (i *Intake) applyConfig(p *probes, dest *db.StorageDestination, config string) error {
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
	if dest.Config, err = p.checkConfig(*dest, before.Config); errors.Is(err, errProbe) {
		return err
	} else if err != nil {
		return invalidCause("config", err)
	}
	return i.checkMove(p, before, *dest)
}

// checkMove checks the new location of a changed Destination. One that already
// shares its location can still be edited in place. The old location is looked
// at only then, because a move away from a hung mount must work.
func (i *Intake) checkMove(p *probes, before, after db.StorageDestination) error {
	if before.Config == after.Config {
		return nil
	}
	err := i.checkLocation(p, after)
	if err == nil || errors.Is(err, errProbe) {
		return err
	}
	from, to := p.location(before), p.location(after)
	if p.waiting() {
		return errProbe
	}
	if from != "" && from == to {
		return nil
	}
	return err
}

// checkLocation refuses a location that dest must not use. The caller holds mu
// until dest is saved.
func (i *Intake) checkLocation(p *probes, dest db.StorageDestination) error {
	if len(i.emptying) > 0 { // needs no emptyingMu: mu keeps writers out
		at := p.location(dest)
		for _, going := range i.emptying {
			if at != "" && at == going {
				return ErrLocationEmptying
			}
		}
	}
	if dest.DedupEnabled {
		all, err := i.db.ListStorageDestinations()
		if err != nil {
			return fmt.Errorf("list storage destinations: %w", err)
		}
		if err := runner.CheckDedupLocationAmong(dest, all, p.location); err != nil {
			return err
		}
	}
	if p.waiting() {
		return errProbe
	}
	return nil
}

// checkFeatures refuses a feature that the Destination type does not support.
func checkFeatures(dest db.StorageDestination) error {
	if dest.DedupEnabled {
		if err := dest.Check(destsupport.Deduplication); err != nil {
			return invalidCause("dedup_enabled", err)
		}
	}
	if dest.BackupDatabaseEnabled {
		if err := dest.Check(destsupport.DatabaseBackup); err != nil {
			return invalidCause("backup_database_enabled", err)
		}
	}
	if dest.StageBesideDestination && !dest.Supports(destsupport.StageBeside) {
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
