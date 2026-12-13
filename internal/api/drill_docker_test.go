package api

import (
	"context"
	"testing"
	"time"
)

// With no Docker daemon the reaper reports an error and removes nothing; the
// driller factory never contacts Docker until a drill runs.
func TestDrillDockerWiringWithoutDocker(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix:///nonexistent/vault-test-docker.sock")
	if d, err := openDumpDriller(); err != nil && d != nil {
		t.Fatalf("driller = %v, %v", d, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if n, err := reapDrillContainers(ctx); err == nil || n != 0 {
		t.Fatalf("reaped %d, %v without Docker", n, err)
	}
}
