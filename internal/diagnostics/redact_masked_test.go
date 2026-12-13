package diagnostics

import (
	"testing"

	"github.com/tinkerologie/vault/internal/credentials"
)

// Every config field the API masks must also be redacted from a diagnostics
// bundle; a new masked key that the substrings miss fails here.
func TestEveryMaskedKeyIsRedacted(t *testing.T) {
	t.Parallel()
	keys := credentials.MaskedKeys()
	if len(keys) == 0 {
		t.Fatal("no masked keys")
	}
	for _, k := range keys {
		if !isSensitiveKey(k) {
			t.Errorf("masked key %q is not redacted by diagnostics", k)
		}
	}
	if got := RedactJSON(`{"push_url":"https://hc-ping.com/abc","auth_header":"Bearer x"}`); got != `{"auth_header":"[REDACTED]","push_url":"[REDACTED]"}` {
		t.Errorf("RedactJSON = %s", got)
	}
}
