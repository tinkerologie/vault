package crypto

import (
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// Issue #1055: a passphrase of any length works, and all of it counts.
func TestPassphraseLongerThanBcryptReads(t *testing.T) {
	t.Parallel()
	for _, n := range []int{71, 72, 73, 200} {
		passphrase := strings.Repeat("a", n-1) + "b"
		hash, err := HashPassphrase(passphrase)
		if err != nil {
			t.Fatalf("%d bytes: %v", n, err)
		}
		if err := VerifyPassphrase(passphrase, hash); err != nil {
			t.Errorf("%d bytes: the passphrase itself is refused: %v", n, err)
		}
		for name, wrong := range map[string]string{
			"last byte differs": strings.Repeat("a", n), "one byte longer": passphrase + "b", "one byte shorter": passphrase[:n-1],
		} {
			if VerifyPassphrase(wrong, hash) == nil {
				t.Errorf("%d bytes: accepted a wrong passphrase (%s)", n, name)
			}
		}
	}
}

// A hash that an earlier version stored must keep working.
func TestVerifyPassphraseAcceptsStoredHashes(t *testing.T) {
	t.Parallel()
	passphrase := strings.Repeat("é", 36) // 72 bytes
	hash, err := bcrypt.GenerateFromPassword([]byte(passphrase), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyPassphrase(passphrase, string(hash)); err != nil {
		t.Error(err)
	}
}
