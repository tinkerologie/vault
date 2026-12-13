package runner

import (
	"testing"

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/format"
)

func TestDiscordEmbedSizesUseSharedFormatter(t *testing.T) {
	t.Parallel()
	// Spot-check that Discord embed values go through the one project-wide
	// contract. Full coverage lives in internal/format/format_test.go.
	cases := []struct {
		bytes float64
		want  string
	}{
		{0, "0 B"},
		{1 << 30, "1 GB"},
		{1 << 40, "1 TB"},
	}
	for _, c := range cases {
		if got := format.Bytes(c.bytes); got != c.want {
			t.Errorf("format.Bytes(%v) = %q, want %q", c.bytes, got, c.want)
		}
	}
}

// TestResolvePassphraseEmpty: a fresh DB has no encryption settings, so the
// resolver returns "" without panic.
func TestResolvePassphraseEmpty(t *testing.T) {
	t.Parallel()
	r, _, _ := setupTestRunner(t)
	if got := r.ResolvePassphrase(); got != "" {
		t.Errorf("ResolvePassphrase on fresh runner = %q, want \"\"", got)
	}
}

// TestResolvePassphraseLegacyPlaintext: the resolver falls back to the
// legacy plaintext setting when no sealed value is present.
func TestResolvePassphraseLegacyPlaintext(t *testing.T) {
	t.Parallel()
	r, database, _ := setupTestRunner(t)
	if err := database.SetSetting("encryption_passphrase", "hunter2"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if got := r.ResolvePassphrase(); got != "hunter2" {
		t.Errorf("ResolvePassphrase = %q, want hunter2", got)
	}
}

// TestResolvePassphraseSealed sets up a sealed passphrase + server key and
// confirms the resolver unseals successfully.
func TestResolvePassphraseSealed(t *testing.T) {
	t.Parallel()
	r, database, _ := setupTestRunner(t)
	// Build a deterministic 32-byte server key and seal a passphrase.
	key := make([]byte, crypto.ServerKeySize)
	for i := range key {
		key[i] = byte(i)
	}
	r.serverKey = key
	sealed, err := crypto.Seal(key, "vault-secret-2026")
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if err := database.SetSetting("encryption_passphrase_sealed", sealed); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if got := r.ResolvePassphrase(); got != "vault-secret-2026" {
		t.Errorf("ResolvePassphrase = %q, want vault-secret-2026", got)
	}
}

// TestResolvePassphraseSealedFallbackOnBadKey: when the sealed setting is
// present but the server key cannot decrypt it, the resolver falls back
// to the legacy plaintext setting.
func TestResolvePassphraseSealedFallbackOnBadKey(t *testing.T) {
	t.Parallel()
	r, database, _ := setupTestRunner(t)
	// Seal with one key, then set a different one on the runner.
	goodKey := make([]byte, crypto.ServerKeySize)
	for i := range goodKey {
		goodKey[i] = byte(i + 1)
	}
	sealed, err := crypto.Seal(goodKey, "real-secret")
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	wrongKey := make([]byte, crypto.ServerKeySize)
	r.serverKey = wrongKey // all zeros, different from goodKey
	if err := database.SetSetting("encryption_passphrase_sealed", sealed); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if err := database.SetSetting("encryption_passphrase", "legacy-fallback"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if got := r.ResolvePassphrase(); got != "legacy-fallback" {
		t.Errorf("ResolvePassphrase = %q, want legacy-fallback (unseal should fail and fall back)", got)
	}
}
