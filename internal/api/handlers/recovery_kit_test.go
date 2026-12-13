package handlers

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/drkit"
)

func newKitHandler(t *testing.T, key []byte) *RecoveryKitHandler {
	t.Helper()
	h := NewRecoveryKitHandler(newTestDB(t), "2026.12.00", key)
	h.hostname = func() (string, error) { return "Tower", nil }
	h.now = func() time.Time { return time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC) }
	versionFile := filepath.Join(t.TempDir(), "unraid-version")
	if err := os.WriteFile(versionFile, []byte(`version="7.2.0"`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.unraidVersionPath = versionFile
	return h
}

// Without the router's guards, a request for vault.key fails closed.
func TestRecoveryKitHandlerRefusesUnguardedServerKey(t *testing.T) {
	h := newKitHandler(t, bytes.Repeat([]byte{1}, crypto.ServerKeySize))
	w := httptest.NewRecorder()
	h.Export(w, newReq(http.MethodPost, "/api/v1/recovery/kit", []byte(`{"include_server_key":true}`)))
	if w.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", w.Code)
	}
	if v, _ := h.db.GetSetting(drkit.ExportedAtSetting, ""); v != "" {
		t.Error("refused export recorded")
	}
}

func TestRecoveryKitHandlerExportsWithInjectedFacts(t *testing.T) {
	h := newKitHandler(t, nil)
	w := httptest.NewRecorder()
	req := newReq(http.MethodPost, "/api/v1/recovery/kit", nil)
	h.Export(w, req.WithContext(WithServerKeyRelease(req.Context())))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	if cd := w.Header().Get("Content-Disposition"); cd != `attachment; filename="vault-dr-kit-Tower-2026-12-13.zip"` {
		t.Errorf("Content-Disposition = %q", cd)
	}
	zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var readme string
	for _, f := range zr.File {
		if f.Name == drkit.ReadmeFile {
			rc, _ := f.Open()
			b, _ := io.ReadAll(rc)
			rc.Close()
			readme = string(b)
		}
	}
	if !strings.Contains(readme, "7.2.0") || !strings.Contains(readme, "Tower") {
		t.Errorf("README lacks the Unraid version or host:\n%s", readme)
	}
	if v, _ := h.db.GetSetting(drkit.ExportedAtSetting, ""); v != "2026-12-13T08:00:00Z" {
		t.Errorf("exported at = %q", v)
	}
}

func TestRecoveryKitHandlerHostnameFailureFallsBack(t *testing.T) {
	h := newKitHandler(t, nil)
	h.hostname = func() (string, error) { return "", errors.New("no hostname") }
	w := httptest.NewRecorder()
	h.Export(w, newReq(http.MethodPost, "/api/v1/recovery/kit", []byte(`{}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if cd := w.Header().Get("Content-Disposition"); !strings.Contains(cd, "vault-dr-kit-unraid-2026-12-13.zip") {
		t.Errorf("Content-Disposition = %q", cd)
	}
}

func TestRecoveryKitHandlerDatabaseErrorIsGeneric(t *testing.T) {
	h := newKitHandler(t, nil)
	_ = h.db.Close()
	w := httptest.NewRecorder()
	h.Export(w, newReq(http.MethodPost, "/api/v1/recovery/kit", []byte(`{}`)))
	if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "sql") {
		t.Errorf("status = %d body = %s, want a generic 500", w.Code, w.Body)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Error("error response is cacheable")
	}
}

func TestRecoveryKitHandlerRejectsBadBodies(t *testing.T) {
	h := newKitHandler(t, nil)
	for _, body := range []string{`{"include_server_key":1}`, `{"other":true}`, strings.Repeat(" ", MaxRecoveryKitRequestBytes+1)} {
		w := httptest.NewRecorder()
		h.Export(w, newReq(http.MethodPost, "/api/v1/recovery/kit", []byte(body)))
		if w.Code != http.StatusBadRequest {
			t.Errorf("body %.20q = %d, want 400", body, w.Code)
		}
	}
}

func TestParseRecoveryKitRequest(t *testing.T) {
	if req, err := ParseRecoveryKitRequest([]byte(" \n")); err != nil || req.IncludeServerKey {
		t.Errorf("blank = %+v, %v", req, err)
	}
	if req, err := ParseRecoveryKitRequest([]byte(`{"include_server_key":true}`)); err != nil || !req.IncludeServerKey {
		t.Errorf("true = %+v, %v", req, err)
	}
	if _, err := ParseRecoveryKitRequest([]byte(`{} {}`)); err == nil {
		t.Error("two objects accepted")
	}
}

// brokenClient fails every body write, as a client that hung up would.
type brokenClient struct{ *httptest.ResponseRecorder }

func (brokenClient) Write([]byte) (int, error) { return 0, errors.New("connection reset") }

func TestRecoveryKitHandlerDoesNotRecordUnsentKit(t *testing.T) {
	key := bytes.Repeat([]byte{2}, crypto.ServerKeySize)
	h := newKitHandler(t, key)
	req := newReq(http.MethodPost, "/api/v1/recovery/kit", []byte(`{"include_server_key":true}`))
	h.Export(brokenClient{httptest.NewRecorder()}, req.WithContext(WithServerKeyRelease(req.Context())))
	if v, _ := h.db.GetSetting(drkit.ExportedAtSetting, ""); v != "" {
		t.Error("a kit the daemon could not send was recorded as exported")
	}
	if v, _ := h.db.GetSetting("server_key_saved_at", ""); v != "" {
		t.Error("a vault.key the daemon could not send was recorded as copied")
	}
}

// closingClient closes the database once the kit is sent, so recording fails
// after the response: the export still succeeds and the failure is logged.
type closingClient struct {
	*httptest.ResponseRecorder
	close func()
}

func (c closingClient) Write(p []byte) (int, error) {
	n, err := c.ResponseRecorder.Write(p)
	c.close()
	return n, err
}

func TestRecoveryKitHandlerLogsRecordingFailures(t *testing.T) {
	key := bytes.Repeat([]byte{3}, crypto.ServerKeySize)
	h := newKitHandler(t, key)
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })

	rec := httptest.NewRecorder()
	req := newReq(http.MethodPost, "/api/v1/recovery/kit", []byte(`{"include_server_key":true}`))
	h.Export(closingClient{rec, func() { _ = h.db.Close() }}, req.WithContext(WithServerKeyRelease(req.Context())))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	for _, want := range []string{"recording the export", "recording the server key fingerprint", "recording the vault.key copy"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, logs.String())
		}
	}
	if bytes.Contains(logs.Bytes(), key) {
		t.Error("the server key reached the log")
	}
}
