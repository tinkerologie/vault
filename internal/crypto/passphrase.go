package crypto

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"

	"golang.org/x/crypto/bcrypt"
)

// bcryptMaxBytes is the most input that bcrypt reads.
const bcryptMaxBytes = 72

// bcryptInput returns what bcrypt hashes for a passphrase. One that is too long
// for bcrypt goes through SHA-256 first, so that every byte counts. Shorter ones
// are used as they are, which keeps every stored hash valid.
func bcryptInput(passphrase string) []byte {
	if len(passphrase) <= bcryptMaxBytes {
		return []byte(passphrase)
	}
	sum := sha256.Sum256([]byte(passphrase))
	return []byte("sha256:" + base64.StdEncoding.EncodeToString(sum[:]))
}

// HashPassphrase hashes a passphrase using bcrypt for verify-only storage.
// The hash can later be used with VerifyPassphrase to check correctness
// without storing the plaintext passphrase.
func HashPassphrase(passphrase string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword(bcryptInput(passphrase), bcrypt.DefaultCost)
	if err != nil {
		return "", fmt.Errorf("hashing passphrase: %w", err)
	}
	return string(hash), nil
}

// VerifyPassphrase checks whether the given passphrase matches the stored
// bcrypt hash. Returns nil on success, or an error if the passphrase is wrong.
func VerifyPassphrase(passphrase, hash string) error {
	if err := bcrypt.CompareHashAndPassword([]byte(hash), bcryptInput(passphrase)); err != nil {
		return fmt.Errorf("passphrase does not match: %w", err)
	}
	return nil
}
