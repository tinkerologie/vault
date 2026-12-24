package handlers

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/health"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/storage"
)

// TestGetServerKeyDownload checks vault.key is served as the raw 32-byte
// file, never cached, and refused when the server has no key.
func TestGetServerKeyDownload(t *testing.T) {
	h := newTestSettingsHandler(t)
	w := httptest.NewRecorder()
	h.GetServerKey(w, httptest.NewRequest(http.MethodGet, "/api/v1/settings/server-key", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", w.Code, w.Body.String())
	}
	if !bytes.Equal(w.Body.Bytes(), h.serverKey) || w.Body.Len() != 32 {
		t.Fatalf("body is %d bytes, want the 32-byte server key", w.Body.Len())
	}
	for header, want := range map[string]string{
		"Content-Type":        "application/octet-stream",
		"Content-Disposition": `attachment; filename="vault.key"`,
		"Cache-Control":       "no-store",
		"Content-Length":      "32",
	} {
		if got := w.Header().Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}

	// The download is recorded with the key's fingerprint, so the "save a copy"
	// caution clears for this key only (#714).
	saved, _ := h.db.GetSetting(health.ServerKeySavedSetting, "")
	if !strings.HasSuffix(saved, " "+crypto.ServerKeyFingerprint(h.serverKey)) {
		t.Errorf("the download was recorded as %q, want a timestamp and this key's fingerprint", saved)
	}

	h.serverKey = nil
	w = httptest.NewRecorder()
	h.GetServerKey(w, httptest.NewRequest(http.MethodGet, "/api/v1/settings/server-key", nil))
	if w.Code != http.StatusServiceUnavailable || w.Body.Len() == 32 {
		t.Fatalf("no key: status %d", w.Code)
	}
}

// foreignDedupDest creates a dedup destination initialised by another server
// (key 0x11), optionally with a passphrase escrow.
func foreignDedupDest(t *testing.T, d *db.DB, escrowPass string) db.StorageDestination {
	t.Helper()
	dest := seedDedupDest(t, d)
	adapter, err := storage.NewAdapter(dest.Type, dest.Config)
	if err != nil {
		t.Fatal(err)
	}
	defer storage.CloseAdapter(adapter)
	repo, err := dedup.InitRepo(d, adapter, dest.ID, bytes.Repeat([]byte{0x11}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if escrowPass != "" {
		if _, err := repo.EnsurePassphraseEscrow(escrowPass); err != nil {
			t.Fatal(err)
		}
	}
	return dest
}

func postRewrap(t *testing.T, h *StorageHandler, body string) map[int64]runner.DedupKeyResult {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/storage/dedup-keys/rewrap", strings.NewReader(body))
	if body == "" {
		req.ContentLength = 0
	}
	w := httptest.NewRecorder()
	h.RewrapDedupKeys(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", w.Code, w.Body.String())
	}
	var resp struct {
		Destinations []runner.DedupKeyResult `json:"destinations"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	out := map[int64]runner.DedupKeyResult{}
	for _, r := range resp.Destinations {
		out[r.StorageID] = r
	}
	return out
}

// TestRewrapDedupKeysEndpoint walks the Recovery wizard's call: a status
// check without a passphrase, a wrong passphrase, then the real rewrap.
func TestRewrapDedupKeysEndpoint(t *testing.T) {
	h, ownID := newDedupStorageHandler(t, true)
	escrowed := foreignDedupDest(t, h.db, "pw")
	bare := foreignDedupDest(t, h.db, "")

	got := postRewrap(t, h, "")
	if got[ownID].Status != "ok" || got[escrowed.ID].Status != "locked_needs_passphrase" || got[bare.ID].Status != "locked_needs_passphrase" {
		t.Fatalf("status check: %+v", got)
	}
	got = postRewrap(t, h, `{"passphrase":"nope"}`)
	if got[escrowed.ID].Status != "locked_wrong_passphrase" || got[bare.ID].Status != "locked_no_escrow" {
		t.Fatalf("wrong passphrase: %+v", got)
	}
	got = postRewrap(t, h, `{"passphrase":"pw"}`)
	if got[escrowed.ID].Status != "rewrapped" || got[ownID].Status != "ok" {
		t.Fatalf("rewrap: %+v", got)
	}
	if got = postRewrap(t, h, ""); got[escrowed.ID].Status != "ok" {
		t.Fatalf("after rewrap: %+v", got)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/storage/dedup-keys/rewrap", strings.NewReader("{"))
	w := httptest.NewRecorder()
	h.RewrapDedupKeys(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad body: status %d", w.Code)
	}
}

// TestRestorePointContentsLockedDestination checks browsing a destination of
// another server, or asking for its statistics or a flash export, answers with what can open it and a stable code, and that a
// storage failure is not reported as a wrong key.
func TestRestorePointContentsLockedDestination(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, escrow, saved, message, code string
		breakEscrow                        bool
		status                             int
	}{
		{name: "no recovery copy", message: "has no recovery copy", code: dedupKeyMismatchCode, status: http.StatusFailedDependency},
		{name: "no saved passphrase", escrow: "pw", message: "Enter the Backup Passphrase", code: dedupKeyMismatchCode, status: http.StatusFailedDependency},
		{name: "wrong saved passphrase", escrow: "pw", saved: "other", message: "Backup Passphrase is wrong", code: dedupKeyMismatchCode, status: http.StatusFailedDependency},
		{name: "unreadable recovery copy", escrow: "pw", saved: "pw", breakEscrow: true, message: "could not read the recovery copy", status: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, d := newJobHandlerDB(t)
			dest := foreignDedupDest(t, d, tc.escrow)
			_ = d.SetSetting("encryption_passphrase", tc.saved)
			if tc.breakEscrow {
				// A directory at its path exists but cannot be read.
				var cfg struct {
					Path string `json:"path"`
				}
				if err := json.Unmarshal([]byte(dest.Config), &cfg); err != nil {
					t.Fatal(err)
				}
				escrow := filepath.Join(cfg.Path, "_vault", "master.escrow.age")
				if err := errors.Join(os.Remove(escrow), os.Mkdir(escrow, 0o700)); err != nil {
					t.Fatal(err)
				}
			}
			var id dedup.ID
			jobID, rpID := seedDedupRestorePoint(t, d, dest, "flash", "folder", hex.EncodeToString(id[:]))
			check := func(source string, w *httptest.ResponseRecorder) {
				t.Helper()
				var body map[string]string
				_ = json.Unmarshal(w.Body.Bytes(), &body)
				if w.Code != tc.status || body["code"] != tc.code || !strings.Contains(body["error"], tc.message) {
					t.Errorf("%s: status %d, body %v; want %d, code %q and %q", source, w.Code, body, tc.status, tc.code, tc.message)
				}
			}
			check("contents", browseContents(t, h, jobID, rpID, "flash"))
			stats := httptest.NewRecorder()
			(&StorageHandler{db: d, runner: h.runner}).GetDedupStats(stats, withURLParam(httptest.NewRequest(http.MethodGet, "/", http.NoBody), "id", fmt.Sprint(dest.ID)))
			check("statistics", stats)

			items, err := d.GetJobItems(jobID)
			if err != nil || len(items) != 1 {
				t.Fatalf("items = %v, %v", items, err)
			}
			if err := d.UpdateJobItemSettings(items[0].ID, `{"path":"/boot","preset":"flash"}`); err != nil {
				t.Fatal(err)
			}
			req := withURLParam(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{}`)), "id", fmt.Sprint(rpID))
			w := httptest.NewRecorder()
			NewFlashExportHandler(d, h.runner).FlashZIP(w, req)
			check("flash export", w)
		})
	}
}

// TestRewrapDedupKeysWithoutRunner checks a handler without a runner refuses
// cleanly.
func TestRewrapDedupKeysWithoutRunner(t *testing.T) {
	h := &StorageHandler{}
	w := httptest.NewRecorder()
	h.RewrapDedupKeys(w, httptest.NewRequest(http.MethodPost, "/api/v1/storage/dedup-keys/rewrap", strings.NewReader(`{}`)))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", w.Code)
	}
}

// TestAcknowledgeServerKey checks the "I keep a copy elsewhere" confirmation
// records this key's fingerprint, and that the generic settings endpoint can't
// write the record or the current-key fingerprint (#714).
func TestAcknowledgeServerKey(t *testing.T) {
	h := newTestSettingsHandler(t)
	w := httptest.NewRecorder()
	h.AcknowledgeServerKey(w, httptest.NewRequest(http.MethodPost, "/api/v1/settings/server-key/acknowledge", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", w.Code, w.Body.String())
	}
	saved, _ := h.db.GetSetting(health.ServerKeySavedSetting, "")
	fields := strings.Fields(saved)
	if len(fields) != 2 || fields[1] != crypto.ServerKeyFingerprint(h.serverKey) {
		t.Fatalf("recorded %q, want a timestamp and this key's fingerprint", saved)
	}
	if _, err := time.Parse(time.RFC3339, fields[0]); err != nil {
		t.Fatalf("recorded time %q: %v", fields[0], err)
	}

	for _, key := range []string{health.ServerKeySavedSetting, db.ServerKeyFingerprintSetting} {
		w = httptest.NewRecorder()
		body := strings.NewReader(`{"` + key + `":"2026-11-25T10:00:00Z ffff"}`)
		h.Update(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings", body))
		if w.Code != http.StatusBadRequest {
			t.Errorf("PUT /settings %s: status %d, want 400", key, w.Code)
		}
	}

	h.serverKey = nil
	w = httptest.NewRecorder()
	h.AcknowledgeServerKey(w, httptest.NewRequest(http.MethodPost, "/api/v1/settings/server-key/acknowledge", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("no key: status %d, want 503", w.Code)
	}
}

type failingWriter struct{ *httptest.ResponseRecorder }

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("client went away") }

// A download that never reaches the client doesn't count as a saved copy.
func TestGetServerKeyFailedWriteIsNotRecorded(t *testing.T) {
	h := newTestSettingsHandler(t)
	h.GetServerKey(failingWriter{httptest.NewRecorder()}, httptest.NewRequest(http.MethodGet, "/api/v1/settings/server-key", nil))
	if saved, _ := h.db.GetSetting(health.ServerKeySavedSetting, ""); saved != "" {
		t.Fatalf("a failed download was recorded as a saved copy: %q", saved)
	}
}
