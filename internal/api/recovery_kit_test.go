package api

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/drkit"
	"github.com/tinkerologie/vault/internal/health"
)

const recoveryKitPath = "/api/v1/recovery/kit"

func kitRequest(body, peer, host string, headers map[string]string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, recoveryKitPath, strings.NewReader(body))
	req.RemoteAddr, req.Host = peer, host
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return req
}

func kitEntries(t *testing.T, w *httptest.ResponseRecorder) map[string][]byte {
	t.Helper()
	body := w.Body.Bytes()
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("response is not a ZIP (%d %q): %v", w.Code, w.Body.String(), err)
	}
	out := map[string][]byte{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		rc.Close()
		out[f.Name] = b
	}
	return out
}

func testServerKey() []byte { return bytes.Repeat([]byte{0x6b}, crypto.ServerKeySize) }

func TestRecoveryKitExportsZipAndRecordsExport(t *testing.T) {
	database := testDB(t)
	key := testServerKey()
	srv := NewServer(database, ServerConfig{Addr: ":0", ServerKey: key, Version: "2026.12.00"})
	secret := "SENTINEL-kit-api-s3-secret"
	if _, err := database.CreateStorageDestination(db.StorageDestination{Name: "Offsite", Type: "s3",
		Config: `{"bucket":"b","region":"r","access_key":"SENTINEL-kit-api-access","secret_key":"` + secret + `"}`}); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"api_key_sealed": "SENTINEL-kit-api-key", "encryption_passphrase_sealed": "SENTINEL-kit-api-pass"} {
		if err := database.SetSetting(k, v); err != nil {
			t.Fatal(err)
		}
	}
	before := time.Now().UTC().Add(-time.Second)

	w := serve(srv, kitRequest(`{"include_server_key":false}`, loopbackPeer, daemonHost, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/zip" {
		t.Errorf("Content-Type = %q", ct)
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q", cc)
	}
	disposition := regexp.MustCompile(`^attachment; filename="vault-dr-kit-[A-Za-z0-9._-]+-\d{4}-\d{2}-\d{2}\.zip"$`)
	if cd := w.Header().Get("Content-Disposition"); !disposition.MatchString(cd) {
		t.Errorf("Content-Disposition = %q", cd)
	}
	files := kitEntries(t, w)
	for _, name := range []string{drkit.GuideFile, drkit.ManifestFile, drkit.ReadmeFile} {
		if len(files[name]) == 0 {
			t.Errorf("%s missing", name)
		}
	}
	if _, ok := files[drkit.KeyFile]; ok {
		t.Error("vault.key exported without opting in")
	}
	for name, body := range files {
		for _, s := range []string{secret, "SENTINEL-kit-api-access", "SENTINEL-kit-api-key", "SENTINEL-kit-api-pass"} {
			if bytes.Contains(body, []byte(s)) {
				t.Errorf("%s leaks %s", name, s)
			}
		}
		if bytes.Contains(body, key) {
			t.Errorf("%s contains the raw server key", name)
		}
	}
	var m drkit.Kit
	if err := json.Unmarshal(files[drkit.ManifestFile], &m); err != nil {
		t.Fatal(err)
	}
	if m.Server.VaultVersion != "2026.12.00" || m.Server.ServerKeyFingerprint != crypto.ServerKeyFingerprint(key) {
		t.Errorf("server = %+v", m.Server)
	}

	exported, _ := database.GetSetting(drkit.ExportedAtSetting, "")
	at, err := time.Parse(time.RFC3339, exported)
	if err != nil || at.Before(before) {
		t.Errorf("%s = %q, want a fresh RFC 3339 time", drkit.ExportedAtSetting, exported)
	}
	if fp, _ := database.GetSetting(db.ServerKeyFingerprintSetting, ""); fp != crypto.ServerKeyFingerprint(key) {
		t.Errorf("server_key_fingerprint = %q", fp)
	}
	if health.ServerKeyCopyRecorded(database) {
		t.Error("an export without vault.key recorded a Server Key copy")
	}
}

func TestRecoveryKitEmptyBodyMeansNoServerKey(t *testing.T) {
	srv := NewServer(testDB(t), ServerConfig{Addr: ":0", ServerKey: testServerKey()})
	w := serve(srv, kitRequest(``, loopbackPeer, daemonHost, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	if _, ok := kitEntries(t, w)[drkit.KeyFile]; ok {
		t.Error("vault.key exported for an empty body")
	}
}

func TestRecoveryKitWithServerKeyClearsAtRisk(t *testing.T) {
	database := testDB(t)
	key := testServerKey()
	srv := NewServer(database, ServerConfig{Addr: ":0", ServerKey: key})
	if err := database.SetSetting(db.ServerKeyFingerprintSetting, crypto.ServerKeyFingerprint(key)); err != nil {
		t.Fatal(err)
	}
	destID, err := database.CreateStorageDestination(db.StorageDestination{Name: "Dedup", Type: "local", DedupEnabled: true, Config: `{"path":"/mnt/x"}`})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.CreateJob(db.Job{Name: "J", Enabled: true, StorageDestID: destID}); err != nil {
		t.Fatal(err)
	}
	atRisk := func() bool {
		w := serve(srv, asLocal(httptest.NewRequest(http.MethodGet, "/api/v1/health/summary", nil)))
		var s map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil {
			t.Fatalf("health summary: %v (%s)", err, w.Body)
		}
		return s["server_key_at_risk"] == true
	}
	if !atRisk() {
		t.Fatal("precondition: server_key_at_risk should be true")
	}

	w := serve(srv, kitRequest(`{"include_server_key":true}`, loopbackPeer, daemonHost, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	files := kitEntries(t, w)
	if !bytes.Equal(files[drkit.KeyFile], key) {
		t.Error("vault.key missing or wrong")
	}
	if len(files[drkit.WarningFile]) == 0 {
		t.Error("SECURITY-WARNING.txt missing")
	}
	if atRisk() {
		t.Error("server_key_at_risk still true after exporting a kit with vault.key")
	}
}

func TestRecoveryKitServerKeyIsLocalOnly(t *testing.T) {
	database := testDB(t)
	apiKey := setTestAPIKey(t, database)
	srv := NewServer(database, ServerConfig{Addr: ":0", ServerKey: testServerKey()})
	remote := map[string]string{"X-API-Key": apiKey}

	w := serve(srv, kitRequest(`{"include_server_key":true}`, remotePeer, lanHost, remote))
	if w.Code != http.StatusForbidden {
		t.Errorf("remote API-key export with vault.key = %d, want 403", w.Code)
	}
	if v, _ := database.GetSetting(drkit.ExportedAtSetting, ""); v != "" {
		t.Error("a refused export was recorded")
	}
	if health.ServerKeyCopyRecorded(database) {
		t.Error("a refused export recorded a Server Key copy")
	}

	w = serve(srv, kitRequest(`{"include_server_key":false}`, remotePeer, lanHost, remote))
	if w.Code != http.StatusOK {
		t.Fatalf("remote API-key export without vault.key = %d, want 200: %s", w.Code, w.Body)
	}
	if _, ok := kitEntries(t, w)[drkit.KeyFile]; ok {
		t.Error("remote export contains vault.key")
	}

	if w := serve(srv, kitRequest(`{}`, remotePeer, lanHost, nil)); w.Code != http.StatusUnauthorized {
		t.Errorf("remote export with no key = %d, want 401", w.Code)
	}
}

func TestRecoveryKitRefusesAssistantKeys(t *testing.T) {
	srv := NewServer(testDB(t), ServerConfig{Addr: ":0", ServerKey: testServerKey()})
	key := issueAssistantKey(t, srv, "Kit").Key
	for _, body := range []string{`{}`, `{"include_server_key":true}`} {
		if w := serve(srv, kitRequest(body, loopbackPeer, daemonHost, map[string]string{"X-API-Key": key})); w.Code != http.StatusForbidden {
			t.Errorf("Assistant Key export %s = %d, want 403", body, w.Code)
		}
	}
}

func TestRecoveryKitServerKeyIsRateLimited(t *testing.T) {
	srv := NewServer(testDB(t), ServerConfig{Addr: ":0", ServerKey: testServerKey()})
	for i := range 7 {
		if w := serve(srv, kitRequest(`{}`, loopbackPeer, daemonHost, nil)); w.Code != http.StatusOK {
			t.Fatalf("export %d without vault.key = %d; it is not rate limited", i+1, w.Code)
		}
	}
	codes := []int{}
	for range 6 {
		codes = append(codes, serve(srv, kitRequest(`{"include_server_key":true}`, loopbackPeer, daemonHost, nil)).Code)
	}
	for i, c := range codes[:5] {
		if c != http.StatusOK {
			t.Errorf("export %d with vault.key = %d, want 200", i+1, c)
		}
	}
	if codes[5] != http.StatusTooManyRequests {
		t.Errorf("6th export with vault.key in a minute = %d, want 429", codes[5])
	}
}

// The kit and GET /settings/server-key hand out the same file, so they share
// one budget: alternating between them gives no extra copies.
func TestRecoveryKitSharesServerKeyBudget(t *testing.T) {
	srv := NewServer(testDB(t), ServerConfig{Addr: ":0", ServerKey: testServerKey()})
	for i := range 5 {
		if w := serve(srv, boundaryRequest(http.MethodGet, "/api/v1/settings/server-key", loopbackPeer, daemonHost, nil)); w.Code != http.StatusOK {
			t.Fatalf("download %d = %d", i+1, w.Code)
		}
	}
	if w := serve(srv, kitRequest(`{"include_server_key":true}`, loopbackPeer, daemonHost, nil)); w.Code != http.StatusTooManyRequests {
		t.Errorf("kit with vault.key after 5 downloads = %d, want 429", w.Code)
	}
}

func TestRecoveryKitValidatesBody(t *testing.T) {
	srv := NewServer(testDB(t), ServerConfig{Addr: ":0", ServerKey: testServerKey()})
	for _, body := range []string{`{`, `{"include_server_key":"yes"}`, `[]`, `{"include_server_key":true}{}`, `{"x":"` + strings.Repeat("a", 4096) + `"}`} {
		if w := serve(srv, kitRequest(body, loopbackPeer, daemonHost, nil)); w.Code != http.StatusBadRequest {
			t.Errorf("body %.30q = %d, want 400", body, w.Code)
		}
	}
}

func TestRecoveryKitWithoutServerKeyConfigured(t *testing.T) {
	database := testDB(t)
	srv := NewServer(database, ServerConfig{Addr: ":0"})
	if w := serve(srv, kitRequest(`{"include_server_key":true}`, loopbackPeer, daemonHost, nil)); w.Code != http.StatusServiceUnavailable {
		t.Errorf("include vault.key with none loaded = %d, want 503", w.Code)
	}
	if v, _ := database.GetSetting(drkit.ExportedAtSetting, ""); v != "" {
		t.Error("a failed export was recorded")
	}
	w := serve(srv, kitRequest(`{}`, loopbackPeer, daemonHost, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("export with no server key = %d: %s", w.Code, w.Body)
	}
	if v, _ := database.GetSetting(db.ServerKeyFingerprintSetting, ""); v != "" {
		t.Errorf("fingerprint recorded with no key: %q", v)
	}
}

func TestRecoveryKitExportTimeIsProtected(t *testing.T) {
	srv := NewServer(testDB(t), ServerConfig{Addr: ":0"})
	req := asLocal(httptest.NewRequest(http.MethodPut, "/api/v1/settings", strings.NewReader(`{"`+drkit.ExportedAtSetting+`":"2020-01-01T00:00:00Z"}`)))
	if w := serve(srv, req); w.Code != http.StatusBadRequest {
		t.Errorf("PUT %s = %d, want 400 (written only by an export)", drkit.ExportedAtSetting, w.Code)
	}
}
