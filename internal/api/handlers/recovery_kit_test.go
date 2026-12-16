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
	"github.com/tinkerologie/vault/internal/db"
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

func TestRecoveryKitRecordsExportTimeFingerprintAndStatus(t *testing.T) {
	keyA := bytes.Repeat([]byte{0x11}, crypto.ServerKeySize)
	keyB := bytes.Repeat([]byte{0x22}, crypto.ServerKeySize)
	h := newKitHandler(t, keyA)

	// Never exported.
	st, err := ReadRecoveryKitStatus(h.db)
	if err != nil {
		t.Fatalf("ReadRecoveryKitStatus (never): %v", err)
	}
	if st.Status != RecoveryKitStatusNever || st.ExportedAt != nil || st.MatchesCurrentServerKey != nil {
		t.Fatalf("never = %+v", st)
	}

	// Export with keyA records the export-time fingerprint.
	w := httptest.NewRecorder()
	h.Export(w, newReq(http.MethodPost, "/api/v1/recovery/kit", []byte(`{}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("export status = %d: %s", w.Code, w.Body)
	}
	fpA := crypto.ServerKeyFingerprint(keyA)
	if got, _ := h.db.GetSetting(DRKitExportedFingerprintSetting, ""); got != fpA {
		t.Fatalf("exported fingerprint = %q, want %q", got, fpA)
	}

	st, err = ReadRecoveryKitStatus(h.db)
	if err != nil {
		t.Fatalf("ReadRecoveryKitStatus (current): %v", err)
	}
	if st.Status != RecoveryKitStatusCurrent || st.ExportedAt == nil || *st.ExportedAt != "2026-12-13T08:00:00Z" ||
		st.MatchesCurrentServerKey == nil || !*st.MatchesCurrentServerKey {
		t.Fatalf("current = %+v", st)
	}

	// Simulate daemon restart with a different Server Key (keyB): daemon writes
	// server_key_fingerprint, but dr_kit_exported_fingerprint stays fpA.
	fpB := crypto.ServerKeyFingerprint(keyB)
	if err := h.db.SetSetting(db.ServerKeyFingerprintSetting, fpB); err != nil {
		t.Fatal(err)
	}
	st, err = ReadRecoveryKitStatus(h.db)
	if err != nil {
		t.Fatalf("ReadRecoveryKitStatus (stale): %v", err)
	}
	if st.Status != RecoveryKitStatusStale || st.ExportedAt == nil || *st.ExportedAt != "2026-12-13T08:00:00Z" ||
		st.MatchesCurrentServerKey == nil || *st.MatchesCurrentServerKey {
		t.Fatalf("stale = %+v", st)
	}

	// Another daemon restart with keyB still reports stale.
	if err := h.db.SetSetting(db.ServerKeyFingerprintSetting, fpB); err != nil {
		t.Fatal(err)
	}
	st, err = ReadRecoveryKitStatus(h.db)
	if err != nil || st.Status != RecoveryKitStatusStale {
		t.Fatalf("after second restart = %+v, err=%v; want stale", st, err)
	}

	// Keyless export clears the previous export-time fingerprint -> unknown.
	h.serverKey = nil
	w = httptest.NewRecorder()
	h.Export(w, newReq(http.MethodPost, "/api/v1/recovery/kit", []byte(`{}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("keyless export status = %d", w.Code)
	}
	if got, _ := h.db.GetSetting(DRKitExportedFingerprintSetting, ""); got != "" {
		t.Fatalf("exported fingerprint after keyless export = %q, want empty", got)
	}
	st, err = ReadRecoveryKitStatus(h.db)
	if err != nil || st.Status != RecoveryKitStatusUnknown || st.MatchesCurrentServerKey != nil {
		t.Fatalf("after keyless export = %+v, err=%v; want unknown", st, err)
	}

	// Invalid timestamp in dr_kit_exported_at is treated as never exported.
	if err := h.db.SetSetting(drkit.ExportedAtSetting, "not-a-timestamp"); err != nil {
		t.Fatal(err)
	}
	st, err = ReadRecoveryKitStatus(h.db)
	if err != nil || st.Status != RecoveryKitStatusNever || st.ExportedAt != nil {
		t.Fatalf("malformed exported_at = %+v, err=%v; want never", st, err)
	}

	// Protected setting cannot be overwritten via PUT /api/v1/settings.
	if !protectedSettingKeys[DRKitExportedFingerprintSetting] {
		t.Errorf("%s is not in protectedSettingKeys", DRKitExportedFingerprintSetting)
	}

	// Closed DB propagates error cleanly.
	_ = h.db.Close()
	if _, err := ReadRecoveryKitStatus(h.db); err == nil {
		t.Fatal("expected error reading recovery kit status from closed DB")
	}

	// Keyless export logs clearing failure when DB closes right after response.
	h2 := newKitHandler(t, nil)
	var logs bytes.Buffer
	prevLog := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prevLog) })
	rec := httptest.NewRecorder()
	h2.Export(closingClient{rec, func() { _ = h2.db.Close() }}, newReq(http.MethodPost, "/api/v1/recovery/kit", []byte(`{}`)))
	if !strings.Contains(logs.String(), "clearing the exported server key fingerprint") {
		t.Errorf("log lacks keyless clear error:\n%s", logs.String())
	}
}
