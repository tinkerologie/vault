package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

func TestIgnoredItemsRoutesReplicaGuardAndConfigHook(t *testing.T) {
	t.Parallel()

	t.Run("daemon allows CRUD and triggers config change hook", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		srv := NewServer(d, ServerConfig{Addr: ":0", ReadOnly: false})
		flushes := 0
		srv.SetConfigChangeHook(func() { flushes++ })

		req := boundaryRequest(http.MethodPost, "/api/v1/ignored-items", loopbackPeer, daemonHost, nil)
		req.Body = http.NoBody
		// Use a real body via serve helper.
		postReq, _ := http.NewRequest(http.MethodPost, "http://"+daemonHost+"/api/v1/ignored-items", strings.NewReader(`{"item_type":"container","item_name":"gluetun"}`))
		postReq.RemoteAddr = loopbackPeer
		postReq.Host = daemonHost
		w := serve(srv, postReq)
		if w.Code != http.StatusCreated {
			t.Fatalf("POST /ignored-items = %d (%s), want 201", w.Code, w.Body.String())
		}
		if flushes != 1 {
			t.Errorf("flushes after POST = %d, want 1", flushes)
		}

		// GET /health/summary reflects ignored_keys.
		sumW := serve(srv, boundaryRequest(http.MethodGet, "/api/v1/health/summary", loopbackPeer, daemonHost, nil))
		if sumW.Code != http.StatusOK {
			t.Fatalf("GET /health/summary = %d, want 200", sumW.Code)
		}
		var sum map[string]any
		if err := json.NewDecoder(sumW.Body).Decode(&sum); err != nil {
			t.Fatalf("decode summary: %v", err)
		}
		keys, _ := sum["ignored_keys"].([]any)
		if len(keys) != 1 || keys[0] != "container:gluetun" {
			t.Fatalf("summary ignored_keys = %#v, want [container:gluetun]", sum["ignored_keys"])
		}

		// DELETE removes item and flushes config.
		delW := serve(srv, boundaryRequest(http.MethodDelete, "/api/v1/ignored-items/container/gluetun", loopbackPeer, daemonHost, nil))
		if delW.Code != http.StatusOK {
			t.Fatalf("DELETE /ignored-items = %d (%s), want 200", delW.Code, delW.Body.String())
		}
		if flushes != 2 {
			t.Errorf("flushes after DELETE = %d, want 2", flushes)
		}
	})

	t.Run("replica allows GET and blocks POST and DELETE", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		if _, _, err := d.AddIgnoredItem("container", "gluetun"); err != nil {
			t.Fatalf("seed ignored item: %v", err)
		}
		srv := NewServer(d, ServerConfig{Addr: ":0", ReadOnly: true})

		getW := serve(srv, boundaryRequest(http.MethodGet, "/api/v1/ignored-items", loopbackPeer, daemonHost, nil))
		if getW.Code != http.StatusOK {
			t.Fatalf("replica GET /ignored-items = %d, want 200", getW.Code)
		}
		var items []db.IgnoredItem
		if err := json.NewDecoder(getW.Body).Decode(&items); err != nil || len(items) != 1 {
			t.Fatalf("replica GET body = %+v (err=%v), want 1 item", items, err)
		}

		postReq, _ := http.NewRequest(http.MethodPost, "http://"+daemonHost+"/api/v1/ignored-items", strings.NewReader(`{"item_type":"container","item_name":"other"}`))
		postReq.RemoteAddr = loopbackPeer
		postReq.Host = daemonHost
		postW := serve(srv, postReq)
		if postW.Code != http.StatusForbidden {
			t.Fatalf("replica POST /ignored-items = %d, want 403", postW.Code)
		}

		delW := serve(srv, boundaryRequest(http.MethodDelete, "/api/v1/ignored-items/container/gluetun", loopbackPeer, daemonHost, nil))
		if delW.Code != http.StatusForbidden {
			t.Fatalf("replica DELETE /ignored-items = %d, want 403", delW.Code)
		}
	})
}
