package db

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"strconv"
)

// GetSetting retrieves a setting value by key. Returns the default if not found.
// Real database errors are propagated to the caller.
func (d *DB) GetSetting(key, defaultVal string) (string, error) {
	var val string
	err := d.QueryRow("SELECT value FROM settings WHERE key = ?", key).Scan(&val)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return defaultVal, nil
		}
		return defaultVal, err
	}
	return val, nil
}

// SetSetting upserts a setting value by key.
func (d *DB) SetSetting(key, value string) error {
	_, err := d.Exec(
		"INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value",
		key, value,
	)
	return err
}

// SetSettings upserts several settings in one transaction: all of them or none.
func (d *DB) SetSettings(values map[string]string) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	for key, value := range values {
		if _, err := tx.Exec(
			"INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value",
			key, value,
		); err != nil {
			return fmt.Errorf("saving setting %s: %w", key, err)
		}
	}
	return tx.Commit()
}

// SFTPHostKeyPinPrefix prefixes the settings keys holding trust-on-first-use
// SFTP host key fingerprints, one per host:port.
const SFTPHostKeyPinPrefix = "sftp_host_key_pin:"

// ServerKeyFingerprintSetting holds the fingerprint of the vault.key the
// daemon loaded at start-up. A confirmed off-server copy only counts while it
// matches, so a regenerated key brings the "save a copy" caution back (#714).
const ServerKeyFingerprintSetting = "server_key_fingerprint"

// DRKitExportedAtSetting records when a Disaster Recovery Kit was last
// exported, as RFC 3339 UTC (#784). The Setup Readiness Checklist reads it
// (#789); drkit.ExportedAtSetting names the same key.
const DRKitExportedAtSetting = "dr_kit_exported_at"

// DedupEscrowConfirmedPrefix + a destination ID records which backup
// passphrase the destination's escrow was last confirmed for, as
// EscrowConfirmation of its hash. The passphrase protects deduplicated backups
// only once this matches (#714). Never returned by the settings API.
const DedupEscrowConfirmedPrefix = "dedup_escrow_confirmed:"

// EscrowConfirmation is the value recorded under DedupEscrowConfirmedPrefix:
// a truncated SHA-256 of the passphrase hash. It identifies the passphrase
// without storing the bcrypt hash, which could be attacked offline.
func EscrowConfirmation(passphraseHash string) string {
	if passphraseHash == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("vault-escrow-confirmation:" + passphraseHash))
	return hex.EncodeToString(sum[:])[:16]
}

// PBSServerIDSetting holds the name that the PBS Backup Groups of this server
// start with. It is made once and never changes, because the groups would
// change with it (ADR 0023). A Database Backup carries it.
const PBSServerIDSetting = "pbs_server_id"

// SetSettingOnce stores value unless key is already set, and returns the stored
// value. created is true for the one caller that stored it, also when several
// callers run at the same time.
func (d *DB) SetSettingOnce(key, value string) (stored string, created bool, err error) {
	res, err := d.Exec("INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO NOTHING", key, value)
	if err != nil {
		return "", false, err
	}
	if n, err := res.RowsAffected(); err == nil && n == 1 {
		return value, true, nil
	}
	stored, err = d.GetSetting(key, "")
	return stored, false, err
}

// PinSFTPHostKey records fingerprint as the host key for address unless one
// is already on record, and returns the fingerprint on record. The conditional
// insert is atomic and a pin is never updated here, so concurrent first
// connections agree on one pin.
func (d *DB) PinSFTPHostKey(address, fingerprint string) (string, error) {
	key := SFTPHostKeyPinPrefix + address
	stored, created, err := d.SetSettingOnce(key, fingerprint)
	if created {
		log.Printf("SFTP: trusting host key %s for %s on first connection; later connections must present the same key", fingerprint, address) // #nosec G706 -- admin-configured address; fingerprint is base64
		d.LogActivity("info", "storage", fmt.Sprintf("SFTP host key pinned on first connection: %s is now trusted for %s; a different key will be refused", fingerprint, address), "")
	}
	return stored, err
}

// UnpinSFTPHostKey forgets the pin for address.
func (d *DB) UnpinSFTPHostKey(address string) error {
	_, err := d.Exec("DELETE FROM settings WHERE key = ?", SFTPHostKeyPinPrefix+address)
	return err
}

// GetSettingInt retrieves a setting value parsed as int. Returns defaultVal
// if missing or unparsable.
func (d *DB) GetSettingInt(key string, defaultVal int) (int, error) {
	s, err := d.GetSetting(key, "")
	if err != nil {
		return defaultVal, err
	}
	if s == "" {
		return defaultVal, nil
	}
	v, parseErr := strconv.Atoi(s)
	if parseErr != nil {
		return defaultVal, nil // silent fallback — config errors shouldn't crash
	}
	return v, nil
}

// GetSettingBool reads a boolean setting. It returns (def, nil) when the key is
// absent, the parsed value with nil error when present, and (def, err) when the
// underlying read fails so callers can surface genuine DB errors.
func (d *DB) GetSettingBool(key string, def bool) (bool, error) {
	v, err := d.GetSetting(key, "")
	if err != nil {
		return def, err
	}
	if v == "" {
		return def, nil
	}
	return v == "true" || v == "1", nil
}

// GetAllSettings returns all settings as a key-value map.
func (d *DB) GetAllSettings() (map[string]string, error) {
	rows, err := d.Query("SELECT key, value FROM settings")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	settings := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		settings[k] = v
	}
	return settings, rows.Err()
}
