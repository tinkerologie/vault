package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

// The Destination policy is tested through internal/destinations. These tests
// check only that the MCP tools go through it and pass on what it says.

func TestMCPUpdateStorageRefusesLegacyDestination(t *testing.T) {
	session, d := setupTest(t)
	id, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "Imported AppData", Type: "local", Config: `{"path":"/tmp/vault-mcp-legacy"}`,
		ReadOnly: true, MigrationSource: "appdata.backup",
	})
	if err != nil {
		t.Fatal(err)
	}
	r := callToolRaw(t, session, context.Background(), "update_storage", map[string]any{"id": id, "name": "renamed"})
	if !r.IsError || !strings.Contains(resultText(r), "read-only legacy") {
		t.Errorf("update_storage on a legacy destination = %s, want a read-only legacy refusal", resultText(r))
	}
	if dest, err := d.GetStorageDestination(id); err != nil || dest.Name != "Imported AppData" {
		t.Errorf("legacy destination name = %q (err %v), want it unchanged", dest.Name, err)
	}
}

func TestMCPUpdateStorageTypeIsFixed(t *testing.T) {
	session, d := setupTest(t)
	ctx := context.Background()
	id, err := d.CreateStorageDestination(db.StorageDestination{Name: "s", Type: "local", Config: `{"path":"/tmp/vault-mcp-type"}`})
	if err != nil {
		t.Fatal(err)
	}
	r := callToolRaw(t, session, ctx, "update_storage", map[string]any{
		"id": id, "type": "sftp", "config": `{"host":"nas.example","user":"u","password":"p","base_path":"/b"}`,
	})
	if !r.IsError || !strings.Contains(resultText(r), "type cannot be changed after creation") {
		t.Errorf("update_storage with another type = %s, want a clear refusal", resultText(r))
	}
	if dest, err := d.GetStorageDestination(id); err != nil || dest.Type != "local" {
		t.Errorf("type = %q (err %v), want local", dest.Type, err)
	}
	if r := callToolRaw(t, session, ctx, "update_storage", map[string]any{"id": id, "type": "local", "name": "s2"}); r.IsError {
		t.Errorf("update_storage with the unchanged type refused: %s", resultText(r))
	}
}

func TestMCPCreateStorageNames(t *testing.T) {
	session, d := setupTest(t)
	ctx := context.Background()
	cfg := `{"path":"/tmp/vault-mcp-names"}`
	r := callToolRaw(t, session, ctx, "create_storage", map[string]any{"name": "  ", "type": "local", "config": cfg})
	if !r.IsError || !strings.Contains(resultText(r), "name is required") {
		t.Errorf("create_storage with a blank name = %s, want a refusal", resultText(r))
	}
	id := jsonField[float64](t, callTool(t, session, ctx, "create_storage", map[string]any{"name": " nas ", "type": "local", "config": cfg}), "id")
	if dest, err := d.GetStorageDestination(int64(id)); err != nil || dest.Name != "nas" {
		t.Errorf("name = %q (err %v), want it trimmed", dest.Name, err)
	}
}

func TestMCPDeleteStorageRefusesLegacyDestination(t *testing.T) {
	session, d := setupTest(t)
	id, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "Imported AppData", Type: "local", Config: `{"path":"/tmp/vault-mcp-legacy"}`,
		ReadOnly: true, MigrationSource: "appdata.backup",
	})
	if err != nil {
		t.Fatal(err)
	}
	r := callToolRaw(t, session, context.Background(), "delete_storage", map[string]any{"id": id})
	if !r.IsError || !strings.Contains(resultText(r), "read-only legacy") {
		t.Errorf("delete_storage on a legacy destination = %s, want a read-only legacy refusal", resultText(r))
	}
	if _, err := d.GetStorageDestination(id); err != nil {
		t.Errorf("the refused delete removed the legacy destination: %v", err)
	}
}
