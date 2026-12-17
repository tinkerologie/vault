package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/runner"
)

func TestRecoveryEvidenceClassicDigestOnlyAcrossRESTAndMCP(t *testing.T) {
	const digestRef = "docker.io/library/nginx@sha256:1111111111111111111111111111111111111111111111111111111111111111"

	d := testDB(t)
	srv := NewServer(d, ServerConfig{})
	key := issueAssistantKey(t, srv, "Digest evidence reader")
	root := t.TempDir()
	cfg, err := json.Marshal(map[string]string{"path": root})
	cfg = requireFixture(t, cfg, err)
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "Local", Type: "local", Config: string(cfg)})
	jobID, err := d.CreateJob(db.Job{Name: "DigestJob", StorageDestID: requireFixture(t, destID, err)})
	jobID = requireFixture(t, jobID, err)

	refBytes, err := json.Marshal(engine.ContainerImageRef{
		Version:     engine.ContainerImageRefVersion,
		Disposition: engine.ImageDispositionDigest,
		Image:       "nginx:1.27",
		Digest:      digestRef,
	})
	refBytes = requireFixture(t, refBytes, err)
	files := map[string][]byte{
		"config.json":                []byte(`{"Name":"/web","Config":{"Image":"nginx:1.27"},"State":{"Running":true}}`),
		"volumes.json":               []byte(`[]`),
		engine.ContainerImageRefFile: refBytes,
	}
	dir := filepath.Join(root, "digest-job/full/web")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	checksums := map[string]string{}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		checksums[name] = hex.EncodeToString(sum[:])
	}
	metaBytes, err := json.Marshal(map[string]any{
		"item_sizes":         map[string]int64{"web": 128},
		"item_types":         map[string]string{"web": "container"},
		"checksums":          map[string]map[string]string{"web": checksums},
		"item_image_formats": map[string]string{"web": db.ImageFormatDigest},
		"item_image_digests": map[string]string{"web": digestRef},
	})
	metaBytes = requireFixture(t, metaBytes, err)
	pointID := evidencePoint(t, d, jobID, 0, "full", "digest-job/full", string(metaBytes))

	// REST check.
	route := fmt.Sprintf("/api/v1/recovery/restore-points/%d/evidence?item_type=container&item_name=web", pointID)
	w := serve(srv, boundaryRequest(http.MethodGet, route, remotePeer, daemonHost, map[string]string{"X-API-Key": key.Key}))
	if w.Code != http.StatusOK {
		t.Fatalf("REST status = %d: %s", w.Code, w.Body.String())
	}
	var restEv runner.RecoveryEvidence
	if err := json.Unmarshal(w.Body.Bytes(), &restEv); err != nil {
		t.Fatal(err)
	}

	// MCP check.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = remotePeer
		srv.router.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	t.Cleanup(srv.mcp.Close)
	client := assistantMCPClient{t: t, baseURL: ts.URL + "/api/v1/mcp", key: key.Key}
	client.initialize()
	status, response := client.post(fmt.Sprintf(`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"get_recovery_evidence","arguments":{"restore_point_id":%d,"item_type":"container","item_name":"web"}}}`, pointID))
	_, payload, found := strings.Cut(response, "data: ")
	if status != http.StatusOK || !found {
		t.Fatalf("MCP get_recovery_evidence = %d, %s", status, response)
	}
	var rpc struct {
		Result struct {
			Structured json.RawMessage `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(payload), &rpc); err != nil {
		t.Fatal(err)
	}
	var mcpEv runner.RecoveryEvidence
	if err := json.Unmarshal(rpc.Result.Structured, &mcpEv); err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(restEv, mcpEv) {
		t.Fatalf("REST and MCP evidence differ:\nREST: %+v\nMCP:  %+v", restEv, mcpEv)
	}
	if !restEv.EligibleForApproval || restEv.ImageFormat != db.ImageFormatDigest || restEv.ImageDigest != digestRef {
		t.Fatalf("evidence = %+v, want eligible digest %s", restEv, digestRef)
	}
	if len(restEv.Chain.Steps) != 1 || restEv.Chain.Steps[0].Artifacts != runner.Confirmed ||
		restEv.Chain.Steps[0].ImageFormat != db.ImageFormatDigest || restEv.Chain.Steps[0].ImageDigest != digestRef {
		t.Fatalf("steps = %+v", restEv.Chain.Steps)
	}
}
