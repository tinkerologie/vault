package api

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/diagnostics"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
)

// TestPBSDestination adds, tests, edits and deletes a PBS Destination through
// REST and MCP, and looks for its secret everywhere it could leak (#1118).
func TestPBSDestination(t *testing.T) {
	srv := pbstest.New(t)
	srv.AddNamespace("unraid")
	pbsDestinationLifecycle(t, srv, "unraid", tokenLogin(srv))
	srv.AddUser("vault@pbs", "pass word/1130", pbstest.PowerUser, false)
	pbsDestinationLifecycle(t, srv, "unraid", pbsLogin{"username", "vault@pbs", "password", "pass word/1130"})
}

// pbsLogin is a login as the config has it.
type pbsLogin struct{ idField, id, secretField, secret string }

func tokenLogin(srv *pbstest.Server) pbsLogin {
	return pbsLogin{"token_id", srv.TokenID, "token_secret", srv.TokenSecret}
}

// TestLivePBSDestination is the same with a real server.
func TestLivePBSDestination(t *testing.T) {
	srv := livePBS(t)
	pbsDestinationLifecycle(t, srv, "", tokenLogin(srv))
	if user := os.Getenv("VAULT_PBS_TEST_USER"); user != "" {
		pbsDestinationLifecycle(t, srv, "", pbsLogin{"username", user, "password", os.Getenv("VAULT_PBS_TEST_PASSWORD")})
	}
}

// livePBS is the server that the variables in docs/agents/pbs-testing.md name.
func livePBS(t *testing.T) *pbstest.Server {
	t.Helper()
	addr := os.Getenv("VAULT_PBS_TEST_ADDR")
	if addr == "" {
		t.Skip("VAULT_PBS_TEST_ADDR is not set")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	number, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	env := func(name string) string { return os.Getenv("VAULT_PBS_TEST_" + name) }
	return &pbstest.Server{
		Host: host, Port: number, Datastore: env("DATASTORE"), Fingerprint: env("FINGERPRINT"),
		TokenID: env("TOKEN"), TokenSecret: env("SECRET"),
	}
}

func pbsDestinationLifecycle(t *testing.T, pbs *pbstest.Server, namespace string, login pbsLogin) {
	var logged bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(prev) })

	d := testDB(t)
	key := []byte("0123456789abcdef0123456789abcdef")
	d.SetCredentialKey(key)
	srv := NewServer(d, ServerConfig{Addr: ":0", ServerKey: key})
	srv.SettingsHandler().SetDiagnosticsCollector(diagnostics.NewCollector(d, func() diagnostics.RunnerStatus { return diagnostics.RunnerStatus{} }, "test", nil))
	var shown strings.Builder // every answer
	rest := func(method, path string, body any, status int) map[string]any {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := asLocal(httptest.NewRequest(method, "/api/v1"+path, bytes.NewReader(raw)))
		req.Header.Set("Content-Type", "application/json")
		w := serve(srv, req)
		shown.Write(w.Body.Bytes())
		if w.Code != status {
			t.Fatalf("%s %s = %d %s, want %d", method, path, w.Code, w.Body, status)
		}
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}
	says := func(out map[string]any, want string) {
		t.Helper()
		if text, _ := out["error"].(string); !strings.Contains(text, want) {
			t.Errorf("answer %v does not say %q", out, want)
		}
	}
	config := func(changes map[string]any) string {
		cfg := map[string]any{
			"host": pbs.Host, "port": pbs.Port, "datastore": pbs.Datastore, "namespace": namespace,
			login.idField: login.id, login.secretField: login.secret, "fingerprint": pbs.Fingerprint, "bandwidth_limit_mbps": 0,
		}
		for k, v := range changes {
			cfg[k] = v
		}
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	masked := map[string]any{login.secretField: credentials.RedactionMarker}

	// Test before saving: an untrusted certificate shows its fingerprint.
	unsaved := func(id int64, changes map[string]any) map[string]any {
		return rest("POST", "/storage/test", map[string]any{"id": id, "type": "pbs", "config": config(changes)}, 200)
	}
	says(unsaved(0, map[string]any{"fingerprint": ""}), pbs.Fingerprint)
	if out := unsaved(0, nil); out["success"] != true {
		t.Errorf("unsaved test = %v", out)
	}

	// Create.
	says(rest("POST", "/storage", map[string]any{"name": "p", "type": "pbs", "config": config(map[string]any{login.idField: "root"})}, 400), "user@")
	says(rest("POST", "/storage", map[string]any{"name": "p", "type": "pbs", "config": config(nil), "dedup_enabled": true}, 400), "do not support deduplication")
	says(rest("POST", "/storage", map[string]any{"name": "p", "type": "pbs", "config": config(nil), "backup_database_enabled": true}, 400), "do not support Database Backups")
	created := rest("POST", "/storage", map[string]any{"name": "Backup Server", "type": "pbs", "config": config(nil)}, 201)
	id := int64(created["id"].(float64))
	url := fmt.Sprintf("/storage/%d", id)
	if created["offsite"] != true || !strings.Contains(created["config"].(string), credentials.RedactionMarker) {
		t.Errorf("created = %v, want an offsite Destination with a masked secret", created)
	}
	var stored string
	if err := d.QueryRow("SELECT config FROM storage_destinations WHERE id = ?", id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !credentials.IsLocked(stored) || !strings.Contains(stored, login.id) {
		t.Errorf("stored config = %s, want only the secret sealed", stored)
	}

	// Test, health check and space of the saved Destination.
	if out := rest("POST", url+"/test", nil, 200); out["success"] != true {
		t.Errorf("test = %v", out)
	}
	if out := rest("POST", url+"/health-check", nil, 200); out["status"] != "ok" {
		t.Errorf("health check = %v", out)
	}
	space := rest("POST", url+"/capacity-check", nil, 200)["capacity"].(map[string]any)
	if space["total_bytes"].(float64) <= 0 || space["source"] != "pbs-status" {
		t.Errorf("capacity = %v", space)
	}

	// Edit: the secret stays unless the server changes.
	if out := rest("PUT", url, map[string]any{"name": "Renamed", "config": config(masked)}, 200); fmt.Sprint(out["warnings"]) != "[]" {
		t.Errorf("warnings = %v, want an empty list", out["warnings"])
	}
	if dest, err := d.GetStorageDestination(id); err != nil || !strings.Contains(dest.Config, login.secret) {
		t.Errorf("the stored secret is gone: %v", err)
	}
	for field, value := range map[string]any{
		"host": "pbs.evil.example", "port": 1, "datastore": "other", "fingerprint": strings.Repeat("ab", 32),
		"username": "evil@pbs", "ca_cert": "evil", "insecure_skip_verify": true,
	} {
		change := map[string]any{login.secretField: credentials.RedactionMarker, field: value}
		if field == "insecure_skip_verify" {
			change["fingerprint"] = "" // as in the form, which has one check at a time
		}
		says(rest("PUT", url, map[string]any{"config": config(change)}, 400), "re-enter")
		says(unsaved(id, change), "re-enter")
	}
	broken := map[string]any{login.secretField: "wrong-secret"}
	rest("PUT", url, map[string]any{"config": config(broken)}, 200)
	says(rest("POST", url+"/health-check", nil, 200), "refused the login")
	if got := rest("GET", url, nil, 200); got["last_health_check_status"] != "failed" {
		t.Errorf("health status = %v", got["last_health_check_status"])
	}
	says(rest("POST", url+"/capacity-check", nil, 502), "refused the login")

	// The same through MCP.
	ts := httptest.NewServer(srv.router)
	t.Cleanup(ts.Close)
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).
		Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: ts.URL + "/api/v1/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	tool := func(name string, args map[string]any, failed bool, want string) string {
		t.Helper()
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		text := ""
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				text += tc.Text
			}
		}
		shown.WriteString(text)
		if res.IsError != failed || !strings.Contains(text, want) {
			t.Fatalf("%s = %s, want %q", name, text, want)
		}
		return text
	}
	tool("test_storage", map[string]any{"id": id}, false, "refused the login")
	tool("update_storage", map[string]any{"id": id, "config": config(map[string]any{login.secretField: credentials.RedactionMarker, "port": 1})}, true, "re-enter")
	tool("update_storage", map[string]any{"id": id, "config": config(nil)}, false, "storage updated")
	tool("test_storage", map[string]any{"id": id}, false, "connection successful")
	tool("create_storage", map[string]any{"name": "Second", "type": "pbs", "config": config(nil)}, false, "storage created")
	tool("get_storage", map[string]any{"id": id + 1}, false, "Second")
	tool("list_storage", nil, false, "Renamed")

	// Another login cannot use the Restore Points of the old one (#1130).
	jobID, err := d.CreateJob(db.Job{Name: "docs", StorageDestID: id})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "completed"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: jobID, StorageDestID: id, BackupType: "full"}); err != nil {
		t.Fatal(err)
	}
	other := map[string]any{login.idField: strings.Replace(login.id, "@", "-other@", 1), login.secretField: "wrong-secret"}
	if got := fmt.Sprint(rest("PUT", url, map[string]any{"config": config(other)}, 200)["warnings"]); !strings.Contains(got, "Change Owner") || !strings.Contains(got, login.id) {
		t.Errorf("warnings = %s", got)
	}
	tool("update_storage", map[string]any{"id": id, "config": config(nil)}, false, "Change Owner")
	if err := d.DeleteJob(jobID); err != nil {
		t.Fatal(err)
	}

	// A second read of the locked secret, as after a lost vault.key.
	d.SetCredentialKey([]byte("ffffffffffffffffffffffffffffffff"))
	rest("PUT", url, map[string]any{"name": "Locked", "config": config(masked)}, 200)
	says(rest("PUT", url, map[string]any{"config": config(map[string]any{login.secretField: credentials.RedactionMarker, "host": "pbs.evil.example"})}, 400), "re-enter")
	says(rest("POST", url+"/health-check", nil, 200), "vault.key")
	d.SetCredentialKey(key)
	if out := rest("POST", url+"/test", nil, 200); out["success"] != true {
		t.Errorf("test after the key came back = %v", out)
	}

	// Nothing that leaves Vault contains the secret.
	leaves := map[string]string{"answers": shown.String(), "log": logged.String(), "diagnostics": "", "recovery kit": ""}
	leaves["diagnostics"] = unpack(t, serve(srv, asLocal(httptest.NewRequest("GET", "/api/v1/settings/diagnostics", nil))))
	kit := asLocal(httptest.NewRequest("POST", "/api/v1/recovery/kit", strings.NewReader("{}")))
	kit.Header.Set("Content-Type", "application/json")
	leaves["recovery kit"] = unpack(t, serve(srv, kit))
	for where, text := range leaves {
		if text == "" {
			t.Errorf("%s: nothing to check", where)
		}
		for _, secret := range []string{login.secret, "wrong-secret"} {
			if strings.Contains(text, secret) {
				t.Errorf("%s contain the secret", where)
			}
		}
	}
	for _, want := range []string{pbs.Datastore, pbs.Fingerprint, "do not support vault recover"} {
		if !strings.Contains(leaves["recovery kit"], want) {
			t.Errorf("the recovery kit does not contain %q", want)
		}
	}

	// Delete: only Vault's record.
	says(rest("DELETE", url+"?deleteFiles=true&force=true", nil, 400), "deleting backup files")
	rest("GET", url, nil, 200)
	rest("DELETE", url, nil, 204)
	rest("GET", url, nil, 404)
	tool("delete_storage", map[string]any{"id": id + 1}, false, "storage deleted")
}

// unpack returns the text of an answer, or of every file when it is a ZIP.
func unpack(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	raw := w.Body.Bytes()
	z, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return string(raw)
	}
	var all strings.Builder
	for _, f := range z.File {
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(&all, r); err != nil { // #nosec G110 -- made by this test
			t.Fatal(err)
		}
		_ = r.Close()
	}
	return all.String()
}
