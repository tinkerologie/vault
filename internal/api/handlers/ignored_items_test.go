package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/tinkerologie/vault/internal/db"
)

type spyIgnoredBroadcaster struct {
	messages []map[string]any
}

func (s *spyIgnoredBroadcaster) Broadcast(data map[string]any) {
	s.messages = append(s.messages, data)
}

func newIgnoredItemsRouter(t *testing.T) (*chi.Mux, *db.DB, *spyIgnoredBroadcaster, *int) {
	t.Helper()
	d, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	broadcaster := &spyIgnoredBroadcaster{}
	flushes := 0
	h := NewIgnoredItemsHandler(d, broadcaster)
	h.SetConfigChangeHook(func() { flushes++ })

	r := chi.NewRouter()
	r.Get("/api/v1/ignored-items", h.List)
	r.Post("/api/v1/ignored-items", h.Add)
	r.Delete("/api/v1/ignored-items/{type}/{name}", h.Delete)
	return r, d, broadcaster, &flushes
}

func TestIgnoredItemsHandlerCRUDAndSideEffects(t *testing.T) {
	t.Parallel()
	r, _, broadcaster, flushes := newIgnoredItemsRouter(t)

	// Empty list returns [].
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/ignored-items", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET empty = %d, want 200", w.Code)
	}
	if strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("GET empty body = %q, want []", w.Body.String())
	}

	// Add container -> 201, flushes config and broadcasts config_changed.
	body := `{"item_type":" container ","item_name":" gluetun "}`
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/ignored-items", strings.NewReader(body)))
	if w.Code != http.StatusCreated {
		t.Fatalf("POST container = %d (%s), want 201", w.Code, w.Body.String())
	}
	var added db.IgnoredItem
	if err := json.NewDecoder(w.Body).Decode(&added); err != nil {
		t.Fatalf("decode added: %v", err)
	}
	if added.ItemType != "container" || added.ItemName != "gluetun" || added.CreatedAt.IsZero() {
		t.Fatalf("unexpected added = %+v", added)
	}
	if *flushes != 1 {
		t.Errorf("flushes = %d, want 1", *flushes)
	}
	if len(broadcaster.messages) != 1 || broadcaster.messages[0]["type"] != "config_changed" || broadcaster.messages[0]["entity"] != "ignored_items" {
		t.Errorf("broadcasts = %+v, want single config_changed/ignored_items", broadcaster.messages)
	}

	// Duplicate POST -> 200 OK idempotently without extra flush/broadcast.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/ignored-items", strings.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("duplicate POST = %d, want 200", w.Code)
	}
	if *flushes != 1 || len(broadcaster.messages) != 1 {
		t.Errorf("duplicate POST triggered extra side effects: flushes=%d broadcasts=%d", *flushes, len(broadcaster.messages))
	}

	// Add VM with spaces in name.
	vmBody := `{"item_type":"vm","item_name":"Windows 11"}`
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/ignored-items", strings.NewReader(vmBody)))
	if w.Code != http.StatusCreated {
		t.Fatalf("POST vm = %d (%s), want 201", w.Code, w.Body.String())
	}

	// GET returns both sorted.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/ignored-items", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET populated = %d, want 200", w.Code)
	}
	var listed []db.IgnoredItem
	if err := json.NewDecoder(w.Body).Decode(&listed); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listed) != 2 || listed[0].ItemName != "gluetun" || listed[1].ItemName != "Windows 11" {
		t.Fatalf("listed = %+v, want [gluetun, Windows 11]", listed)
	}

	// DELETE VM with URL-encoded space -> 200, flushes and broadcasts.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/v1/ignored-items/vm/"+url.PathEscape("Windows 11"), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("DELETE vm = %d (%s), want 200", w.Code, w.Body.String())
	}
	if *flushes != 3 || len(broadcaster.messages) != 3 {
		t.Errorf("after DELETE flushes=%d broadcasts=%d, want 3/3", *flushes, len(broadcaster.messages))
	}

	// DELETE missing -> 404.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/v1/ignored-items/vm/"+url.PathEscape("Windows 11"), nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("DELETE missing = %d, want 404", w.Code)
	}
}

func TestIgnoredItemsHandlerValidation(t *testing.T) {
	t.Parallel()
	r, _, _, _ := newIgnoredItemsRouter(t)

	longName := strings.Repeat("a", 256)
	badPayloads := []struct {
		name string
		body string
	}{
		{"invalid json", `{`},
		{"unsupported folder type", `{"item_type":"folder","item_name":"/mnt/user/docs"}`},
		{"unsupported flash type", `{"item_type":"flash","item_name":"Flash Drive"}`},
		{"empty type", `{"item_type":"","item_name":"plex"}`},
		{"empty name", `{"item_type":"container","item_name":""}`},
		{"whitespace name", `{"item_type":"container","item_name":"   "}`},
		{"too long name", `{"item_type":"container","item_name":"` + longName + `"}`},
		{"control char newline", `{"item_type":"container","item_name":"foo\nbar"}`},
		{"control char nul", `{"item_type":"container","item_name":"foo\u0000bar"}`},
		{"control char del", `{"item_type":"container","item_name":"foo\u007fbar"}`},
		{"slash in name", `{"item_type":"container","item_name":"foo/bar"}`},
	}

	for _, tc := range badPayloads {
		t.Run("POST/"+tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/ignored-items", bytes.NewBufferString(tc.body)))
			if w.Code != http.StatusBadRequest {
				t.Errorf("POST %s = %d (%s), want 400", tc.name, w.Code, w.Body.String())
			}
		})
	}

	t.Run("POST/invalid utf8", func(t *testing.T) {
		if _, _, msg := validateIgnoredItem("container", string([]byte{0xff, 0xfe})); msg == "" {
			t.Error("expected validation error for invalid UTF-8")
		}
	})

	t.Run("DELETE/invalid type", func(t *testing.T) {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/v1/ignored-items/folder/docs", nil))
		if w.Code != http.StatusBadRequest {
			t.Errorf("DELETE invalid type = %d, want 400", w.Code)
		}
	})

	t.Run("DELETE/rawpath percent encoded name", func(t *testing.T) {
		// Pre-add a VM with '%' in its name or verify RawPath decoding works cleanly.
		addReq := httptest.NewRequest(http.MethodPost, "/api/v1/ignored-items", strings.NewReader(`{"item_type":"vm","item_name":"test 100%"}`))
		addW := httptest.NewRecorder()
		r.ServeHTTP(addW, addReq)
		if addW.Code != http.StatusCreated {
			t.Fatalf("POST vm with percent = %d (%s)", addW.Code, addW.Body.String())
		}
		delReq := httptest.NewRequest(http.MethodDelete, "/api/v1/ignored-items/vm/test%20100%25", nil)
		delReq.URL.RawPath = "/api/v1/ignored-items/vm/test%20100%25"
		delW := httptest.NewRecorder()
		r.ServeHTTP(delW, delReq)
		if delW.Code != http.StatusOK {
			t.Fatalf("DELETE vm with rawpath = %d (%s), want 200", delW.Code, delW.Body.String())
		}
	})

	t.Run("DELETE/malformed escape in RawPath", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/ignored-items/container/bad", nil)
		req.URL.RawPath = "/api/v1/ignored-items/container/%ZZ"
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("type", "container")
		rctx.URLParams.Add("name", "%ZZ")
		req = req.WithContext(req.Context())
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Errorf("DELETE malformed rawpath = %d, want 400", w.Code)
		}
	})
}

func TestIgnoredItemsHandlerDBClosedReturns500(t *testing.T) {
	t.Parallel()
	r, d, _, _ := newIgnoredItemsRouter(t)
	_ = d.Close()

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/ignored-items", nil))
	if w.Code != http.StatusInternalServerError {
		t.Errorf("GET closed DB = %d, want 500", w.Code)
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/ignored-items", strings.NewReader(`{"item_type":"container","item_name":"plex"}`)))
	if w.Code != http.StatusInternalServerError {
		t.Errorf("POST closed DB = %d, want 500", w.Code)
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/v1/ignored-items/container/plex", nil))
	if w.Code != http.StatusInternalServerError {
		t.Errorf("DELETE closed DB = %d, want 500", w.Code)
	}
}
