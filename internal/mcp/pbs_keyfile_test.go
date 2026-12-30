package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/pbs/pbstest"
)

// An assistant gets the same refusals as the UI (#1126).
func TestMCPRefusesAnEncryptedJobWithoutAKeyfile(t *testing.T) {
	session, _ := setupTest(t)
	ctx := context.Background()
	srv := pbstest.New(t)
	file, _ := pbstest.Keyfile(t, "none", "")
	config := func(keyfile string) string {
		raw, _ := json.Marshal(map[string]any{
			"host": srv.Host, "port": srv.Port, "datastore": srv.Datastore, "token_id": srv.TokenID,
			"token_secret": srv.TokenSecret, "fingerprint": srv.Fingerprint, "encryption_key": keyfile,
		})
		return string(raw)
	}
	id := jsonField[float64](t, callTool(t, session, ctx, "create_storage", map[string]any{"name": "pbs", "type": "pbs", "config": config("")}), "id")
	refused := func(tool string, args map[string]any, want string) {
		t.Helper()
		if r := callToolRaw(t, session, ctx, tool, args); !r.IsError || !strings.Contains(resultText(r), want) {
			t.Errorf("%s = %s, want %q", tool, resultText(r), want)
		}
	}
	job := func(name, encryption string) map[string]any {
		return map[string]any{"name": name, "storage_dest_id": id, "schedule": "", "encryption": encryption, "items": []map[string]any{
			{"item_type": "folder", "item_name": "docs", "item_id": "docs", "settings": `{"path":"/mnt/user/docs"}`},
		}}
	}
	refused("create_job", job("a", "age"), "has no PBS keyfile")
	plain := jsonField[float64](t, callTool(t, session, ctx, "create_job", job("b", "none")), "id")
	refused("update_job", map[string]any{"id": plain, "encryption": "age"}, "has no PBS keyfile")

	callTool(t, session, ctx, "update_storage", map[string]any{"id": id, "config": config(file)})
	callTool(t, session, ctx, "update_job", map[string]any{"id": plain, "encryption": "age"})
	refused("update_storage", map[string]any{"id": id, "config": config("")}, "cannot be removed or replaced")
}
