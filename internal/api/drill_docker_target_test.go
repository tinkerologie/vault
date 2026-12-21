package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/engine"
)

var dockerAPIVersionPrefix = regexp.MustCompile(`^/v[0-9.]+`)

// fakeTargetDocker serves a Docker API with one stopped PostgreSQL
// container, pg-drill, and no networks, and records each call.
func fakeTargetDocker(t *testing.T) *[]string {
	t.Helper()
	var calls []string
	pg := `{"Id":"abc","Name":"/pg-drill","State":{"Running":false},"Config":{"Image":"postgres:16","Env":["POSTGRES_PASSWORD=x"]},` +
		`"HostConfig":{"NetworkMode":"bridge"},"Mounts":[],"NetworkSettings":{"Networks":{}}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.47")
		w.Header().Set("Ostype", "linux")
		w.Header().Set("Content-Type", "application/json")
		p := dockerAPIVersionPrefix.ReplaceAllString(r.URL.Path, "")
		calls = append(calls, r.Method+" "+p)
		switch {
		case p == "/containers/json":
			_, _ = w.Write([]byte(`[{"Id":"abc","Names":["/pg-drill"],"Image":"postgres:16","State":"exited"}]`))
		case strings.HasPrefix(p, "/containers/abc/json"), strings.HasPrefix(p, "/containers/pg-drill/json"):
			_, _ = w.Write([]byte(pg))
		case strings.HasPrefix(p, "/containers/"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"No such container"}`))
		default:
			_, _ = w.Write([]byte(`OK`))
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	t.Setenv("DOCKER_API_VERSION", "")
	return &calls
}

// The Drill Target wiring reaches Docker through a fresh client each time
// (#856).
func TestDrillTargetDockerWiring(t *testing.T) {
	calls := fakeTargetDocker(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// pg-drill keeps its data in the container, so it is refused.
	if _, err := checkDrillTarget(ctx, "pg-drill", engine.DatabasePostgres, nil); err == nil || !strings.Contains(err.Error(), "not on a mount") {
		t.Fatalf("check = %v", err)
	}
	got, err := listDrillTargetCandidates(ctx, nil)
	if err != nil || len(got) != 1 || got[0].Name != "pg-drill" || got[0].Eligible {
		t.Fatalf("candidates = %+v, %v", got, err)
	}
	// A stopped target with no saved networks is already back; a removed
	// one needs nothing.
	if _, err := restoreInterruptedDrillTarget(ctx, engine.DrillTargetRecovery{ContainerID: "abc", ContainerName: "pg-drill"}); err != nil {
		t.Fatalf("restore = %v", err)
	}
	if _, err := restoreInterruptedDrillTarget(ctx, engine.DrillTargetRecovery{ContainerID: "gone", ContainerName: "x"}); err != nil {
		t.Fatalf("restore gone = %v", err)
	}
	for _, c := range *calls {
		if strings.HasPrefix(c, "POST") || strings.HasPrefix(c, "DELETE") {
			t.Errorf("changed Docker state: %s", c)
		}
	}
}

// Without a Docker daemon every call fails cleanly.
func TestDrillTargetDockerWiringWithoutDocker(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix:///nonexistent/vault-test-docker.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := checkDrillTarget(ctx, "pg", engine.DatabasePostgres, nil); err == nil {
		t.Error("check without Docker")
	}
	if _, err := listDrillTargetCandidates(ctx, nil); err == nil {
		t.Error("list without Docker")
	}
	if _, err := restoreInterruptedDrillTarget(ctx, engine.DrillTargetRecovery{ContainerID: "abc"}); err == nil {
		t.Error("restore without Docker")
	}
}
