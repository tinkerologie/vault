package destinations

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/runner"
)

// effects records, in order, what Destination Intake did after a change. Backup
// files are deleted by a real Runner.
type effects struct {
	log    []string
	runner *runner.Runner
	// cleaning, when set, runs while backup files are being deleted.
	cleaning func()
}

func (e *effects) Broadcast(data map[string]any) {
	event := data["type"].(string)
	if entity, ok := data["entity"].(string); ok {
		event += ":" + entity
	}
	e.log = append(e.log, event)
}

func (e *effects) CleanupStorageDestinationHeld(dest db.StorageDestination) error {
	if e.cleaning != nil {
		e.cleaning()
	}
	return e.runner.CleanupStorageDestinationHeld(dest)
}

func (e *effects) take() []string {
	log := e.log
	e.log = nil
	return log
}

func newIntake(t *testing.T) (*Intake, *db.DB, *effects) {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	e := &effects{runner: runner.New(d, nil, make([]byte, 32))}
	reload := func() error {
		e.log = append(e.log, "reload")
		return errors.New("a failed reload is only logged")
	}
	return New(d, e, reload, func() { e.log = append(e.log, "flush") }), d, e
}

func localConfig(path string) string {
	raw, _ := json.Marshal(map[string]string{"path": path})
	return string(raw)
}

func local(t *testing.T, name string) db.StorageDestination {
	t.Helper()
	return db.StorageDestination{Name: name, Type: "local", Config: localConfig(t.TempDir())}
}

func create(t *testing.T, i *Intake, dest db.StorageDestination) db.StorageDestination {
	t.Helper()
	saved, err := i.Create(dest)
	if err != nil {
		t.Fatalf("Create(%s): %v", dest.Name, err)
	}
	return saved
}

// seed saves a Destination without Destination Intake.
func seed(t *testing.T, d *db.DB, dest db.StorageDestination) int64 {
	t.Helper()
	id, err := d.CreateStorageDestination(dest)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func wantInvalid(t *testing.T, err error, field, message string) {
	t.Helper()
	ve, ok := errors.AsType[*ValidationError](err)
	if !ok {
		t.Fatalf("error = %v, want a ValidationError", err)
	}
	if ve.Field != field || !strings.Contains(ve.Message, message) {
		t.Errorf("refusal = %q on %q, want %q on %q", ve.Message, ve.Field, message, field)
	}
}

func TestSavedChangeRunsEachEffectOnce(t *testing.T) {
	i, _, e := newIntake(t)
	want := []string{"flush", "config_changed:storage"}
	dest := create(t, i, local(t, "nas"))
	if got := e.take(); !slices.Equal(got, want) {
		t.Errorf("effects of Create = %v, want %v", got, want)
	}
	if _, _, err := i.Update(dest.ID, Change{Name: new("renamed")}); err != nil {
		t.Fatal(err)
	}
	if got := e.take(); !slices.Equal(got, want) {
		t.Errorf("effects of Update = %v, want %v", got, want)
	}
}

func TestEffectsAreOptional(t *testing.T) {
	_, d, _ := newIntake(t)
	create(t, New(d, nil, nil, nil), local(t, "nas"))
}

func TestCreate(t *testing.T) {
	i, _, _ := newIntake(t)
	dest := local(t, "  nas  ")
	dest.Type = " local "
	dest.StageBesideDestination, dest.HealthCheckOnDemand, dest.CountsAsOffsite = true, true, new(true)
	saved := create(t, i, dest)
	if saved.ID == 0 || saved.CreatedAt.IsZero() {
		t.Errorf("Create returned %+v, want the saved record", saved)
	}
	if saved.Name != "nas" || saved.Type != "local" {
		t.Errorf("name and type = %q, %q, want them trimmed", saved.Name, saved.Type)
	}
	if !saved.StageBesideDestination || !saved.HealthCheckOnDemand || saved.CountsAsOffsite == nil || !*saved.CountsAsOffsite {
		t.Errorf("settings not saved: %+v", saved)
	}
}

func TestCreateRefusesInvalidInput(t *testing.T) {
	good := localConfig("/tmp/vault-destinations")
	tests := []struct {
		name           string
		dest           db.StorageDestination
		field, message string
	}{
		{"blank name", db.StorageDestination{Name: "  ", Type: "local", Config: good}, "name", "name is required"},
		{"blank type", db.StorageDestination{Name: "n", Type: " ", Config: good}, "type", "type is required"},
		{"unknown type", db.StorageDestination{Name: "n", Type: "bogus", Config: "{}"}, "config", "bogus"},
		{"deduplication on an unknown type", db.StorageDestination{Name: "n", Type: "bogus", Config: "{}", DedupEnabled: true}, "dedup_enabled", "do not support deduplication"},
		{"database backup on an unknown type", db.StorageDestination{Name: "n", Type: "bogus", Config: "{}", BackupDatabaseEnabled: true}, "backup_database_enabled", "do not support Database Backups"},
		{"malformed config", db.StorageDestination{Name: "n", Type: "local", Config: "{"}, "config", "parse local config"},
		{
			"staging beside a remote", db.StorageDestination{Name: "n", Type: "s3", Config: `{"bucket":"b","region":"r","access_key":"k","secret_key":"s"}`, StageBesideDestination: true},
			"stage_beside_destination", "only supported for local",
		},
	}
	// Unsafe local roots (#514): an empty path once resolved to the WebGUI.
	for _, path := range []string{"", "   ", ".", "relative/dir", "/", "/usr", "/usr/local/emhttp", "/etc", "/boot", "/mnt", "/mnt/user", "/mnt/user/"} {
		tests = append(tests, struct {
			name           string
			dest           db.StorageDestination
			field, message string
		}{"unsafe root " + path, db.StorageDestination{Name: "n", Type: "local", Config: localConfig(path)}, "config", ""})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			i, d, e := newIntake(t)
			_, err := i.Create(tt.dest)
			wantInvalid(t, err, tt.field, tt.message)
			if dests, err := d.ListStorageDestinations(); err != nil || len(dests) != 0 {
				t.Errorf("saved %d destinations (err %v), want none", len(dests), err)
			}
			if got := e.take(); len(got) != 0 {
				t.Errorf("a refused Create ran %v", got)
			}
		})
	}
}

func TestDuplicateNameIsAUniqueViolation(t *testing.T) {
	i, _, e := newIntake(t)
	create(t, i, local(t, "nas"))
	other := create(t, i, local(t, "other"))
	e.take()
	if _, err := i.Create(local(t, " nas ")); !db.IsUniqueViolation(err) {
		t.Errorf("Create = %v, want a unique violation", err)
	}
	if _, _, err := i.Update(other.ID, Change{Name: new("nas")}); !db.IsUniqueViolation(err) {
		t.Errorf("Update = %v, want a unique violation", err)
	}
	if got := e.take(); len(got) != 0 {
		t.Errorf("refused changes ran %v", got)
	}
}

func TestUpdateKeepsOmittedFields(t *testing.T) {
	i, _, _ := newIntake(t)
	dest := create(t, i, local(t, "nas"))
	full, _, err := i.Update(dest.ID, Change{
		Name: new(" renamed "), Type: new(" local "), DedupEnabled: new(false),
		BackupDatabaseEnabled: new(true), StageBesideDestination: new(true), HealthCheckOnDemand: new(true),
		CountsAsOffsite: &OffsiteOverride{Value: new(true)},
	})
	if err != nil {
		t.Fatal(err)
	}
	check := func(got db.StorageDestination) {
		t.Helper()
		if got.Name != "renamed" || got.Type != "local" || got.Config != dest.Config || !got.BackupDatabaseEnabled ||
			!got.StageBesideDestination || !got.HealthCheckOnDemand || got.CountsAsOffsite == nil || !*got.CountsAsOffsite {
			t.Errorf("saved = %+v", got)
		}
	}
	check(full)
	same, _, err := i.Update(dest.ID, Change{})
	if err != nil {
		t.Fatal(err)
	}
	check(same)

	cleared, _, err := i.Update(dest.ID, Change{CountsAsOffsite: &OffsiteOverride{}})
	if err != nil || cleared.CountsAsOffsite != nil {
		t.Errorf("cleared offsite override = %v (err %v), want nil", cleared.CountsAsOffsite, err)
	}
}

func TestUpdateRefusesInvalidInput(t *testing.T) {
	s3 := db.StorageDestination{Name: "s3", Type: "s3", Config: `{"bucket":"b","region":"r","access_key":"k","secret_key":"s"}`}
	tests := []struct {
		name           string
		dest           db.StorageDestination
		change         Change
		field, message string
	}{
		{"blank name", s3, Change{Name: new("  ")}, "name", "name cannot be empty"},
		{"changed type", s3, Change{Type: new("sftp")}, "type", "type cannot be changed after creation"},
		{"changed dedup setting", s3, Change{DedupEnabled: new(true)}, "dedup_enabled", "dedup_enabled cannot be changed after creation"},
		{"staging beside a remote", s3, Change{StageBesideDestination: new(true)}, "stage_beside_destination", "only supported for local"},
		{"unsafe local root", local(t, "l"), Change{Config: new(localConfig("/"))}, "config", "protected"},
		{
			"sealed value", s3, Change{Config: new(`{"bucket":"b","secret_key":"vault-sealed:v1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}`)},
			"config", "config must not contain sealed values",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			i, d, e := newIntake(t)
			id := seed(t, d, tt.dest)
			// A valid field beside the refused one is not saved either.
			tt.change.HealthCheckOnDemand = new(true)
			_, _, err := i.Update(id, tt.change)
			wantInvalid(t, err, tt.field, tt.message)
			got, err := d.GetStorageDestination(id)
			if err != nil || got.Name != tt.dest.Name || got.Type != tt.dest.Type || got.Config != tt.dest.Config || got.HealthCheckOnDemand {
				t.Errorf("refused change saved: %+v (err %v)", got, err)
			}
			if got := e.take(); len(got) != 0 {
				t.Errorf("a refused Update ran %v", got)
			}
		})
	}
}

func TestReadOnlyLegacyDestinationTakesNoChange(t *testing.T) {
	i, d, e := newIntake(t)
	dest := local(t, "Imported AppData")
	dest.ReadOnly, dest.MigrationSource = true, "appdata.backup"
	id := seed(t, d, dest)
	if _, _, err := i.Update(id, Change{Name: new("renamed")}); !errors.Is(err, ErrReadOnlyLegacy) {
		t.Errorf("Update = %v, want ErrReadOnlyLegacy", err)
	}
	if err := i.CheckEditable(id); !errors.Is(err, ErrReadOnlyLegacy) {
		t.Errorf("CheckEditable = %v, want ErrReadOnlyLegacy", err)
	}
	if got, err := d.GetStorageDestination(id); err != nil || got.Name != dest.Name || len(e.take()) != 0 {
		t.Errorf("refused change left name %q (err %v), or ran an effect", got.Name, err)
	}
}

func TestMissingDestination(t *testing.T) {
	i, d, e := newIntake(t)
	if err := i.CheckEditable(create(t, i, local(t, "nas")).ID); err != nil {
		t.Errorf("CheckEditable on a saved destination = %v", err)
	}
	e.take()
	if _, _, err := i.Update(999, Change{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("Update = %v, want ErrNotFound", err)
	}
	_ = d.Close()
	if err := i.CheckEditable(1); !errors.Is(err, ErrNotFound) || err.Error() == ErrNotFound.Error() {
		t.Errorf("CheckEditable on an unreadable database = %v, want ErrNotFound with its cause", err)
	}
	if got := e.take(); len(got) != 0 {
		t.Errorf("refused changes ran %v", got)
	}
}

func TestFailedWriteRunsNoEffects(t *testing.T) {
	i, d, e := newIntake(t)
	dest := create(t, i, local(t, "nas"))
	e.take()
	for _, op := range []string{"INSERT", "UPDATE"} {
		if _, err := d.Exec(`CREATE TRIGGER fail_` + op + ` BEFORE ` + op + ` ON storage_destinations BEGIN SELECT RAISE(ABORT, 'disk fault'); END`); err != nil {
			t.Fatal(err)
		}
	}
	_, createErr := i.Create(local(t, "other"))
	_, _, updateErr := i.Update(dest.ID, Change{Name: new("renamed")})
	for _, err := range []error{createErr, updateErr} {
		if err == nil || !strings.Contains(err.Error(), "disk fault") {
			t.Errorf("error = %v, want the write failure", err)
		}
		if _, ok := errors.AsType[*ValidationError](err); ok {
			t.Errorf("%v is reported as the caller's fault", err)
		}
	}
	if got := e.take(); len(got) != 0 {
		t.Errorf("failed writes ran %v", got)
	}
}

// Two Deduplicated Destinations must not share one repository (#1044).
func TestDeduplicatedDestinationsDoNotShareALocation(t *testing.T) {
	i, d, e := newIntake(t)
	first := local(t, "first")
	first.DedupEnabled = true
	create(t, i, first)
	other := local(t, "other")
	other.DedupEnabled = true
	saved := create(t, i, other)
	e.take()

	clash := first
	clash.Name = "clash"
	if _, err := i.Create(clash); !errors.Is(err, runner.ErrDedupLocationShared) || !strings.Contains(err.Error(), "first") {
		t.Errorf("Create = %v, want a refusal that names the other destination", err)
	}
	if _, _, err := i.Update(saved.ID, Change{Config: &first.Config}); !errors.Is(err, runner.ErrDedupLocationShared) {
		t.Errorf("Update = %v, want ErrDedupLocationShared", err)
	}
	if got := e.take(); len(got) != 0 {
		t.Errorf("refused changes ran %v", got)
	}
	clash.DedupEnabled = false
	create(t, i, clash)

	// A pair saved before the check existed can still be edited in place.
	clash.Name, clash.DedupEnabled = "old pair", true
	id := seed(t, d, clash)
	if _, _, err := i.Update(id, Change{Name: new("old pair 2"), Config: &clash.Config}); err != nil {
		t.Errorf("Update without a move = %v, want it saved", err)
	}
}

func TestMaskedSecretStaysWithItsServer(t *testing.T) {
	i, d, _ := newIntake(t)
	id := seed(t, d, db.StorageDestination{Name: "nas", Type: "smb", Config: `{"host":"nas.lan","share":"b","user":"u","password":"stored-pass"}`})
	config := func(host, share, password string) *string {
		return new(`{"host":"` + host + `","share":"` + share + `","user":"u","password":"` + password + `"}`)
	}
	_, _, err := i.Update(id, Change{Config: config("evil.example", "b", credentials.RedactionMarker)})
	wantInvalid(t, err, "config", "re-enter")
	if !errors.Is(err, credentials.ErrSecretRetarget) {
		t.Errorf("error = %v, want it to wrap ErrSecretRetarget", err)
	}
	if got, _ := d.GetStorageDestination(id); !strings.Contains(got.Config, "nas.lan") {
		t.Errorf("refused edit saved: %s", got.Config)
	}
	saved, _, err := i.Update(id, Change{Config: config("nas.lan", "c", credentials.RedactionMarker)})
	if err != nil || !strings.Contains(saved.Config, "stored-pass") || !strings.Contains(saved.Config, `"share":"c"`) {
		t.Errorf("edit on the same server = %s (err %v), want the new share and the stored secret", saved.Config, err)
	}
	if _, _, err := i.Update(id, Change{Config: config("new.lan", "b", "typed-pass")}); err != nil {
		t.Errorf("retyped secret on a new server: %v", err)
	}
}

// A secret this server's key cannot open does not block the other fields, and
// still cannot follow the Destination to another server.
func TestLockedCredentialsAreKept(t *testing.T) {
	key, foreign := []byte("0123456789abcdef0123456789abcdef"), []byte("ffffffffffffffffffffffffffffffff")
	for _, tt := range []struct{ name, destType, config, secret, moveFrom, moveTo string }{
		{"password", "smb", `{"host":"nas.lan","share":"b","user":"u","password":"stored-pass"}`, "stored-pass", "nas.lan", "evil.example"},
		{"login in the URL", "webdav", `{"url":"https://bob:pw@dav.example/x"}`, "bob:pw", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i, d, _ := newIntake(t)
			d.SetCredentialKey(key)
			id := seed(t, d, db.StorageDestination{Name: "nas", Type: tt.destType, Config: tt.config})
			d.SetCredentialKey(foreign)
			before, err := d.GetStorageDestination(id)
			if err != nil || !credentials.IsLocked(before.Config) {
				t.Fatalf("premise: config %s (err %v)", before.Config, err)
			}
			masked := credentials.Mask(before.Config)
			if _, _, err := i.Update(id, Change{Name: new("renamed"), Config: &masked}); err != nil {
				t.Fatalf("locked edit: %v", err)
			}
			if tt.moveFrom != "" {
				moved := strings.Replace(masked, tt.moveFrom, tt.moveTo, 1)
				_, _, err := i.Update(id, Change{Config: &moved})
				wantInvalid(t, err, "config", "re-enter")
			}
			d.SetCredentialKey(key)
			after, err := d.GetStorageDestination(id)
			if err != nil || after.Name != "renamed" || !strings.Contains(after.Config, tt.secret) {
				t.Errorf("after = %+v (err %v), want the new name and the stored secret", after, err)
			}
		})
	}
}

func TestSwitchToOnDemandClearsTheStaleHealthFailure(t *testing.T) {
	i, d, _ := newIntake(t)
	dest := create(t, i, local(t, "nas"))
	if err := d.UpdateStorageDestinationHealth(dest.ID, "failed", "no route to host"); err != nil {
		t.Fatal(err)
	}
	if err := d.OpenBreaker(dest.ID, 3); err != nil {
		t.Fatal(err)
	}
	saved, _, err := i.Update(dest.ID, Change{HealthCheckOnDemand: new(true)})
	if err != nil || saved.LastHealthCheckStatus != "" || saved.BreakerState != "closed" {
		t.Errorf("status %q, breaker %q (err %v), want both cleared", saved.LastHealthCheckStatus, saved.BreakerState, err)
	}
}

// The check and the write are one step, so two simultaneous changes cannot both
// find a location free (#1073).
func TestSimultaneousChangesDoNotShareALocation(t *testing.T) {
	i, d, _ := newIntake(t)
	i.onChange, i.runner = nil, nil
	for round := range 25 {
		shared := t.TempDir()
		mover := local(t, fmt.Sprintf("mover-%d", round))
		mover.DedupEnabled = true
		mover = create(t, i, mover)
		changes := []func() error{
			func() error {
				_, _, err := i.Update(mover.ID, Change{Config: new(localConfig(shared))})
				return err
			},
		}
		for n := range 3 {
			changes = append(changes, func() error {
				_, err := i.Create(db.StorageDestination{
					Name: fmt.Sprintf("new-%d-%d", round, n), Type: "local", Config: localConfig(shared), DedupEnabled: true,
				})
				return err
			})
		}
		start, errs := make(chan struct{}), make(chan error, len(changes))
		for _, change := range changes {
			go func() { <-start; errs <- change() }()
		}
		close(start)
		for range changes {
			if err := <-errs; err != nil && !errors.Is(err, runner.ErrDedupLocationShared) {
				t.Fatal(err)
			}
		}
		dests, err := d.ListStorageDestinations()
		if err != nil {
			t.Fatal(err)
		}
		there := 0
		for _, dest := range dests {
			if dest.Config == localConfig(shared) {
				there++
			}
		}
		if there != 1 {
			t.Fatalf("round %d: %d Deduplicated Destinations in one location, want 1", round, there)
		}
	}
}

// hang makes every look at a path under root wait, as a hung mount does, until
// the test ends. It returns a channel that says when something waits.
func hang(t *testing.T, root string) <-chan struct{} {
	t.Helper()
	real, waiting, release := locate, make(chan struct{}, 8), make(chan struct{})
	locate = func(dest db.StorageDestination) string {
		if strings.Contains(dest.Config, root) {
			waiting <- struct{}{}
			<-release
		}
		return real(dest)
	}
	t.Cleanup(func() { close(release); locate = real })
	return waiting
}

// A change that waits for a hung mount does not hold up the others.
func TestHungMountDelaysOnlyItsOwnChange(t *testing.T) {
	i, _, _ := newIntake(t)
	i.onChange, i.reload, i.runner = nil, nil, nil
	hung := local(t, "hung")
	hung.DedupEnabled = true
	root := strings.TrimSuffix(strings.TrimPrefix(hung.Config, `{"path":"`), `"}`)
	other, spare := create(t, i, local(t, "other")), create(t, i, local(t, "spare"))

	done := make(chan error, 1)
	t.Cleanup(func() { // runs after the one of hang
		if err := <-done; err != nil {
			t.Errorf("Create once the mount answers = %v", err)
		}
	})
	waiting := hang(t, root)
	go func() { _, err := i.Create(hung); done <- err }()
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("nothing looked at the hung mount")
	}

	finished := make(chan error, 1)
	go func() {
		_, _, renamed := i.Update(other.ID, Change{Name: new("renamed")})
		_, _, moved := i.Update(other.ID, Change{Config: new(localConfig(t.TempDir()))})
		_, created := i.Create(local(t, "new"))
		_, deleted := i.Delete(spare.ID, DeleteOptions{})
		finished <- errors.Join(renamed, moved, created, i.Remap(other.ID, t.TempDir()), deleted)
	}()
	select {
	case err := <-finished:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Error("changes to other Destinations wait for the hung mount")
	}
}
