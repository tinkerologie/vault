package crypto

import (
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/base64"
	"fmt"

	"golang.org/x/crypto/bcrypt"
)

// bcryptMaxBytes is the most input that bcrypt reads.
const bcryptMaxBytes = 72

// longPassphraseIterations is the PBKDF2 work for a passphrase that bcrypt
// cannot read in full.
const longPassphraseIterations = 100_000

// bcryptInput returns what bcrypt hashes for a passphrase. One that is too long
// for bcrypt is shortened with PBKDF2 first, so that every byte counts. bcrypt
// adds the random salt. Shorter ones are used as they are, which keeps every
// stored hash valid.
func bcryptInput(passphrase string) ([]byte, error) {
	if len(passphrase) <= bcryptMaxBytes {
		return []byte(passphrase), nil
	}
	key, err := pbkdf2.Key(sha256.New, passphrase, []byte("vault long passphrase"), longPassphraseIterations, sha256.Size)
	if err != nil {
		return nil, fmt.Errorf("shortening passphrase: %w", err)
	}
	return []byte("pbkdf2:" + base64.StdEncoding.EncodeToString(key)), nil
}

// HashPassphrase hashes a passphrase using bcrypt for verify-only storage.
// The hash can later be used with VerifyPassphrase to check correctness
// without storing the plaintext passphrase.
func HashPassphrase(passphrase string) (string, error) {
	input, err := bcryptInput(passphrase)
	if err != nil {
		return "", err
	}
	hash, err := bcrypt.GenerateFromPassword(input, bcrypt.DefaultCost)
	if err != nil {
		return "", fmt.Errorf("hashing passphrase: %w", err)
	}
	return string(hash), nil
}

// VerifyPassphrase checks whether the given passphrase matches the stored
// bcrypt hash. Returns nil on success, or an error if the passphrase is wrong.
func VerifyPassphrase(passphrase, hash string) error {
	input, err := bcryptInput(passphrase)
	if err != nil {
		return err
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), input); err != nil {
		return fmt.Errorf("passphrase does not match: %w", err)
	}
	return nil
}
