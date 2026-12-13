package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/tinkerologie/vault/internal/dedup"
)

// savedRunning reads State.Running from a saved inspect document.
func savedRunning(t *testing.T, body []byte) bool {
	t.Helper()
	var doc struct {
		State struct{ Running bool }
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.State.Running
}

// A container a Container Group or stop_all batch stopped before its own
// backup is saved as running, so a restore starts it again; one that was
// not running is saved as it is (#800).
func TestBackupSavesTheStateBeforeTheBatchStop(t *testing.T) {
	t.Parallel()
	for _, before := range []bool{true, false} {
		settings := func() map[string]any {
			s := map[string]any{"appdata_only": false, "id": "abc123", "no_stop": true}
			if before {
				s[SettingRunningBeforeStop] = true
			}
			return s
		}

		dir := t.TempDir()
		h := &ContainerHandler{cli: newRunningMock(t, false)}
		if _, err := h.Backup(context.Background(), BackupItem{Name: "test", Settings: settings()}, dir, noopProgress); err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(filepath.Join(dir, "config.json")) // #nosec G304 -- test path
		if err != nil {
			t.Fatal(err)
		}
		if got := savedRunning(t, body); got != before {
			t.Errorf("classic: saved Running = %v, want %v", got, before)
		}

		r, _, cleanup := dedup.NewTestRepoForEngine(t)
		ch := &ContainerHandler{cli: newRunningMock(t, false)}
		id, err := ch.BackupChunked(context.Background(), BackupItem{Name: "test", Type: "container", Settings: settings()}, r, nil, noopProgress)
		if err != nil {
			cleanup()
			t.Fatal(err)
		}
		if err := r.Flush(); err != nil {
			cleanup()
			t.Fatal(err)
		}
		m, err := r.GetManifest(id)
		if err != nil {
			cleanup()
			t.Fatal(err)
		}
		chunk, err := r.Get(m.Files[containerInspectKey].Chunks[0])
		cleanup()
		if err != nil {
			t.Fatal(err)
		}
		if got := savedRunning(t, chunk); got != before {
			t.Errorf("chunked: saved Running = %v, want %v", got, before)
		}
	}
}
