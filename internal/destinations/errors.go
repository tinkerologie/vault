package destinations

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ValidationError reports caller-supplied input that Destination Intake
// refused. Its message is safe to show to the caller.
type ValidationError struct {
	// Field names the Destination field at fault.
	Field   string
	Message string
	// Err is the cause when another validator refused the input.
	Err error
}

func (e *ValidationError) Error() string { return e.Message }

func (e *ValidationError) Unwrap() error { return e.Err }

func invalid(field, message string) error {
	return &ValidationError{Field: field, Message: message}
}

func invalidCause(field string, cause error) error {
	return &ValidationError{Field: field, Message: cause.Error(), Err: cause}
}

// ErrNotFound is returned when the Destination does not exist or cannot be read.
var ErrNotFound = errors.New("storage destination not found")

// ErrReadOnlyLegacy refuses a change to a read-only legacy Destination, which
// holds imported history (ADR 0013).
var ErrReadOnlyLegacy = errors.New("read-only legacy storage destinations cannot be modified")

// ErrReadOnlyLegacyDelete refuses to delete a read-only legacy Destination.
var ErrReadOnlyLegacyDelete = errors.New("read-only legacy storage destinations cannot be deleted")

// ErrBusy refuses a delete while other work holds the Destination (ADR 0006).
var ErrBusy = errors.New("storage destination is in use by a backup, import or maintenance task; try again when it finishes")

// ErrLocationEmptying refuses a location whose backup files are being deleted
// together with another Destination.
var ErrLocationEmptying = errors.New("the backup files in this location are being deleted with another storage destination; try again when that finishes")

// ErrNoRunner is returned when there is no Runner to delete backup files.
var ErrNoRunner = errors.New("runner not configured")

// KeyfileInUseError refuses to remove or replace the PBS keyfile of a Destination
// (#1126). Its message is safe to show to the caller.
type KeyfileInUseError struct {
	// Jobs are the encrypted Jobs that use the Destination.
	Jobs []string
	// RestorePoints counts those that cannot be restored without their keyfile.
	RestorePoints int
}

func (e *KeyfileInUseError) Error() string {
	var why []string
	if n := len(e.Jobs); n > 0 {
		names := make([]string, min(n, 5))
		for i := range names {
			names[i] = strconv.Quote(e.Jobs[i])
		}
		list := strings.Join(names, ", ")
		if n > len(names) {
			list += fmt.Sprintf(" and %d more", n-len(names))
		}
		why = append(why, "these encrypted Jobs use the Destination: "+list)
	}
	if e.RestorePoints > 0 {
		why = append(why, fmt.Sprintf("%d Restore Point(s) can only be restored with their own keyfile", e.RestorePoints))
	}
	return "the PBS keyfile cannot be removed or replaced, because " + strings.Join(why, ", and ") +
		". To use another keyfile, add a second Proxmox Backup Server Destination"
}

// InUseError refuses to delete a Destination that Jobs use as their Primary or
// that still holds Restore Points (#857). SecondaryJobs alone do not refuse it.
type InUseError struct {
	PrimaryJobs   int
	SecondaryJobs int
	RestorePoints int
}

func (e *InUseError) Error() string {
	if e.PrimaryJobs > 0 {
		return fmt.Sprintf("%d jobs still reference it", e.PrimaryJobs)
	}
	return fmt.Sprintf("it still holds %d restore points", e.RestorePoints)
}
