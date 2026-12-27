package destinations

import "errors"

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
