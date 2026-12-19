package cli

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/iconcache"
	"github.com/tinkerologie/vault/internal/scheduler"
)

// The icon fetcher runs with the daemon and Join waits for it to stop
// (#949).
func TestDaemonWorkersRunAndStopIconFetcher(t *testing.T) {
	d := openTestDB(t)
	icons := &fakeDrillSchedule{running: make(chan struct{}), stopped: make(chan struct{})}
	ctx, cancel := context.WithCancel(t.Context())
	shutdown := daemonWorkers{scheduler: scheduler.New(d, func(int64) {}), icons: icons}.start(ctx)
	select {
	case <-icons.running:
	case <-time.After(5 * time.Second):
		t.Fatal("icon fetcher did not start")
	}
	cancel()
	shutdown.WaitForDispatch()
	shutdown.Join()
	select {
	case <-icons.stopped:
	default:
		t.Fatal("Join returned before the icon fetcher stopped")
	}
}

func TestIconSourcesListsContainersByName(t *testing.T) {
	got, err := iconSources(func(context.Context) (map[string]string, error) {
		return map[string]string{"sonarr": "https://a/s.png", "Influxdb": "https://b/i.png"}, nil
	})(context.Background())
	want := []iconcache.Source{{Name: "Influxdb", URL: "https://b/i.png"}, {Name: "sonarr", URL: "https://a/s.png"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("iconSources = %v, %v; want %v", got, err, want)
	}
	if _, err := iconSources(func(context.Context) (map[string]string, error) {
		return nil, errors.New("docker down")
	})(context.Background()); err == nil {
		t.Error("iconSources must report a listing error")
	}
}
