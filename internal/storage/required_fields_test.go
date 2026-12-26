package storage

import (
	"strings"
	"testing"
)

// A Destination without a server cannot work, so it is refused, as for the
// other types (#1051).
func TestNewAdapterRefusesMissingFields(t *testing.T) {
	for _, tc := range []struct{ kind, config, want string }{
		{"sftp", `{"host":"","user":"u"}`, "host is required"},
		{"sftp", `{"host":"nas","user":" "}`, "user is required"},
		{"smb", `{"share":"b"}`, "host is required"},
		{"smb", `{"host":"nas"}`, "share is required"},
	} {
		if err := ValidateConfig(tc.kind, tc.config); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s %s: err = %v, want %q", tc.kind, tc.config, err, tc.want)
		}
	}
	if err := ValidateConfig("smb", `{"host":"nas","share":"guest"}`); err != nil {
		t.Errorf("smb without a user: %v", err)
	}
}
