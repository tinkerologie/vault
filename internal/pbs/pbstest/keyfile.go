package pbstest

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"golang.org/x/crypto/scrypt"
)

// Keyfile makes a PBS keyfile with a new random key and returns it with the
// fingerprint of the key. kdf is "none", "scrypt" or "pbkdf2", as in
// proxmox-backup-client key create. The costs are far below the usual ones.
//
// Like the server, it does not use the PXAR library.
func Keyfile(t testing.TB, kdf, passphrase string) (file, fingerprint string) {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	random := func(n int) []byte {
		b := make([]byte, n)
		_, _ = rand.Read(b) // never fails
		return b
	}
	key, salt := random(32), random(32)
	var settings any
	var derived []byte
	var err error
	switch kdf {
	case "none":
	case "scrypt":
		settings = map[string]any{"Scrypt": map[string]any{"n": 1024, "r": 8, "p": 1, "salt": salt}}
		derived, err = scrypt.Key([]byte(passphrase), salt, 1024, 8, 1, 32)
	case "pbkdf2":
		settings = map[string]any{"PBKDF2": map[string]any{"iter": 1000, "salt": salt}}
		derived, err = pbkdf2.Key(sha256.New, passphrase, salt, 1000, 32)
	default:
		t.Fatalf("unknown key derivation %q", kdf)
	}
	check(err)
	data := key
	if derived != nil {
		block, err := aes.NewCipher(derived)
		check(err)
		aead, err := cipher.NewGCMWithNonceSize(block, 16)
		check(err)
		iv := random(16)
		sealed := aead.Seal(nil, iv, key, nil)
		data = append(append(iv, sealed[32:]...), sealed[:32]...) // IV, tag, key
	}
	idKey, err := pbkdf2.Key(sha256.New, string(key), []byte("_id_key"), 10, 32)
	check(err)
	label := sha256.Sum256([]byte("Proxmox Backup Encryption Key Fingerprint"))
	sum := sha256.Sum256(append(label[:], idKey...))
	fingerprint = strings.ReplaceAll(fmt.Sprintf("% x", sum[:]), " ", ":")
	raw, err := json.Marshal(map[string]any{
		"kdf": settings, "data": data, "fingerprint": fingerprint,
		"created": "2026-12-30T00:00:00Z", "modified": "2026-12-30T00:00:00Z",
	})
	check(err)
	return string(raw), fingerprint
}
