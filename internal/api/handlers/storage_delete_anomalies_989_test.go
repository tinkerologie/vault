package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/ws"
)

// Deleting a Destination resolves its open Anomalies, so clients showing them
// must refetch (#989).
func TestStorageDeleteTellsClientsItsAnomaliesResolved(t *testing.T) {
	t.Parallel()
	d := newTestDB(t)
	cfg, _ := json.Marshal(map[string]string{"path": t.TempDir()})
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "going", Type: "local", Config: string(cfg)})
	if err != nil {
		t.Fatal(err)
	}
	hub := ws.NewHub()
	go hub.Run()
	t.Cleanup(hub.Stop)
	h := newTestStorageHandler(d, runner.New(d, hub, nil), nil)

	srv := httptest.NewServer(http.HandlerFunc(hub.HandleWS))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })

	id := strconv.FormatInt(destID, 10)
	w := httptest.NewRecorder()
	h.Delete(w, reqWithID(http.MethodDelete, "/api/v1/storage/"+id, id, nil))
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body: %s", w.Code, w.Body.String())
	}
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("no anomaly.bulk_resolved event: %v", err)
		}
		var ev struct {
			Type string `json:"type"`
			Data struct {
				DestinationID int64 `json:"destination_id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Type != "anomaly.bulk_resolved" {
			continue
		}
		if ev.Data.DestinationID != destID {
			t.Errorf("destination_id = %d, want %d", ev.Data.DestinationID, destID)
		}
		return
	}
}
