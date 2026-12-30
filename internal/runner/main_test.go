package runner

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/engine"
)

// TestMain answers the health check of a restarted container at once. The real
// check polls Docker every 2 seconds for up to a minute, and the tests of this
// package have no Docker. internal/engine tests the real check.
func TestMain(m *testing.M) {
	dockerContainerHealth = func(ctx context.Context, _, name string, _ time.Duration) (*engine.HealthCheckResult, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return &engine.HealthCheckResult{ContainerName: name, Status: "healthy"}, nil
	}
	os.Exit(m.Run())
}
