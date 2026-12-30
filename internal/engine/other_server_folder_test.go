package engine

import (
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/dedup"
)

// The engine refuses by itself, also when the caller gives the path only in the
// settings.
func TestChunkedFolderOfAnotherServerAvoidsSystemLocations(t *testing.T) {
	ctx := WithPathFromOtherServer(t.Context())
	for _, target := range []string{"/boot/config/plugins/zz", "/opt/zz"} {
		for _, dest := range []string{target, ""} {
			item := BackupItem{Name: "docs", Type: "folder", Settings: map[string]any{"path": target}}
			err := (&FolderHandler{}).RestoreChunked(ctx, item, nil, dedup.ID{}, dest, noopProgress)
			if err == nil || !strings.Contains(err.Error(), "imported or replicated") {
				t.Errorf("%s (argument %q): %v", target, dest, err)
			}
		}
	}
}
