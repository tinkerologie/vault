package pbsdest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/pbs"
)

// The keyfile of a PBS Destination (#1126). With one, everything that Vault
// stores there is encrypted, for every Job. The Backup Passphrase is never used
// on PBS.
//
// The config has the keyfile and its passphrase, both sealed, and the
// fingerprint of the key. CheckConfig works out the fingerprint, so what a client
// sends in that field does not count. It is no secret: it stays readable when
// vault.key is lost, and then says which keyfile the operator has to find.

const (
	keyField            = "encryption_key"
	keyPassphraseField  = "encryption_key_passphrase"
	keyFingerprintField = "encryption_key_fingerprint"
)

// CheckConfig checks a config as Open would, opens its keyfile, and returns the
// config to store. saved is the stored config that an edit started from, or
// empty. Secrets that this server's vault.key cannot open are accepted, so that
// the other fields can be edited.
func CheckConfig(config, saved string) (string, error) {
	var cfg, probe PBSConfig
	if err := json.Unmarshal([]byte(config), &cfg); err != nil {
		return "", fmt.Errorf("parse pbs config: %w", err)
	}
	if err := json.Unmarshal([]byte(credentials.LockedForValidation(config)), &probe); err != nil {
		return "", fmt.Errorf("parse pbs config: %w", err)
	}
	lockedKey := credentials.IsSealedValue(cfg.EncryptionKey)
	if !lockedKey && cfg.EncryptionKey != "" && credentials.IsSealedValue(cfg.EncryptionKeyPassphrase) {
		return "", errors.New("the saved passphrase of the keyfile cannot be opened with this server's vault.key: enter the passphrase again")
	}
	if cfg.EncryptionKey == "" {
		cfg.EncryptionKeyPassphrase, probe.EncryptionKeyPassphrase = "", ""
	}
	if lockedKey {
		probe.EncryptionKey, probe.EncryptionKeyPassphrase = "", ""
	}
	want := map[string]string{}
	// Vault keeps no secret that it does not use.
	if strings.TrimSpace(cfg.Username) != "" {
		want["token_secret"], probe.TokenSecret = "", ""
	} else {
		want["password"], probe.Password = "", ""
	}
	d, err := openConfig(probe)
	if err != nil {
		return "", err
	}
	defer func() { _ = d.Close() }()
	want[keyField], want[keyPassphraseField] = cfg.EncryptionKey, cfg.EncryptionKeyPassphrase
	if lockedKey {
		// A sealed key can only be the stored one: clients cannot send one.
		want[keyFingerprintField] = KeyFingerprint(saved)
	} else if want[keyFingerprintField], err = d.Client.KeyFingerprint(); err != nil {
		return "", d.Explain(err)
	}
	return withFields(config, want)
}

// withFields sets fields in a config, in every spelling that JSON decoding
// accepts. An empty value removes the field.
func withFields(config string, fields map[string]string) (string, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(config), &m); err != nil {
		return "", fmt.Errorf("parse pbs config: %w", err)
	}
	for k := range m {
		if _, ours := fields[strings.ToLower(k)]; ours {
			delete(m, k)
		}
	}
	for k, v := range fields {
		if v != "" {
			m[k], _ = json.Marshal(v) // a string always encodes
		}
	}
	raw, err := json.Marshal(m)
	return string(raw), err
}

// HasKeyfile reports whether a stored config has a keyfile, also one that this
// server's vault.key cannot open.
func HasKeyfile(config string) bool {
	var cfg PBSConfig
	return json.Unmarshal([]byte(config), &cfg) == nil && cfg.EncryptionKey != ""
}

// KeyFingerprint returns the fingerprint of the keyfile in a stored config. It is
// empty without a keyfile.
func KeyFingerprint(config string) string {
	var cfg PBSConfig
	if json.Unmarshal([]byte(config), &cfg) != nil || cfg.EncryptionKey == "" {
		return ""
	}
	return cfg.EncryptionKeyFingerprint
}

// OpenSnapshot opens the snapshot of a Restore Point. recorded is the key
// fingerprint that Vault noted when it made the backup, or empty for a backup
// without encryption. A snapshot that is protected in another way is refused,
// because somebody can have put it in the place of the real one.
func (d *Destination) OpenSnapshot(ctx context.Context, ref pbs.Ref, recorded string) (*pbs.Snapshot, error) {
	have, err := d.Client.KeyFingerprint()
	if err != nil {
		return nil, d.Explain(err)
	}
	if recorded != "" && recorded != have {
		return nil, d.Explain(&pbs.KeyError{Needed: recorded, Have: have})
	}
	s, err := d.Client.OpenSnapshot(ctx, ref)
	if err != nil {
		return nil, d.Explain(err)
	}
	if got := s.KeyFingerprint(); got != recorded {
		s.Close()
		return nil, &connectionError{
			text:  "The snapshot on Proxmox Backup Server is not the one that Vault made: " + swapText(recorded) + " Vault restores nothing from it. Check who has access to the datastore.",
			cause: pbs.ErrTampered,
		}
	}
	return s, nil
}

func swapText(recorded string) string {
	if recorded == "" {
		return "Vault made an unencrypted backup, but this one is encrypted."
	}
	return "Vault made an encrypted backup, but this one is not completely encrypted and signed with the keyfile."
}

// keyProblem is the text for an error that has to do with the keyfile, or "".
func (d *Destination) keyProblem(err error) string {
	needed := "the keyfile that made it"
	if key, ok := errors.AsType[*pbs.KeyError](err); ok && key.Needed != "" {
		needed = "the keyfile with the fingerprint " + key.Needed
	}
	switch {
	case errors.Is(err, pbs.ErrWrongKey):
		return "This backup was encrypted with another PBS keyfile than the one of this Destination. It needs " + needed +
			". Add a second Proxmox Backup Server Destination with that keyfile to restore it."
	case errors.Is(err, pbs.ErrEncrypted):
		return "This backup is encrypted, and this Destination has no PBS keyfile. Import " + needed + " in the Destination."
	case errors.Is(err, pbs.ErrTampered):
		return "The encrypted snapshot failed its integrity check, so Vault does not restore it. It is damaged, or somebody changed it on Proxmox Backup Server. Run a verify job there, and use another Restore Point."
	case errors.Is(err, pbs.ErrKeyPassphrase):
		return err.Error() + ". Enter the passphrase that proxmox-backup-client asks for with this keyfile, or none if it does not ask."
	case errors.Is(err, pbs.ErrKeyfile):
		return err.Error() + ". Import the file that proxmox-backup-client key create made, usually encryption-key.json."
	}
	return ""
}
