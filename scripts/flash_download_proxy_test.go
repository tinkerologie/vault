package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Flash Drive downloads (#797) can exceed 1 GB, so the Unraid proxy streams
// them instead of buffering the body in PHP.

func TestStreamDownloadSelectorMatchesFlashExports(t *testing.T) {
	cases := []struct{ method, path, want string }{
		{"POST", "/api/v1/restore-points/1/flash-zip", "true"},
		{"post", "/api/v1/restore-points/42/flash-file?x=1", "true"},
		{"GET", "/api/v1/restore-points/1/flash-zip", "false"},
		{"POST", "/api/v1/restore-points/0/flash-zip", "false"},
		{"POST", "/api/v1/restore-points/1/flash-zipx", "false"},
		{"POST", "/api/v1/jobs/1/restore", "false"},
	}
	for _, tc := range cases {
		got := strings.TrimSpace(runPHP(t, fmt.Sprintf("vault_is_stream_download(%q, %q)", tc.method, tc.path)))
		if got != tc.want {
			t.Errorf("vault_is_stream_download(%q, %q) = %s, want %s", tc.method, tc.path, got, tc.want)
		}
	}
}

// runStream calls vault_stream_request against a daemon on port and returns
// what PHP wrote to stdout followed by the function's result.
func runStream(t *testing.T, port int) string {
	t.Helper()
	php, err := exec.LookPath("php")
	if err != nil {
		t.Skip("php not installed")
	}
	api, err := filepath.Abs(filepath.Join("..", "plugin", "pages", "include", "api.php"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(t.TempDir(), "vault.cfg")
	if err := os.WriteFile(cfg, fmt.Appendf(nil, "PORT=\"%d\"\nBIND_ADDRESS=\"127.0.0.1\"\n", port), 0o600); err != nil {
		t.Fatal(err)
	}
	code := fmt.Sprintf(`$VAULT_CFG = %q; require %q; $ok = vault_stream_request("POST", "/api/v1/restore-points/7/flash-zip", "{}", []); echo "|" . json_encode($ok);`, cfg, api)
	out, err := exec.Command(php, "-d", "display_errors=stderr", "-r", code).Output()
	if err != nil {
		t.Fatalf("php: %v", err)
	}
	return string(out)
}

func TestStreamRequestRelaysTheBody(t *testing.T) {
	body := strings.Repeat("zipdata-", 200000) // ~1.6 MB, many chunks
	var gotMethod, gotPath, gotBody, gotProxy string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotProxy = r.Method, r.URL.Path, r.Header.Get("X-Vault-Proxy")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/zip")
		_, _ = io.WriteString(w, body)
	}))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv.Listener = ln
	srv.Start()
	defer srv.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	if port < 1024 {
		t.Skip("ephemeral port below the proxy's allowed range")
	}
	out := runStream(t, port)
	if out != body+"|true" {
		t.Fatalf("relayed %d bytes ending %q, want the %d-byte body then |true", len(out), out[max(0, len(out)-20):], len(body))
	}
	if gotMethod != http.MethodPost || gotPath != "/api/v1/restore-points/7/flash-zip" || gotBody != "{}" || gotProxy != "unraid-plugin-proxy" {
		t.Fatalf("daemon saw %s %s body=%q proxy=%q", gotMethod, gotPath, gotBody, gotProxy)
	}
}

func TestStreamRequestReportsAnUnreachableDaemon(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	if port < 1024 {
		t.Skip("ephemeral port below the proxy's allowed range")
	}
	if out := runStream(t, port); out != "|false" {
		t.Fatalf("unreachable daemon = %q, want |false with nothing sent", out)
	}
}
