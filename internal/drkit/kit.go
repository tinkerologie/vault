// Package drkit builds the Disaster Recovery Kit: an offline ZIP holding the
// non-secret facts an operator needs to rebuild a server or read backups
// without Vault (#784, #847).
//
// The kit never contains storage passwords, S3 keys, API keys, notification
// secrets, Dead Man's Switch push URLs, Backup Passphrases or sealed
// credentials. Destination and Notification Channel settings are copied by
// per-provider allowlists of known non-secret fields, so a field added later
// stays out until someone decides it is safe. The Server Key (vault.key) is
// included only when the caller passes it to Write.
package drkit

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/destsupport"
)

// FormatVersion is the recovery-manifest.json schema version.
const FormatVersion = 1

// ServerKeyPath is where Vault reads vault.key on Unraid.
const ServerKeyPath = "/boot/config/plugins/vault/vault.key"

// ExportedAtSetting records when a kit was last exported, as RFC 3339 UTC.
// The key lives in package db so the health summary's Setup Readiness
// Checklist can read it without importing this package (#789).
const ExportedAtSetting = db.DRKitExportedAtSetting

// Kit is the content of recovery-manifest.json; the HTML guide and README are
// rendered from the same value.
type Kit struct {
	FormatVersion        int                   `json:"format_version"`
	Server               Server                `json:"server"`
	Destinations         []Destination         `json:"destinations"`
	Jobs                 []Job                 `json:"jobs"`
	NotificationChannels []NotificationChannel `json:"notification_channels"`
	DeadMansSwitch       DeadMansSwitch        `json:"dead_mans_switch"`
	Steps                []string              `json:"steps"`
}

// Server describes the Vault installation the kit came from.
type Server struct {
	Hostname      string    `json:"hostname"`
	UnraidVersion string    `json:"unraid_version"`
	VaultVersion  string    `json:"vault_version"`
	ExportedAt    time.Time `json:"exported_at"`
	// ServerKeyFingerprint is the first 16 hex digits of vault.key's SHA-256,
	// which identifies the key without revealing it.
	ServerKeyFingerprint       string `json:"server_key_fingerprint"`
	BackupPassphraseConfigured bool   `json:"backup_passphrase_configured"`
	ServerKeyIncluded          bool   `json:"server_key_included"`
}

// Job is one Job's inventory.
type Job struct {
	Name                  string        `json:"name"`
	Enabled               bool          `json:"enabled"`
	Schedule              string        `json:"schedule"`
	Destination           string        `json:"destination"`
	SecondaryDestinations []string      `json:"secondary_destinations,omitempty"`
	Items                 []Item        `json:"items"`
	LatestRestorePoint    *RestorePoint `json:"latest_restore_point"`
	// BackupsNotFound is true when the Job has Restore Points, but Vault found the
	// backup of none of them the last time it looked.
	BackupsNotFound bool `json:"backups_not_found,omitempty"`
	// RestorePointDestinations names every Destination still holding the
	// Job's Restore Points, including ones the Job no longer backs up to
	// (#857), sorted by name.
	RestorePointDestinations []string `json:"restore_point_destinations,omitempty"`
}

// Item is one Backup Item of a Job.
type Item struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// RestorePoint summarises a Job's newest Restore Point.
type RestorePoint struct {
	CreatedAt  time.Time `json:"created_at"`
	SizeBytes  int64     `json:"size_bytes"`
	BackupType string    `json:"backup_type"`
	// Destination is the Destination the point is stored on (#857).
	Destination string `json:"destination"`
}

// Options carries the facts Collect cannot read from the database.
type Options struct {
	Now           time.Time
	Hostname      string
	UnraidVersion string
	VaultVersion  string
	// ServerKey is used only for its fingerprint here.
	ServerKey []byte
}

// Collect reads the kit's content from the database. It reads settings,
// Destinations, Jobs, their items, each Job's newest Restore Point,
// Notification Channels, and Dead Man's Switch configurations, and nothing
// else.
func Collect(ctx context.Context, database *db.DB, opts Options) (Kit, error) {
	hash, err := database.GetSetting("encryption_passphrase_hash", "")
	if err != nil {
		return Kit{}, fmt.Errorf("reading backup passphrase state: %w", err)
	}
	kit := Kit{
		FormatVersion: FormatVersion,
		Server: Server{
			Hostname:                   opts.Hostname,
			UnraidVersion:              opts.UnraidVersion,
			VaultVersion:               opts.VaultVersion,
			ExportedAt:                 opts.Now.UTC().Truncate(time.Second),
			ServerKeyFingerprint:       crypto.ServerKeyFingerprint(opts.ServerKey),
			BackupPassphraseConfigured: hash != "",
		},
		Destinations:         []Destination{},
		Jobs:                 []Job{},
		NotificationChannels: []NotificationChannel{},
		DeadMansSwitch:       DeadMansSwitch{Jobs: []JobDeadMansSwitch{}},
	}

	dests, err := database.ListStorageDestinations()
	if err != nil {
		return Kit{}, fmt.Errorf("listing destinations: %w", err)
	}
	names := make(map[int64]string, len(dests))
	for _, d := range dests {
		names[d.ID] = d.Name
		kit.Destinations = append(kit.Destinations, describeDestination(d, kit.Server.BackupPassphraseConfigured))
	}

	jobs, err := database.ListJobsContext(ctx)
	if err != nil {
		return Kit{}, fmt.Errorf("listing jobs: %w", err)
	}
	for _, j := range jobs {
		// Legacy History Jobs are imported records, not protection (ADR 0011).
		if j.IsLegacyHistory() {
			continue
		}
		job, err := describeJob(ctx, database, j, names)
		if err != nil {
			return Kit{}, err
		}
		kit.Jobs = append(kit.Jobs, job)

		sw, err := database.GetJobDeadMansSwitch(j.ID)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return Kit{}, fmt.Errorf("reading dead man's switch for job %d: %w", j.ID, err)
		}
		if err == nil {
			kit.DeadMansSwitch.Jobs = append(kit.DeadMansSwitch.Jobs, describeJobDeadMansSwitch(j.Name, sw))
		}
	}

	channels, err := database.ListNotificationChannels()
	if err != nil {
		return Kit{}, fmt.Errorf("listing notification channels: %w", err)
	}
	for _, ch := range channels {
		kit.NotificationChannels = append(kit.NotificationChannels, describeNotificationChannel(ch))
	}

	globalDMS, err := database.GetGlobalDeadMansSwitch()
	if err != nil {
		return Kit{}, fmt.Errorf("reading global dead man's switch: %w", err)
	}
	kit.DeadMansSwitch.Global = describeGlobalDeadMansSwitch(globalDMS)

	kit.Steps = recoverySteps(kit)
	return kit, nil
}

func describeJob(ctx context.Context, database *db.DB, j db.Job, names map[int64]string) (Job, error) {
	job := Job{Name: j.Name, Enabled: j.Enabled, Schedule: j.Schedule, Destination: names[j.StorageDestID], Items: []Item{}}
	for _, sd := range j.SecondaryDestinations {
		if name := names[sd.StorageDestID]; name != "" {
			job.SecondaryDestinations = append(job.SecondaryDestinations, name)
		}
	}
	items, err := database.GetJobItemsContext(ctx, j.ID)
	if err != nil {
		return Job{}, fmt.Errorf("listing items of job %d: %w", j.ID, err)
	}
	for _, it := range items {
		job.Items = append(job.Items, Item{Name: it.ItemName, Type: it.ItemType})
	}
	newest, err := database.GetLastAvailableRestorePoint(ctx, j.ID)
	switch {
	case err == nil:
		job.LatestRestorePoint = &RestorePoint{CreatedAt: newest.CreatedAt.UTC(), SizeBytes: newest.SizeBytes, BackupType: newest.BackupType, Destination: newest.StorageDestName}
	case !errors.Is(err, sql.ErrNoRows):
		return Job{}, fmt.Errorf("reading the newest restore point of job %d: %w", j.ID, err)
	}
	held, err := database.CountJobRestorePointsByDestination(ctx, j.ID)
	if err != nil {
		return Job{}, fmt.Errorf("reading where the restore points of job %d are stored: %w", j.ID, err)
	}
	job.BackupsNotFound = job.LatestRestorePoint == nil && len(held) > 0
	for destID := range held {
		if name := names[destID]; name != "" {
			job.RestorePointDestinations = append(job.RestorePointDestinations, name)
		}
	}
	slices.Sort(job.RestorePointDestinations)
	return job, nil
}

func recoverySteps(kit Kit) []string {
	steps := []string{
		"Reinstall Unraid on the new or repaired server and install the Vault plugin from Community Applications.",
		"Before starting Vault, copy your saved vault.key to " + ServerKeyPath + ". Deduplicated backups and stored credentials need the original key" +
			keyHint(kit.Server) + ".",
	}
	files, imports := kit.recoveryDestinations()
	if files {
		from := "one of the Destinations listed in this kit"
		if len(imports) > 0 {
			from = "a Destination that holds a copy of the Vault database"
			if names := kit.databaseCopies(); len(names) > 0 {
				from += " (" + strings.Join(names, ", ") + ")"
			}
		}
		steps = append(steps, "Open Vault, go to Disaster Recovery and choose Recover Vault. Connect "+from+" and restore the Vault database from it.")
	}
	for _, d := range imports {
		step := fmt.Sprintf("The Destination %q holds no copy of the Vault database. ", d.Name)
		if files {
			step += "When you cannot restore the database from another Destination, import the backups: open"
		} else {
			step += "Import its backups instead: open"
		}
		steps = append(steps, step+" Storage in Vault, click Add Storage, select Proxmox Backup Server and enter the details in this kit. Then click Import on its card and select the backups. "+
			"A login other than the one before sees none of them until it has the role DatastoreReader on the datastore or namespace, and an API token needs that role for its user too. New backups need DatastorePowerUser. "+
			"An imported Job is disabled and has no schedule: check it, set a schedule and enable it.")
	}
	steps = append(steps, "Re-enter any storage password or secret key Vault asks for. They are not in this kit: take them from your password manager.")
	if kit.Server.BackupPassphraseConfigured {
		steps = append(steps, "Enter your Backup Passphrase when Vault asks for it. It is not in this kit.")
	}
	for _, d := range kit.Destinations {
		if key := stringDetail(d.Details, "encryption_key_fingerprint"); key != "" {
			steps = append(steps, fmt.Sprintf("Import the PBS keyfile with the fingerprint %s in the Destination %q. Without it, nothing can be restored from there. The keyfile and its passphrase are not in this kit: use the copy that you keep outside the server.", key, d.Name))
		}
	}
	if kit.hasAlertingSecrets() {
		steps = append(steps, "Re-enter Notification Channel secrets and Dead Man's Switch push URLs marked "+SecretPlaceholder+" under Settings → Notifications and each Job's settings so alerting stays active.")
	}
	steps = append(steps, "Check folder paths on Disaster Recovery and remap any that differ on the new server, then restore your Backup Items from their Restore Points.")
	if !files {
		return steps
	}
	return append(steps, "Without a running Vault server, read backups straight from a Destination with the vault recover commands in this kit. Save the Destination's template from recovery-manifest.json (or the templates folder) as a file and replace each "+SecretPlaceholder+" with the real value first.")
}

// recoveryDestinations reports whether a Destination in the kit can hold a copy
// of the Vault database, which vault recover reads too, and returns the ones
// whose backups a new Vault can only import. An empty kit gets the usual steps.
func (k Kit) recoveryDestinations() (files bool, imports []Destination) {
	for _, d := range k.Destinations {
		switch {
		case destsupport.Supports(d.Type, d.Deduplicated, destsupport.DatabaseBackup):
			files = true
		case destsupport.Supports(d.Type, d.Deduplicated, destsupport.Import):
			imports = append(imports, d)
		}
	}
	return files || len(imports) == 0, imports
}

// databaseCopies names the Destinations that get a copy of the Vault database.
func (k Kit) databaseCopies() (names []string) {
	for _, d := range k.Destinations {
		if d.DatabaseBackup {
			names = append(names, d.Name)
		}
	}
	return names
}

func (k Kit) hasAlertingSecrets() bool {
	for _, ch := range k.NotificationChannels {
		if len(ch.Secrets) > 0 {
			return true
		}
	}
	if k.DeadMansSwitch.Global != nil && k.DeadMansSwitch.Global.PushURL != "" {
		return true
	}
	for _, j := range k.DeadMansSwitch.Jobs {
		if j.PushURL != "" {
			return true
		}
	}
	return false
}

func keyHint(s Server) string {
	if s.ServerKeyFingerprint == "" {
		return ""
	}
	return " (fingerprint " + s.ServerKeyFingerprint + ")"
}

// Filename is the kit's download name: vault-dr-kit-<host>-<YYYY-MM-DD>.zip.
// The host is reduced to characters that are safe in a header and on every
// file system.
func Filename(host string, now time.Time) string {
	var b strings.Builder
	for _, r := range host {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
		if b.Len() >= 63 {
			break
		}
	}
	safe := strings.Trim(b.String(), "-.")
	if safe == "" {
		safe = "unraid"
	}
	return "vault-dr-kit-" + safe + "-" + now.Format("2006-01-02") + ".zip"
}

var unraidVersionLine = regexp.MustCompile(`(?m)^version="?([0-9A-Za-z.+_-]{1,64})"?\s*$`)

// ReadUnraidVersion parses /etc/unraid-version (version="7.2.0"). It returns
// "unknown" off Unraid or when the file does not look as expected.
func ReadUnraidVersion(path string) string {
	f, err := os.Open(path) // #nosec G304 -- fixed system path chosen by the caller
	if err != nil {
		return "unknown"
	}
	defer f.Close()
	buf := make([]byte, 4096)
	n, _ := f.Read(buf)
	if m := unraidVersionLine.FindSubmatch(buf[:n]); m != nil {
		return string(m[1])
	}
	return "unknown"
}
