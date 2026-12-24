package crypto

import (
	"errors"
	"fmt"
	"io"

	"filippo.io/age"
)

// DecryptReader wraps src (an age-encrypted stream) and returns a reader
// that yields the decrypted plaintext. The caller must close the returned
// ReadCloser when done.
func DecryptReader(passphrase string, src io.Reader) (io.ReadCloser, error) {
	return DecryptReaderMaxWork(passphrase, src, 0)
}

// DecryptReaderMaxWork is DecryptReader for a file that a stranger may have
// written: it refuses a scrypt work factor above maxLogN before spending the
// time and memory it asks for. Zero keeps age's own limit.
func DecryptReaderMaxWork(passphrase string, src io.Reader, maxLogN int) (io.ReadCloser, error) {
	if passphrase == "" {
		return nil, fmt.Errorf("decryption passphrase must not be empty")
	}

	identity, err := age.NewScryptIdentity(passphrase)
	if err != nil {
		return nil, fmt.Errorf("creating scrypt identity: %w", err)
	}

	if maxLogN > 0 {
		identity.SetMaxWorkFactor(maxLogN)
	}

	r, err := age.Decrypt(src, identity)
	if err != nil {
		return nil, fmt.Errorf("decrypting data: %w", err)
	}

	return io.NopCloser(r), nil
}

// IsWrongPassphrase reports whether err (from DecryptReader) means the
// supplied passphrase does not match the age file. age returns
// *NoIdentityMatchError from header parsing, before any payload is read,
// and DecryptReader wraps it with %w, so errors.As sees through the chain.
func IsWrongPassphrase(err error) bool {
	var nim *age.NoIdentityMatchError
	return errors.As(err, &nim)
}
