package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/api/handlers"
	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/drkit"
)

func TestMCPRecoveryKitStatus(t *testing.T) {
	session, d := setupTest(t)
	ctx := context.Background()

	// Seed a Storage Destination with a secret to ensure no Destination details
	// or secrets ever appear in the recovery kit status payload.
	if _, err := d.CreateStorageDestination(db.StorageDestination{
		Name:   "Offsite-S3-Sentinel",
		Type:   "s3",
		Config: `{"bucket":"sentinel-bucket","region":"us-east-1","access_key":"AKIA-SENTINEL","secret_key":"SECRET-SENTINEL"}`,
	}); err != nil {
		t.Fatal(err)
	}

	getStatus := func() (string, map[string]any) {
		t.Helper()
		raw := callTool(t, session, ctx, "get_recovery_kit_status", map[string]any{})
		var out map[string]any
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatalf("decode get_recovery_kit_status: %v (%s)", err, raw)
		}
		for _, forbidden := range []string{"Offsite-S3-Sentinel", "sentinel-bucket", "AKIA-SENTINEL", "SECRET-SENTINEL", "vault.key"} {
			if strings.Contains(raw, forbidden) {
				t.Errorf("get_recovery_kit_status leaked %q: %s", forbidden, raw)
			}
		}
		return raw, out
	}

	// 1. Never exported.
	_, got := getStatus()
	if got["status"] != handlers.RecoveryKitStatusNever || got["exported_at"] != nil || got["matches_current_server_key"] != nil {
		t.Fatalf("never exported = %v", got)
	}

	// 2. Legacy export (timestamp only, no recorded export-time fingerprint).
	exportedAt := "2026-12-10T09:30:00Z"
	keyA := bytes.Repeat([]byte{0x41}, crypto.ServerKeySize)
	fpA := crypto.ServerKeyFingerprint(keyA)
	if err := d.SetSetting(drkit.ExportedAtSetting, exportedAt); err != nil {
		t.Fatal(err)
	}
	if err := d.SetSetting(db.ServerKeyFingerprintSetting, fpA); err != nil {
		t.Fatal(err)
	}
	raw, got := getStatus()
	if got["status"] != handlers.RecoveryKitStatusUnknown || got["exported_at"] != exportedAt || got["matches_current_server_key"] != nil {
		t.Fatalf("legacy export = %v", got)
	}
	if strings.Contains(raw, fpA) {
		t.Errorf("status leaked raw fingerprint %q: %s", fpA, raw)
	}

	// 3. Current export (export-time fingerprint matches loaded Server Key).
	kitH := handlers.NewRecoveryKitHandler(d, "2026.12.00", keyA)
	w := httptest.NewRecorder()
	kitH.Export(w, httptest.NewRequest(http.MethodPost, "/api/v1/recovery/kit", strings.NewReader(`{}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("REST export = %d: %s", w.Code, w.Body.String())
	}
	raw, got = getStatus()
	if got["status"] != handlers.RecoveryKitStatusCurrent || got["matches_current_server_key"] != true {
		t.Fatalf("current export = %v", got)
	}
	ts, ok := got["exported_at"].(string)
	if !ok {
		t.Fatalf("exported_at = %T %v, want string", got["exported_at"], got["exported_at"])
	}
	if _, err := time.Parse(time.RFC3339, ts); err != nil {
		t.Fatalf("exported_at %q is not RFC3339: %v", ts, err)
	}
	if strings.Contains(raw, fpA) {
		t.Errorf("status leaked raw fingerprint %q: %s", fpA, raw)
	}

	// 4. Stale export after Server Key change & simulated daemon restart.
	keyB := bytes.Repeat([]byte{0x42}, crypto.ServerKeySize)
	fpB := crypto.ServerKeyFingerprint(keyB)
	if err := d.SetSetting(db.ServerKeyFingerprintSetting, fpB); err != nil {
		t.Fatal(err)
	}
	raw, got = getStatus()
	if got["status"] != handlers.RecoveryKitStatusStale || got["exported_at"] != ts || got["matches_current_server_key"] != false {
		t.Fatalf("stale export = %v", got)
	}
	if strings.Contains(raw, fpA) || strings.Contains(raw, fpB) {
		t.Errorf("status leaked raw fingerprint: %s", raw)
	}

	// Simulated second restart with keyB keeps it stale.
	if err := d.SetSetting(db.ServerKeyFingerprintSetting, fpB); err != nil {
		t.Fatal(err)
	}
	_, got = getStatus()
	if got["status"] != handlers.RecoveryKitStatusStale || got["matches_current_server_key"] != false {
		t.Fatalf("stale after restart = %v", got)
	}
}

func TestMCPRecoveryKitStatusReadOnly(t *testing.T) {
	session, _ := setupReadOnlyTest(t)
	ctx := context.Background()

	raw := callTool(t, session, ctx, "get_recovery_kit_status", map[string]any{})
	var got map[string]any
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got["status"] != handlers.RecoveryKitStatusNever {
		t.Fatalf("readonly status = %v, want never", got)
	}
}
