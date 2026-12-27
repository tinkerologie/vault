package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

func TestMCPReadsMaskCredentials(t *testing.T) {
	session, d := setupTest(t)
	ctx := context.Background()
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "dav", Type: "webdav",
		Config: `{"url":"https://bob:urlpass@dav.example/","password":"dest-secret"}`})
	if err != nil {
		t.Fatal(err)
	}
	srcID, err := d.CreateReplicationSource(db.ReplicationSource{Name: "peer", Type: "remote_vault", URL: "http://peer", Config: `{"api_key":"peer-secret"}`})
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string]map[string]any{
		"list_storage":     {},
		"get_storage":      {"id": destID},
		"list_replication": {},
		"get_replication":  {"id": srcID},
	}
	for name, args := range calls {
		got := callTool(t, session, ctx, name, args)
		for _, leak := range []string{"dest-secret", "peer-secret", "urlpass", "bob"} {
			if strings.Contains(got, leak) {
				t.Errorf("%s leaked %q: %s", name, leak, got)
			}
		}
	}
}
