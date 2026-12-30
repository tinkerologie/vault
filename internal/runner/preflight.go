package runner

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/deststore"
)

// preflightTimeout caps how long TestConnection is allowed to take during
// a pre-flight check. Shorter than the daily health-check timeout because
// pre-flight runs in the hot path of a scheduled job — a hung remote
// should fail fast and let retry policy decide whether to try again.
const preflightTimeout = 15 * time.Second

// ErrPreflightFailed is returned when the destination's TestConnection
// returned a non-nil error within the timeout. Wraps the underlying error.
var ErrPreflightFailed = errors.New("preflight: destination unreachable")

// ErrPreflightTimeout is returned when TestConnection did not complete
// within preflightTimeout.
var ErrPreflightTimeout = errors.New("preflight: timed out")

// Preflight verifies a destination is reachable before a backup run starts.
// Opens it for a moment, runs TestConnection with a deadline,
// and returns an error wrapping either ErrPreflightFailed or
// ErrPreflightTimeout. On success returns nil.
func Preflight(ctx context.Context, dest db.StorageDestination) error {
	return preflight(ctx, dest, func(check func()) { go check() })
}

func preflight(ctx context.Context, dest db.StorageDestination, launch func(func())) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	conn, err := deststore.Connect(dest)
	if err != nil {
		return fmt.Errorf("%w: opening it: %v", ErrPreflightFailed, err)
	}
	return preflightConnection(ctx, conn, preflightTimeout, launch)
}

func preflightConnection(ctx context.Context, conn deststore.Connection, timeout time.Duration, launch func(func())) error {
	err, returned := probeConnection(ctx, conn, timeout, launch)
	if !returned {
		return err
	}
	deststore.Close(conn)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrPreflightFailed, err)
	}
	return nil
}

// probeConnection owns the connection until the caller receives the result.
// If the wait expires first, the probe closes it when it finishes.
func probeConnection(ctx context.Context, conn deststore.Connection, timeout time.Duration, launch func(func())) (err error, returned bool) {
	result := make(chan error)
	abandoned := make(chan struct{})
	defer close(abandoned)
	launch(func() {
		err := conn.TestConnection()
		select {
		case result <- err:
		case <-abandoned:
			deststore.Close(conn)
		}
	})
	select {
	case err := <-result:
		return err, true
	case <-time.After(timeout):
		return ErrPreflightTimeout, false
	case <-ctx.Done():
		return ctx.Err(), false
	}
}
