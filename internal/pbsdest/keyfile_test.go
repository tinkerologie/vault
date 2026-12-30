package pbsdest_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
	"github.com/tinkerologie/vault/internal/pbsdest"
)

func fields(t *testing.T, config string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(config), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func check(t *testing.T, config, saved string) string {
	t.Helper()
	out, err := pbsdest.CheckConfig(config, saved)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestCheckConfigWorksOutTheFingerprint(t *testing.T) {
	srv := pbstest.New(t)
	file, fingerprint := pbstest.Keyfile(t, "scrypt", "pass")
	_, other := pbstest.Keyfile(t, "none", "")

	saved := check(t, config(t, srv, map[string]any{
		"encryption_key": file, "encryption_key_passphrase": "pass", "encryption_key_fingerprint": other,
	}), "")
	if got := pbsdest.KeyFingerprint(saved); got != fingerprint || !pbsdest.HasKeyfile(saved) {
		t.Errorf("fingerprint %q, want %q", got, fingerprint)
	}

	// JSON decoding ignores case, so another spelling must not stay beside ours.
	spelled := fields(t, check(t, config(t, srv, map[string]any{
		"Encryption_Key": file, "ENCRYPTION_KEY_PASSPHRASE": "pass", "Encryption_key_fingerprint": other,
	}), ""))
	for k := range spelled {
		if k != strings.ToLower(k) {
			t.Errorf("the config keeps %s", k)
		}
	}
	if spelled["encryption_key_fingerprint"] != fingerprint {
		t.Errorf("fingerprint = %v", spelled["encryption_key_fingerprint"])
	}

	bare := check(t, config(t, srv, map[string]any{
		"encryption_key": "", "encryption_key_passphrase": "left over", "encryption_key_fingerprint": other,
	}), saved)
	if strings.Contains(bare, "encryption_key") || pbsdest.HasKeyfile(bare) || pbsdest.KeyFingerprint(bare) != "" {
		t.Errorf("without a keyfile = %s", bare)
	}
	if pbsdest.KeyFingerprint("nonsense") != "" || pbsdest.HasKeyfile("nonsense") {
		t.Error("a broken config has a keyfile")
	}
	if _, err := pbsdest.CheckConfig("nonsense", ""); err == nil {
		t.Error("CheckConfig accepted a broken config")
	}
}

func TestKeyfileProblemsNameTheRemedy(t *testing.T) {
	srv := pbstest.New(t)
	file, _ := pbstest.Keyfile(t, "pbkdf2", "pass")
	for name, tc := range map[string]struct{ file, passphrase, want string }{
		"no keyfile":         {"hello", "", "proxmox-backup-client key create"},
		"wrong passphrase":   {file, "not-this-one", "Enter the passphrase"},
		"missing passphrase": {file, "", "Enter the passphrase"},
	} {
		cfg := config(t, srv, map[string]any{"encryption_key": tc.file, "encryption_key_passphrase": tc.passphrase})
		_, err := pbsdest.CheckConfig(cfg, "")
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "not-this-one") {
			t.Errorf("%s: %v", name, err)
		}
		if d, err := pbsdest.Open(cfg); err == nil {
			if err = d.TestConnection(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s: connection test: %v", name, err)
			}
			_ = d.Close()
		}
	}
}

// After the loss of vault.key the other fields can still be edited, and the
// fingerprint still says which keyfile the operator has to find.
func TestLockedKeyfile(t *testing.T) {
	srv := pbstest.New(t)
	file, fingerprint := pbstest.Keyfile(t, "scrypt", "pass")
	key := []byte("0123456789abcdef0123456789abcdef")
	saved := check(t, config(t, srv, map[string]any{"encryption_key": file, "encryption_key_passphrase": "pass"}), "")
	sealed, err := credentials.Seal(key, saved)
	if err != nil {
		t.Fatal(err)
	}
	// The quote is not in base64, so a sealed value never matches by chance.
	for _, secret := range []string{`pass"`, `kdf\"`} {
		if !strings.Contains(saved, secret) || strings.Contains(sealed, secret) {
			t.Errorf("the stored config contains %s: %s", secret, sealed)
		}
	}
	edited := fields(t, sealed)
	_, edited["encryption_key_fingerprint"] = pbstest.Keyfile(t, "none", "") // sent by a client
	edited["namespace"] = "x"
	raw, _ := json.Marshal(edited)
	if got := pbsdest.KeyFingerprint(check(t, string(raw), sealed)); got != fingerprint {
		t.Errorf("fingerprint = %q, want %q", got, fingerprint)
	}
	// A new keyfile does not go with a passphrase that nobody can read.
	edited["encryption_key"] = file
	raw, _ = json.Marshal(edited)
	if _, err := pbsdest.CheckConfig(string(raw), sealed); err == nil || !strings.Contains(err.Error(), "enter the passphrase again") {
		t.Errorf("error = %v", err)
	}
	// One with a new passphrase does.
	edited["encryption_key_passphrase"], edited["token_secret"] = "pass", srv.TokenSecret
	raw, _ = json.Marshal(edited)
	check(t, string(raw), sealed)
}

func addArchive(t *testing.T, b *pbs.Backup) error {
	if _, err := b.AddArchive(t.Context(), "a", pbs.Dir(t.TempDir())); err != nil {
		return err
	}
	return b.Commit(t.Context())
}

func TestOpenSnapshotComparesWithTheRecord(t *testing.T) {
	srv := pbstest.New(t)
	file, fingerprint := pbstest.Keyfile(t, "none", "")
	otherFile, otherPrint := pbstest.Keyfile(t, "none", "")
	keyed := open(t, config(t, srv, map[string]any{"encryption_key": file}))
	other := open(t, config(t, srv, map[string]any{"encryption_key": otherFile}))
	bare := open(t, config(t, srv, nil))

	store := func(d *pbsdest.Destination, at int64) pbs.Ref {
		ref := pbs.Ref{Group: pbs.Group{ID: "job"}, Time: at}
		b, err := d.Client.StartBackup(t.Context(), ref)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		if err := addArchive(t, b); err != nil {
			t.Fatal(err)
		}
		return ref
	}
	encrypted, plain := store(keyed, 1_700_000_000), store(bare, 1_700_000_100)

	for name, tc := range map[string]struct {
		d        *pbsdest.Destination
		ref      pbs.Ref
		recorded string
		want     error
		text     string
	}{
		"encrypted":                    {keyed, encrypted, fingerprint, nil, ""},
		"unencrypted":                  {keyed, plain, "", nil, ""},
		"unencrypted without keyfile":  {bare, plain, "", nil, ""},
		"no keyfile":                   {bare, encrypted, fingerprint, pbs.ErrEncrypted, "Import the keyfile with the fingerprint " + fingerprint},
		"another keyfile":              {other, encrypted, fingerprint, pbs.ErrWrongKey, "Add a second Proxmox Backup Server Destination"},
		"other keyfile in the record":  {keyed, encrypted, otherPrint, pbs.ErrWrongKey, otherPrint},
		"swapped for an unencrypted":   {keyed, plain, fingerprint, pbs.ErrTampered, "is not the one that Vault made"},
		"swapped for an encrypted one": {keyed, encrypted, "", pbs.ErrTampered, "is not the one that Vault made"},
	} {
		s, err := tc.d.OpenSnapshot(t.Context(), tc.ref, tc.recorded)
		if err == nil {
			s.Close()
		}
		if !errors.Is(err, tc.want) || err != nil && !strings.Contains(err.Error(), tc.text) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
