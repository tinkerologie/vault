package pbs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"unicode"
)

// The causes a caller can act on. Test for them with errors.Is.
var (
	// ErrLogin means PBS does not accept the token or the password.
	ErrLogin = errors.New("login refused by Proxmox Backup Server")
	// ErrTwoFactor means the password is right, but the user also needs a second
	// factor, which Vault cannot give.
	ErrTwoFactor = errors.New("the user of Proxmox Backup Server has two-factor authentication")
	// ErrCertificate means the server's certificate is not trusted. The error
	// is a *CertificateError, which holds the fingerprint that was presented.
	ErrCertificate = errors.New("the Proxmox Backup Server certificate is not trusted")
	// ErrPermission means the token lacks a right. PBS also answers this for a
	// datastore that does not exist, unless the token has rights on every
	// datastore.
	ErrPermission = errors.New("the token has no permission for this, or the datastore does not exist")
	// ErrDatastoreMissing means PBS said that the datastore does not exist.
	ErrDatastoreMissing = errors.New("the datastore does not exist")
	// ErrNamespaceMissing means the namespace does not exist.
	ErrNamespaceMissing = errors.New("the namespace does not exist")
	// ErrOwner means the Backup Group belongs to another user or token.
	ErrOwner = errors.New("the backup group belongs to another login")
	// ErrProtected means the snapshot is protected in PBS.
	ErrProtected = errors.New("the snapshot is protected")
	// ErrSnapshotMissing means the snapshot does not exist.
	ErrSnapshotMissing = errors.New("the snapshot does not exist")
	// ErrEncrypted means the content needs a PBS keyfile, and there is none. From
	// OpenSnapshot the error is a *KeyError.
	ErrEncrypted = errors.New("the snapshot is encrypted with a PBS keyfile")
	// ErrWrongKey means the snapshot was made with another keyfile. The error is
	// a *KeyError.
	ErrWrongKey = errors.New("the snapshot was made with another PBS keyfile")
	// ErrTampered means that an encrypted or signed snapshot is not what the
	// owner of the key stored: it is damaged, or somebody changed it.
	ErrTampered = errors.New("the snapshot was changed or is damaged")
	// ErrDamaged means that a small file of a snapshot is not what the PBS
	// manifest says.
	ErrDamaged = errors.New("a file of the snapshot was changed or is damaged")
	// ErrKeyfile means the keyfile cannot be used.
	ErrKeyfile = errors.New("the PBS keyfile is not valid")
	// ErrKeyPassphrase means the passphrase does not fit the keyfile.
	ErrKeyPassphrase = errors.New("wrong passphrase for the PBS keyfile")
	// ErrCommitUnclear means that the connection failed before PBS confirmed a
	// commit, so the snapshot may exist.
	ErrCommitUnclear = errors.New("Proxmox Backup Server did not confirm the snapshot") //nolint:staticcheck // a name
	// ErrNoArchive means a session had nothing to commit.
	ErrNoArchive = errors.New("no archive was delivered")
)

// CertificateError reports a certificate that failed verification.
type CertificateError struct {
	// Presented is the SHA-256 fingerprint of the server's certificate, in the
	// form PBS shows it.
	Presented string
	// Pinned is true when a configured fingerprint did not match. It is false
	// when the certificate authorities do not know the certificate.
	Pinned bool
	// CustomCA is true when Config.CACert named the authorities.
	CustomCA bool
	// Reason says what is wrong with the certificate.
	Reason string
}

func (e *CertificateError) Error() string {
	return fmt.Sprintf("%v: %s (presented fingerprint %s)", ErrCertificate, e.Reason, e.Presented)
}

// Is makes errors.Is(err, ErrCertificate) work.
func (e *CertificateError) Is(target error) bool { return target == ErrCertificate }

// KeyError reports a snapshot that the keyfile, or the lack of one, cannot open.
type KeyError struct {
	// Needed is the fingerprint of the key that made the snapshot. PBS stores
	// it unprotected, so use it only in messages. It can be empty.
	Needed string
	// Have is the fingerprint of the keyfile that was tried, or empty.
	Have string
}

func (e *KeyError) Error() string {
	text := e.Unwrap().Error()
	if e.Needed != "" {
		text += " (fingerprint " + e.Needed + ")"
	}
	return text
}

// Unwrap makes errors.Is work with ErrEncrypted and ErrWrongKey.
func (e *KeyError) Unwrap() error {
	if e.Have == "" {
		return ErrEncrypted
	}
	return ErrWrongKey
}

// ServerError is a refusal by PBS. It unwraps to one of the causes above when
// the answer names one.
type ServerError struct {
	Status  int
	Message string
	cause   error
}

func (e *ServerError) Error() string {
	if e.cause == nil {
		return fmt.Sprintf("refused by Proxmox Backup Server (HTTP %d: %s)", e.Status, e.Message)
	}
	return fmt.Sprintf("%v (HTTP %d: %s)", e.cause, e.Status, e.Message)
}

func (e *ServerError) Unwrap() error { return e.cause }

// maxErrorText bounds the part of an error answer that is kept.
const maxErrorText = 1 << 10

// serverError classifies a refusal. PBS answers most failures with HTTP 400
// and a text, so the text decides. missing is the cause of a plain "no such
// file" answer, which depends on what the request asked for.
func serverError(resp *http.Response, missing error) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorText))
	text := strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, string(raw)))
	e := &ServerError{Status: resp.StatusCode, Message: text}
	has := func(parts ...string) bool {
		for _, p := range parts {
			if strings.Contains(text, p) {
				return true
			}
		}
		return false
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		e.cause = ErrLogin
	case has("owner check failed"):
		e.cause = ErrOwner
	case has("protected snapshot"):
		e.cause = ErrProtected
	case has("no such datastore"):
		e.cause = ErrDatastoreMissing
	case has("namespace not found"):
		e.cause = ErrNamespaceMissing
	case resp.StatusCode == http.StatusForbidden, has("no permissions on"):
		e.cause = ErrPermission
	case has("No such file or directory", "does not exist", "missing manifest"):
		e.cause = missing
	}
	return e
}

// errFileMissing is the cause for a file that a snapshot does not hold.
var errFileMissing = fmt.Errorf("the snapshot has no such file: %w", fs.ErrNotExist)
