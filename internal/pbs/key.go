package pbs

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/pbs-plus/pxar/datastore"
	"golang.org/x/crypto/scrypt"

	"github.com/tinkerologie/vault/internal/bounded"
)

// Limits for a keyfile, which the operator imports from anywhere. The official
// client writes n=65536, r=8, p=1 for Scrypt, and 65535 rounds of PBKDF2.
const (
	maxKeyfile = 16 << 10
	maxSalt    = 1 << 10
	// maxScryptMemory is 128*n*r. The official client needs 64 MiB.
	maxScryptMemory = 128 << 20
	// maxScryptWork is n*r*p. The official client needs 2^19.
	maxScryptWork   = 1 << 21
	maxPBKDF2Rounds = 2_000_000
)

// kdfRunning allows one key derivation at a time, so that several requests
// cannot add up their memory.
var kdfRunning sync.Mutex

// key is an opened PBS keyfile.
type key struct {
	crypt       *datastore.CryptConfig
	fingerprint string
}

// keyfile is a checked PBS keyfile that is not opened yet.
type keyfile struct {
	kdf         *datastore.KeyDerivationConfig // nil without a passphrase
	data        []byte
	fingerprint string // as the file claims; may be empty
}

// parseKeyfile checks the form and the cost of a keyfile. Its errors do not
// repeat anything from the file.
func parseKeyfile(raw string) (*keyfile, error) {
	if len(raw) > maxKeyfile {
		return nil, fmt.Errorf("%w: it is too large", ErrKeyfile)
	}
	var cfg datastore.KeyConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return nil, fmt.Errorf("%w: it is not the JSON file that proxmox-backup-client makes", ErrKeyfile)
	}
	f := &keyfile{kdf: cfg.Kdf, data: cfg.Data}
	if cfg.Fingerprint != "" {
		if f.fingerprint = normalFingerprint(cfg.Fingerprint); f.fingerprint == "" {
			return nil, fmt.Errorf("%w: its fingerprint is damaged", ErrKeyfile)
		}
	}
	size, salt := sha256.Size, []byte(nil)
	if cfg.Kdf != nil {
		size += 2 * aes.BlockSize // IV and tag
		s, p := cfg.Kdf.Scrypt, cfg.Kdf.PBKDF2
		switch {
		case (s == nil) == (p == nil):
			return nil, fmt.Errorf("%w: it uses an unknown key derivation", ErrKeyfile)
		case s != nil:
			salt = s.Salt
			// Divide, because a product of large numbers wraps around.
			if s.N < 2 || s.N&(s.N-1) != 0 || s.R < 1 || s.P < 1 ||
				s.N > maxScryptMemory/128/s.R || s.N*s.R > maxScryptWork/s.P {
				return nil, fmt.Errorf("%w: its Scrypt settings are not valid or need too much memory or time", ErrKeyfile)
			}
		default:
			salt = p.Salt
			if p.Iter < 1 || p.Iter > maxPBKDF2Rounds {
				return nil, fmt.Errorf("%w: its PBKDF2 settings are not valid or need too much time", ErrKeyfile)
			}
		}
		if len(salt) == 0 || len(salt) > maxSalt {
			return nil, fmt.Errorf("%w: its salt is not valid", ErrKeyfile)
		}
	}
	if len(f.data) != size {
		return nil, fmt.Errorf("%w: its key has the wrong length", ErrKeyfile)
	}
	return f, nil
}

// open decrypts the key and compares it with the fingerprint in the file.
func (f *keyfile) open(passphrase string) (*key, error) {
	raw := f.data
	switch {
	case f.kdf == nil && passphrase != "":
		return nil, fmt.Errorf("%w: the keyfile is not protected by one", ErrKeyPassphrase)
	case f.kdf != nil && passphrase == "":
		return nil, fmt.Errorf("%w: the keyfile needs one", ErrKeyPassphrase)
	case f.kdf != nil:
		derived, err := f.derive(passphrase)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrKeyfile, err)
		}
		block, err := aes.NewCipher(derived)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrKeyfile, err)
		}
		aead, err := cipher.NewGCMWithNonceSize(block, aes.BlockSize)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrKeyfile, err)
		}
		// The file has IV, tag, key. Go wants the tag last.
		iv, tag, sealed := raw[:16], raw[16:32], raw[32:]
		if raw, err = aead.Open(nil, iv, append(append([]byte{}, sealed...), tag...), nil); err != nil {
			return nil, fmt.Errorf("%w: it does not open the keyfile", ErrKeyPassphrase)
		}
	}
	crypt, err := datastore.NewCryptConfig([32]byte(raw))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrKeyfile, err)
	}
	k := &key{crypt: crypt, fingerprint: datastore.FormatFingerprint(crypt.Fingerprint())}
	if f.fingerprint != "" && f.fingerprint != k.fingerprint {
		return nil, fmt.Errorf("%w: its key does not match its fingerprint", ErrKeyfile)
	}
	return k, nil
}

func (f *keyfile) derive(passphrase string) ([]byte, error) {
	kdfRunning.Lock()
	defer kdfRunning.Unlock()
	if s := f.kdf.Scrypt; s != nil {
		return scrypt.Key([]byte(passphrase), s.Salt, s.N, s.R, s.P, 32)
	}
	return pbkdf2.Key(sha256.New, passphrase, f.kdf.PBKDF2.Salt, f.kdf.PBKDF2.Iter, 32)
}

// normalFingerprint returns a key fingerprint in the form PBS shows it, or ""
// when it is not one.
func normalFingerprint(s string) string {
	raw, err := hex.DecodeString(strings.ReplaceAll(strings.TrimSpace(s), ":", ""))
	if err != nil || len(raw) != sha256.Size {
		return ""
	}
	return datastore.FormatFingerprint([32]byte(raw))
}

// keyOpener returns a function that opens the keyfile once, when a session or a
// check first needs it. Without a keyfile it returns nil. It is a function for
// the same reason as Client.login: printing a Client cannot show the key.
func keyOpener(raw, passphrase string) (func() (*key, error), error) {
	if raw == "" {
		if passphrase != "" {
			return nil, errors.New("a keyfile passphrase needs a keyfile")
		}
		return func() (*key, error) { return nil, nil }, nil
	}
	f, err := parseKeyfile(raw)
	if err != nil {
		return nil, err
	}
	return sync.OnceValues(func() (*key, error) { return f.open(passphrase) }), nil
}

// KeyFingerprint opens the keyfile and returns the fingerprint of its key, as
// PBS shows it. It is empty without a keyfile: snapshots are then not encrypted.
func (c *Client) KeyFingerprint() (string, error) {
	k, err := c.key()
	if err != nil || k == nil {
		return "", err
	}
	return k.fingerprint, nil
}

// The methods below are the only place where data is encrypted, decrypted or
// named by its digest. A nil key stands for no encryption.

func (k *key) mode() datastore.CryptMode {
	if k == nil {
		return datastore.CryptModeNone
	}
	return datastore.CryptModeEncrypt
}

// digest names a chunk. With a key it depends on the key, as in the official
// client: PBS cannot tell which known file a chunk belongs to, and clients with
// the same key still share chunks.
func (k *key) digest(data []byte) digest {
	if k == nil {
		return sha256.Sum256(data)
	}
	return k.crypt.ComputeDigest(data)
}

// encode compresses data, and encrypts it with a new random IV.
func (k *key) encode(dst, data []byte) ([]byte, error) {
	if k == nil {
		return datastore.EncodeCompressedBlob(dst, data)
	}
	return datastore.EncodeEncryptedBlob(dst, data, k.crypt, true)
}

// decode opens a blob. What must be encrypted and is not, or the other way
// round, is refused.
// Past max bytes the error is [bounded.ErrTooLarge], before it uses the memory.
func (k *key) decode(raw []byte, max int) ([]byte, error) {
	data, err := k.open(raw,
		func(_, raw []byte) ([]byte, error) { return datastore.DecodeBlobMax(raw, nil, max) },
		func(_, raw []byte, cc *datastore.CryptConfig) ([]byte, error) {
			return datastore.DecodeBlobMax(raw, cc, max)
		})
	if errors.Is(err, datastore.ErrBlobTooLarge) {
		return nil, bounded.ErrTooLarge
	}
	return data, err
}

// decodeChunk opens a chunk that must hold exactly size bytes. It does not use
// more memory for one that lies about it.
func (k *key) decodeChunk(raw []byte, size int) ([]byte, error) {
	return k.open(raw,
		func(_, raw []byte) ([]byte, error) { return datastore.DecodeSizedBlob(raw, nil, size) },
		func(_, raw []byte, cc *datastore.CryptConfig) ([]byte, error) {
			return datastore.DecodeSizedBlob(raw, cc, size)
		})
}

func (k *key) open(raw []byte, plain func(dst, raw []byte) ([]byte, error), sealed func(dst, raw []byte, cc *datastore.CryptConfig) ([]byte, error)) ([]byte, error) {
	encrypted := len(raw) >= 8 && datastore.IsEncryptedMagic([8]byte(raw[:8]))
	switch {
	case k == nil && encrypted:
		return nil, ErrEncrypted
	case k == nil:
		return plain(nil, raw)
	case !encrypted:
		return nil, fmt.Errorf("%w: a part of it is not encrypted", ErrTampered)
	}
	data, err := sealed(nil, raw, k.crypt)
	if err != nil {
		return nil, fmt.Errorf("%w: a part of it cannot be decrypted: %w", ErrTampered, err)
	}
	return data, nil
}
