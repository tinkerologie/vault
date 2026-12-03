package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

type phpServiceStatus struct {
	State   string `json:"state"`
	Running bool   `json:"running"`
	Version string `json:"version"`
}

func requirePHPWithCurl(t *testing.T) string {
	t.Helper()
	php, err := exec.LookPath("php")
	if err != nil {
		t.Fatalf("php is required for plugin status tests: %v", err)
	}
	out, err := exec.Command(php, "-m").Output()
	if err != nil || !strings.Contains(strings.ToLower(string(out)), "curl") {
		t.Fatalf("php curl extension is required for plugin status tests (err=%v, modules=%q)", err, string(out))
	}
	return php
}

func writeTestVaultCfg(t *testing.T, bind string, port string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "vault.cfg")
	body := fmt.Sprintf("BIND_ADDRESS=%q\nPORT=%q\n", bind, port)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func writeTestProcStat(t *testing.T, procRoot string, pid int, comm string, state byte) {
	t.Helper()
	dir := filepath.Join(procRoot, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf("%d (%s) %c 1 %d %d 0 -1 4194304 0 0 0 0 0 0 0 0 20 0 1 0 100 0 0\n",
		pid, comm, state, pid, pid)
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func unusedLocalPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(ln.Addr().String())
	_ = ln.Close()
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func TestVaultServiceStatus(t *testing.T) {
	php := requirePHPWithCurl(t)
	apiPath, err := filepath.Abs(filepath.Join("..", "plugin", "pages", "include", "api.php"))
	if err != nil {
		t.Fatal(err)
	}

	callStatus := func(cfgPath, pidFile, procRoot string) phpServiceStatus {
		t.Helper()
		code := fmt.Sprintf(
			"$GLOBALS['VAULT_CFG'] = %q; $GLOBALS['VAULT_PIDFILE'] = %q; $GLOBALS['VAULT_PROC_ROOT'] = %q; require %q; echo json_encode(vault_service_status());",
			cfgPath, pidFile, procRoot, apiPath,
		)
		out, err := exec.Command(php, "-d", "display_errors=stderr", "-r", code).CombinedOutput()
		if err != nil {
			t.Fatalf("php error: %v\noutput: %s", err, string(out))
		}
		var got phpServiceStatus
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("unmarshal status %q: %v", string(out), err)
		}
		return got
	}

	t.Run("health ok with no pidfile returns running with version", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/health" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","version":"2026.11.03"}`))
		}))
		defer srv.Close()

		host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		cfg := writeTestVaultCfg(t, host, port)
		pidFile := filepath.Join(t.TempDir(), "missing.pid")
		procRoot := t.TempDir()

		got := callStatus(cfg, pidFile, procRoot)
		if got.State != "running" || !got.Running || got.Version != "2026.11.03" {
			t.Fatalf("got %+v, want running/true/2026.11.03", got)
		}
	})

	t.Run("unreachable health with live vault pid returns starting", func(t *testing.T) {
		port := unusedLocalPort(t)
		cfg := writeTestVaultCfg(t, "127.0.0.1", port)
		pidFile := filepath.Join(t.TempDir(), "vault.pid")
		if err := os.WriteFile(pidFile, []byte("4242\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		procRoot := t.TempDir()
		writeTestProcStat(t, procRoot, 4242, "vault", 'S')

		got := callStatus(cfg, pidFile, procRoot)
		if got.State != "starting" || got.Running || got.Version != "" {
			t.Fatalf("got %+v, want starting/false/empty", got)
		}
	})

	t.Run("non-ok or malformed health with live vault pid returns starting", func(t *testing.T) {
		for _, body := range []string{`{"status":"starting"}`, `{"status":"error"}`, `not-json`} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(body))
			}))
			host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
			if err != nil {
				srv.Close()
				t.Fatal(err)
			}
			cfg := writeTestVaultCfg(t, host, port)
			pidFile := filepath.Join(t.TempDir(), "vault.pid")
			if err := os.WriteFile(pidFile, []byte("4243\n"), 0o600); err != nil {
				srv.Close()
				t.Fatal(err)
			}
			procRoot := t.TempDir()
			writeTestProcStat(t, procRoot, 4243, "vault", 'R')

			got := callStatus(cfg, pidFile, procRoot)
			srv.Close()
			if got.State != "starting" || got.Running {
				t.Fatalf("body=%q: got %+v, want starting/false", body, got)
			}
		}
	})

	t.Run("zombie dead unrelated stale or malformed pid returns stopped", func(t *testing.T) {
		port := unusedLocalPort(t)
		cfg := writeTestVaultCfg(t, "127.0.0.1", port)

		cases := []struct {
			name       string
			pidContent string
			hasPidFile bool
			setupProc  func(procRoot string)
		}{
			{name: "missing pidfile", hasPidFile: false},
			{name: "empty pidfile", hasPidFile: true, pidContent: ""},
			{name: "non-digit pid", hasPidFile: true, pidContent: "abc\n"},
			{name: "zero pid", hasPidFile: true, pidContent: "0\n"},
			{name: "leading zero pid", hasPidFile: true, pidContent: "0123\n", setupProc: func(pr string) { writeTestProcStat(t, pr, 123, "vault", 'S') }},
			{name: "stale pid no proc", hasPidFile: true, pidContent: "5555\n"},
			{name: "unrelated process", hasPidFile: true, pidContent: "5556\n", setupProc: func(pr string) { writeTestProcStat(t, pr, 5556, "bash", 'S') }},
			{name: "zombie vault", hasPidFile: true, pidContent: "5557\n", setupProc: func(pr string) { writeTestProcStat(t, pr, 5557, "vault", 'Z') }},
			{name: "dead vault", hasPidFile: true, pidContent: "5558\n", setupProc: func(pr string) { writeTestProcStat(t, pr, 5558, "vault", 'X') }},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				pidFile := filepath.Join(t.TempDir(), "vault.pid")
				if tc.hasPidFile {
					if err := os.WriteFile(pidFile, []byte(tc.pidContent), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				procRoot := t.TempDir()
				if tc.setupProc != nil {
					tc.setupProc(procRoot)
				}
				got := callStatus(cfg, pidFile, procRoot)
				if got.State != "stopped" || got.Running {
					t.Fatalf("%s: got %+v, want stopped/false", tc.name, got)
				}
			})
		}
	})

	if runtime.GOOS == "linux" {
		t.Run("real linux procfs with disposable vault process", func(t *testing.T) {
			// Compile a tiny Go binary named "vault" instead of symlinking
			// /usr/bin/sleep: on distros using coreutils multicall binaries,
			// /proc/<pid>/stat reports the target binary's comm ("coreutils")
			// rather than the symlink basename.
			tmpDir := t.TempDir()
			srcPath := filepath.Join(tmpDir, "main.go")
			if err := os.WriteFile(srcPath, []byte("package main\n\nimport \"time\"\n\nfunc main() { time.Sleep(30 * time.Second) }\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			vaultProc := filepath.Join(tmpDir, "vault")
			buildCmd := exec.Command("go", "build", "-o", vaultProc, srcPath)
			if out, err := buildCmd.CombinedOutput(); err != nil {
				t.Fatalf("build disposable vault binary: %v\n%s", err, string(out))
			}
			cmd := exec.Command(vaultProc)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}()

			port := unusedLocalPort(t)
			cfg := writeTestVaultCfg(t, "127.0.0.1", port)
			pidFile := filepath.Join(t.TempDir(), "vault.pid")
			if err := os.WriteFile(pidFile, []byte(strconv.Itoa(cmd.Process.Pid)+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			got := callStatus(cfg, pidFile, "/proc")
			if got.State != "starting" || got.Running {
				t.Fatalf("real linux procfs starting: got %+v, want starting/false", got)
			}

			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			gotAfter := callStatus(cfg, pidFile, "/proc")
			if gotAfter.State != "stopped" || gotAfter.Running {
				t.Fatalf("real linux procfs after exit: got %+v, want stopped/false", gotAfter)
			}
		})
	}
}

type controlResponse struct {
	State    string `json:"state"`
	Running  bool   `json:"running"`
	Version  string `json:"version"`
	Success  bool   `json:"success"`
	ExitCode int    `json:"exit_code"`
	Output   string `json:"output"`
	Error    string `json:"error"`
	Reset    bool   `json:"reset"`
	Warning  string `json:"warning"`
}

func TestControlPHPResponses(t *testing.T) {
	php := requirePHPWithCurl(t)
	controlPath, err := filepath.Abs(filepath.Join("..", "plugin", "pages", "include", "control.php"))
	if err != nil {
		t.Fatal(err)
	}

	runControl := func(method string, post map[string]string, get map[string]string, cfgPath, pidFile, procRoot, rcPath, configPath string) (int, controlResponse) {
		t.Helper()
		postJSON, _ := json.Marshal(post)
		getJSON, _ := json.Marshal(get)
		code := fmt.Sprintf(`
			$_SERVER['REQUEST_METHOD'] = %q;
			$_POST = json_decode(%q, true) ?: [];
			$_GET = json_decode(%q, true) ?: [];
			$GLOBALS['VAULT_CFG'] = %q;
			$GLOBALS['VAULT_PIDFILE'] = %q;
			$GLOBALS['VAULT_PROC_ROOT'] = %q;
			$RC = %q;
			$PIDFILE = %q;
			$PROC_ROOT = %q;
			$CONFIG = %q;
			register_shutdown_function(function() { echo "\nHTTP_CODE:" . (http_response_code() ?: 200); });
			require %q;
		`, method, string(postJSON), string(getJSON), cfgPath, pidFile, procRoot, rcPath, pidFile, procRoot, configPath, controlPath)

		out, err := exec.Command(php, "-d", "display_errors=stderr", "-r", code).CombinedOutput()
		if err != nil {
			t.Fatalf("php control.php error: %v\noutput: %s", err, string(out))
		}
		parts := strings.Split(strings.TrimSpace(string(out)), "\nHTTP_CODE:")
		if len(parts) != 2 {
			t.Fatalf("unexpected control.php output %q", string(out))
		}
		httpCode, err := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err != nil {
			t.Fatalf("parse http code %q: %v", parts[1], err)
		}
		var resp controlResponse
		if err := json.Unmarshal([]byte(parts[0]), &resp); err != nil {
			t.Fatalf("unmarshal control.php json %q: %v", parts[0], err)
		}
		return httpCode, resp
	}

	t.Run("status reports running, starting, and stopped consistently", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","version":"2026.12.01"}`))
		}))
		host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
		if err != nil {
			srv.Close()
			t.Fatal(err)
		}
		cfg := writeTestVaultCfg(t, host, port)
		pidFile := filepath.Join(t.TempDir(), "vault.pid")
		procRoot := t.TempDir()

		code, resp := runControl("GET", nil, map[string]string{"action": "status"}, cfg, pidFile, procRoot, "/nonexistent/rc", cfg)
		srv.Close()
		if code != 200 || resp.State != "running" || !resp.Running || resp.Version != "2026.12.01" {
			t.Fatalf("running status = (%d, %+v)", code, resp)
		}

		if err := os.WriteFile(pidFile, []byte("7777\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		writeTestProcStat(t, procRoot, 7777, "vault", 'S')
		code, resp = runControl("POST", map[string]string{"action": "status"}, nil, cfg, pidFile, procRoot, "/nonexistent/rc", cfg)
		if code != 200 || resp.State != "starting" || resp.Running || resp.Version != "" {
			t.Fatalf("starting status = (%d, %+v)", code, resp)
		}

		_ = os.Remove(pidFile)
		code, resp = runControl("POST", map[string]string{"action": "status"}, nil, cfg, pidFile, procRoot, "/nonexistent/rc", cfg)
		if code != 200 || resp.State != "stopped" || resp.Running {
			t.Fatalf("stopped status = (%d, %+v)", code, resp)
		}
	})

	t.Run("GET mutation rejected with 405", func(t *testing.T) {
		cfg := writeTestVaultCfg(t, "127.0.0.1", unusedLocalPort(t))
		code, resp := runControl("GET", nil, map[string]string{"action": "start"}, cfg, filepath.Join(t.TempDir(), "vault.pid"), t.TempDir(), "/nonexistent/rc", cfg)
		if code != 405 || resp.Error == "" {
			t.Fatalf("GET start = (%d, %+v), want 405", code, resp)
		}
	})

	t.Run("start returning live starting process reports state=starting and running=false", func(t *testing.T) {
		dir := t.TempDir()
		port := unusedLocalPort(t)
		cfg := writeTestVaultCfg(t, "127.0.0.1", port)
		pidFile := filepath.Join(dir, "vault.pid")
		procRoot := filepath.Join(dir, "proc")
		writeTestProcStat(t, procRoot, 8888, "vault", 'S')

		rcStub := filepath.Join(dir, "rc.vault")
		rcScript := fmt.Sprintf("#!/bin/sh\necho 'Vault daemon started (PID: 8888)'\necho 8888 > %q\nexit 0\n", pidFile)
		if err := os.WriteFile(rcStub, []byte(rcScript), 0o700); err != nil {
			t.Fatal(err)
		}

		code, resp := runControl("POST", map[string]string{"action": "start"}, nil, cfg, pidFile, procRoot, rcStub, cfg)
		if code != 200 || !resp.Success || resp.ExitCode != 0 || resp.State != "starting" || resp.Running {
			t.Fatalf("start response = (%d, %+v), want success/starting/running=false", code, resp)
		}
	})

	t.Run("start failure preserves rc.vault error output", func(t *testing.T) {
		dir := t.TempDir()
		cfg := writeTestVaultCfg(t, "127.0.0.1", unusedLocalPort(t))
		pidFile := filepath.Join(dir, "vault.pid")
		procRoot := filepath.Join(dir, "proc")

		rcStub := filepath.Join(dir, "rc.vault")
		rcScript := "#!/bin/sh\necho 'Vault daemon failed to start: address already in use'\nexit 1\n"
		if err := os.WriteFile(rcStub, []byte(rcScript), 0o700); err != nil {
			t.Fatal(err)
		}

		code, resp := runControl("POST", map[string]string{"action": "start"}, nil, cfg, pidFile, procRoot, rcStub, cfg)
		if code != 200 || resp.Success || resp.ExitCode != 1 || resp.State != "stopped" || resp.Running || !strings.Contains(resp.Error, "address already in use") {
			t.Fatalf("failed start = (%d, %+v)", code, resp)
		}
	})

	t.Run("reset-config treats starting daemon as live and restarts", func(t *testing.T) {
		dir := t.TempDir()
		cfg := filepath.Join(dir, "vault.cfg")
		if err := os.WriteFile(cfg, []byte("SERVICE='yes'\nPORT='29999'\nBIND_ADDRESS='0.0.0.0'\nSNAPSHOT_PATH='/mnt/cache/.vault/vault.db'\nUSB_BACKUP_ENABLED='false'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		pidFile := filepath.Join(dir, "vault.pid")
		if err := os.WriteFile(pidFile, []byte("9001\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		procRoot := filepath.Join(dir, "proc")
		writeTestProcStat(t, procRoot, 9001, "vault", 'S')

		marker := filepath.Join(dir, "restarted")
		rcStub := filepath.Join(dir, "rc.vault")
		rcScript := fmt.Sprintf("#!/bin/sh\necho \"$1\" > %q\nexit 0\n", marker)
		if err := os.WriteFile(rcStub, []byte(rcScript), 0o700); err != nil {
			t.Fatal(err)
		}

		code, resp := runControl("POST", map[string]string{"action": "reset-config"}, nil, cfg, pidFile, procRoot, rcStub, cfg)
		if code != 200 || !resp.Reset || resp.State != "starting" || resp.Running {
			t.Fatalf("reset-config = (%d, %+v)", code, resp)
		}
		gotMarker, err := os.ReadFile(marker)
		if err != nil || strings.TrimSpace(string(gotMarker)) != "restart" {
			t.Fatalf("expected rc.vault restart to be called while starting, got %q (err=%v)", string(gotMarker), err)
		}
		cfgBytes, err := os.ReadFile(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(cfgBytes), "USB_BACKUP_ENABLED='false'") || !strings.Contains(string(cfgBytes), "PORT='24085'") {
			t.Fatalf("unexpected reset vault.cfg:\n%s", string(cfgBytes))
		}
	})
}

func renderVaultPageHTML(t *testing.T, php, cfgPath, pidFile, procRoot string) string {
	t.Helper()
	apiPath, err := filepath.Abs(filepath.Join("..", "plugin", "pages", "include", "api.php"))
	if err != nil {
		t.Fatal(err)
	}
	pagePath, err := filepath.Abs(filepath.Join("..", "plugin", "pages", "Vault.page"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(pagePath)
	if err != nil {
		t.Fatal(err)
	}
	_, body, ok := strings.Cut(string(raw), "---\n")
	if !ok {
		t.Fatalf("Vault.page missing Unraid header separator")
	}
	tmpPage := filepath.Join(t.TempDir(), "Vault.rendered.php")
	if err := os.WriteFile(tmpPage, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	code := fmt.Sprintf(`
		$GLOBALS['VAULT_CFG'] = %q;
		$GLOBALS['VAULT_PIDFILE'] = %q;
		$GLOBALS['VAULT_PROC_ROOT'] = %q;
		$var = ['csrf_token' => 'test-csrf-token'];
		require %q;
		require %q;
	`, cfgPath, pidFile, procRoot, apiPath, tmpPage)

	out, err := exec.Command(php, "-d", "display_errors=stderr", "-r", code).CombinedOutput()
	if err != nil {
		t.Fatalf("php render Vault.page: %v\noutput: %s", err, string(out))
	}
	return string(out)
}

func TestVaultPageInitialRenderStates(t *testing.T) {
	php := requirePHPWithCurl(t)

	t.Run("running renders RUNNING, green-orb, version, webui, Stop+Restart", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","version":"2026.12.02"}`))
		}))
		defer srv.Close()
		host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		cfg := writeTestVaultCfg(t, host, port)
		html := renderVaultPageHTML(t, php, cfg, filepath.Join(t.TempDir(), "missing.pid"), t.TempDir())

		for _, want := range []string{
			`class="fa fa-circle green-orb"`,
			`class="vault-status-text running"`,
			`RUNNING`,
			`v2026.12.02`,
			`id="vault-webui" style="display: block;"`,
			`id="vault-btn-startstop" value="Stop"`,
			`id="vault-btn-restart" value="Restart" onclick="serviceControl('restart')">`,
		} {
			if !strings.Contains(html, want) {
				t.Errorf("running Vault.page missing %q", want)
			}
		}
	})

	t.Run("starting renders STARTING..., yellow-orb, hidden webui/version, disabled controls", func(t *testing.T) {
		cfg := writeTestVaultCfg(t, "127.0.0.1", unusedLocalPort(t))
		pidFile := filepath.Join(t.TempDir(), "vault.pid")
		if err := os.WriteFile(pidFile, []byte("6060\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		procRoot := t.TempDir()
		writeTestProcStat(t, procRoot, 6060, "vault", 'S')

		html := renderVaultPageHTML(t, php, cfg, pidFile, procRoot)
		for _, want := range []string{
			`class="fa fa-circle yellow-orb"`,
			`class="vault-status-text starting"`,
			`STARTING…`,
			`id="vault-webui" style="display: none;"`,
			`id="vault-btn-startstop"`,
			`disabled`,
			`id="vault-btn-restart" value="Restart" onclick="serviceControl('restart')" disabled`,
		} {
			if !strings.Contains(html, want) {
				t.Errorf("starting Vault.page missing %q", want)
			}
		}
	})

	t.Run("stopped renders STOPPED, grey-orb, Start enabled, Restart disabled", func(t *testing.T) {
		cfg := writeTestVaultCfg(t, "127.0.0.1", unusedLocalPort(t))
		html := renderVaultPageHTML(t, php, cfg, filepath.Join(t.TempDir(), "missing.pid"), t.TempDir())
		for _, want := range []string{
			`class="fa fa-circle grey-orb"`,
			`class="vault-status-text stopped"`,
			`STOPPED`,
			`id="vault-webui" style="display: none;"`,
			`id="vault-btn-startstop" value="Start" onclick="serviceControl('start')">`,
			`id="vault-btn-restart" value="Restart" onclick="serviceControl('restart')" disabled`,
		} {
			if !strings.Contains(html, want) {
				t.Errorf("stopped Vault.page missing %q", want)
			}
		}
	})
}

func TestVaultPageJavaScriptStateTransitionsAndPolling(t *testing.T) {
	php := requirePHPWithCurl(t)
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node is required for Vault.page JS tests: %v", err)
	}

	// Render Vault.page in starting, stopped, and running modes to obtain real script + initial DOM traits.
	cfg := writeTestVaultCfg(t, "127.0.0.1", unusedLocalPort(t))
	pidFile := filepath.Join(t.TempDir(), "vault.pid")
	if err := os.WriteFile(pidFile, []byte("7171\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	procRoot := t.TempDir()
	writeTestProcStat(t, procRoot, 7171, "vault", 'S')

	startingHTML := renderVaultPageHTML(t, php, cfg, pidFile, procRoot)
	_, afterScript, ok := strings.Cut(startingHTML, "<script>")
	if !ok {
		t.Fatal("rendered Vault.page missing <script>")
	}
	scriptBody, _, ok := strings.Cut(afterScript, "</script>")
	if !ok {
		t.Fatal("rendered Vault.page missing </script>")
	}

	harness := `
const assert = require('node:assert/strict');
const vm = require('node:vm');

function makeEnv(initialState, initialApplyStorage) {
  let nextTimerId = 1;
  const timers = new Map();
  const xhrs = [];
  const listeners = {};
  const storageMap = new Map();
  if (initialApplyStorage) {
    storageMap.set('vaultApply', JSON.stringify(initialApplyStorage));
  }

  function makeClassList(el) {
    return {
      contains(cls) {
        return String(el.className || '').split(/\s+/).includes(cls);
      }
    };
  }

  function makeEl(id, opts = {}) {
    const el = {
      id,
      className: opts.className || '',
      textContent: opts.textContent || '',
      value: opts.value || '',
      disabled: !!opts.disabled,
      style: { display: opts.display || 'block' },
      onclick: opts.onclick || null,
      addEventListener(ev, fn) {
        (listeners[id + ':' + ev] = listeners[id + ':' + ev] || []).push(fn);
      },
    };
    el.classList = makeClassList(el);
    return el;
  }

  const elements = {
    'vault-status-orb': makeEl('vault-status-orb', {
      className: initialState === 'running' ? 'fa fa-circle green-orb' : initialState === 'starting' ? 'fa fa-circle yellow-orb' : 'fa fa-circle grey-orb'
    }),
    'vault-status-text': makeEl('vault-status-text', {
      className: 'vault-status-text ' + initialState,
      textContent: initialState === 'running' ? 'RUNNING' : initialState === 'starting' ? 'STARTING…' : 'STOPPED'
    }),
    'vault-version': makeEl('vault-version', {
      display: initialState === 'running' ? 'inline' : 'none',
      textContent: initialState === 'running' ? 'v2026.11.0' : ''
    }),
    'vault-webui': makeEl('vault-webui', {
      display: initialState === 'running' ? 'block' : 'none'
    }),
    'vault-btn-startstop': makeEl('vault-btn-startstop', {
      value: initialState === 'running' ? 'Stop' : 'Start',
      disabled: initialState === 'starting'
    }),
    'vault-btn-restart': makeEl('vault-btn-restart', {
      value: 'Restart',
      disabled: initialState !== 'running'
    }),
    'vault-control-error': makeEl('vault-control-error', { display: 'none', textContent: '' }),
    'vault-apply-status': makeEl('vault-apply-status', { display: 'none', textContent: '' }),
    'vaultConfigForm': makeEl('vaultConfigForm'),
  };

  class FakeXHR {
    constructor() {
      this.readyState = 0;
      this.status = 0;
      this.responseText = '';
      this.timeout = 0;
      this.aborted = false;
      this.headers = {};
      xhrs.push(this);
    }
    open(method, url, async) {
      this.method = method;
      this.url = url;
    }
    setRequestHeader(k, v) { this.headers[k] = v; }
    send(body) { this.body = body; }
    abort() { this.aborted = true; }
    respond(status, bodyObj) {
      if (this.aborted) return;
      this.status = status;
      this.responseText = typeof bodyObj === 'string' ? bodyObj : JSON.stringify(bodyObj);
      this.readyState = 4;
      if (this.onreadystatechange) this.onreadystatechange();
    }
    triggerTimeout() {
      if (this.aborted) return;
      if (this.ontimeout) this.ontimeout();
    }
    triggerError() {
      if (this.aborted) return;
      if (this.onerror) this.onerror();
    }
  }

  const sandbox = {
    console,
    Date,
    JSON,
    encodeURIComponent,
    XMLHttpRequest: FakeXHR,
    document: {
      getElementById(id) { return elements[id] || null; }
    },
    window: {
      addEventListener(ev, fn) {
        (listeners['window:' + ev] = listeners['window:' + ev] || []).push(fn);
      }
    },
    sessionStorage: {
      getItem(k) { return storageMap.has(k) ? storageMap.get(k) : null; },
      setItem(k, v) { storageMap.set(k, v); },
      removeItem(k) { storageMap.delete(k); },
    },
    location: { reloadCalls: 0, reload() { this.reloadCalls++; } },
    confirm: () => true,
    alert: () => {},
    setTimeout(fn, ms) {
      const id = nextTimerId++;
      timers.set(id, { fn, ms });
      return id;
    },
    clearTimeout(id) {
      timers.delete(id);
    },
    runNextTimer() {
      const first = timers.entries().next();
      if (first.done) throw new Error('no pending timer');
      const [id, item] = first.value;
      timers.delete(id);
      item.fn();
      return item.ms;
    },
    timerCount() { return timers.size; },
    xhrs,
    elements,
    listeners,
  };
  sandbox.globalThis = sandbox;
  vm.runInNewContext(SCRIPT_SOURCE, sandbox);
  return sandbox;
}

// 1. Initial STARTING... polls automatically, survives transient errors, and transitions to RUNNING.
{
  const env = makeEnv('starting');
  assert.equal(env.timerCount(), 1, 'initial starting state should schedule status poll');
  const delay1 = env.runNextTimer();
  assert.equal(delay1, 1200);
  assert.equal(env.xhrs.length, 1);
  assert.ok(env.xhrs[0].timeout > 0, 'status poll must set request timeout');
  assert.match(env.xhrs[0].body, /action=status/);

  // Transient malformed / 502 error must NOT transition to STOPPED.
  env.xhrs[0].respond(502, 'bad gateway');
  assert.equal(env.elements['vault-status-text'].textContent, 'STARTING…');
  assert.equal(env.elements['vault-control-error'].style.display, 'none');
  assert.equal(env.timerCount(), 1, 'transient error must reschedule poll');

  // Next poll returns starting again.
  env.runNextTimer();
  assert.equal(env.xhrs.length, 2);
  env.xhrs[1].respond(200, { state: 'starting', running: false });
  assert.equal(env.elements['vault-status-text'].textContent, 'STARTING…');
  assert.equal(env.elements['vault-webui'].style.display, 'none');
  assert.equal(env.elements['vault-btn-startstop'].disabled, true);
  assert.equal(env.elements['vault-btn-restart'].disabled, true);
  assert.equal(env.timerCount(), 1);

  // Next poll returns running with version -> transitions to RUNNING and stops polling.
  env.runNextTimer();
  assert.equal(env.xhrs.length, 3);
  env.xhrs[2].respond(200, { state: 'running', running: true, version: '2026.12.05' });
  assert.equal(env.elements['vault-status-text'].textContent, 'RUNNING');
  assert.equal(env.elements['vault-status-orb'].className, 'fa fa-circle green-orb');
  assert.equal(env.elements['vault-version'].textContent, 'v2026.12.05');
  assert.equal(env.elements['vault-version'].style.display, 'inline');
  assert.equal(env.elements['vault-webui'].style.display, 'block');
  assert.equal(env.elements['vault-btn-startstop'].value, 'Stop');
  assert.equal(env.elements['vault-btn-startstop'].disabled, false);
  assert.equal(env.elements['vault-btn-restart'].disabled, false);
  assert.equal(env.timerCount(), 0);
}

// 2. Initial STARTING... -> process exits -> transitions to STOPPED with check-the-Vault-log error.
{
  const env = makeEnv('starting');
  env.runNextTimer();
  env.xhrs[0].respond(200, { state: 'stopped', running: false });
  assert.equal(env.elements['vault-status-text'].textContent, 'STOPPED');
  assert.equal(env.elements['vault-status-orb'].className, 'fa fa-circle grey-orb');
  assert.equal(env.elements['vault-btn-startstop'].value, 'Start');
  assert.equal(env.elements['vault-btn-startstop'].disabled, false);
  assert.equal(env.elements['vault-btn-restart'].disabled, true);
  assert.equal(env.elements['vault-control-error'].style.display, 'block');
  assert.match(env.elements['vault-control-error'].textContent, /Vault log/i);
  assert.equal(env.timerCount(), 0);
}

// 3. Start click from STOPPED -> starting -> polling -> RUNNING, plus stale-action cancellation.
{
  const env = makeEnv('stopped');
  assert.equal(env.timerCount(), 0);
  env.serviceControl('start');
  assert.equal(env.xhrs.length, 1);
  assert.match(env.xhrs[0].body, /action=start/);
  env.xhrs[0].respond(200, { state: 'starting', running: false, success: true, exit_code: 0 });
  assert.equal(env.elements['vault-status-text'].textContent, 'STARTING…');
  assert.equal(env.elements['vault-btn-startstop'].disabled, true);
  assert.equal(env.elements['vault-btn-restart'].disabled, true);
  assert.equal(env.timerCount(), 1);

  env.runNextTimer();
  assert.equal(env.xhrs.length, 2);
  // Start a Restart before the in-flight status XHR resolves; the stale XHR must be aborted/ignored.
  env.serviceControl('restart');
  assert.equal(env.xhrs[1].aborted, true, 'newer action must abort prior poll XHR');
  env.xhrs[2].respond(200, { state: 'starting', running: false, success: true, exit_code: 0 });
  env.runNextTimer();
  env.xhrs[3].respond(200, { state: 'running', running: true, version: '2026.12.06' });
  assert.equal(env.elements['vault-status-text'].textContent, 'RUNNING');
  assert.equal(env.elements['vault-btn-restart'].disabled, false);
  assert.equal(env.timerCount(), 0);
}

// 4. Configuration Apply shares the poller, allows bounded PID gap, tracks STARTING..., and finishes RUNNING.
{
  const env = makeEnv('stopped', { t: Date.now(), wasRunning: true });
  assert.equal(env.elements['vault-apply-status'].style.display, 'block');
  assert.equal(env.xhrs.length, 1, 'pollAfterApply should immediately check status');
  // Brief PID gap during rc.vault restart.
  env.xhrs[0].respond(200, { state: 'stopped', running: false });
  assert.equal(env.elements['vault-control-error'].style.display, 'none', 'PID gap must not fail prematurely');
  assert.equal(env.timerCount(), 1);

  // Daemon starts up into STARTING...
  env.runNextTimer();
  env.xhrs[1].respond(200, { state: 'starting', running: false });
  assert.equal(env.elements['vault-status-text'].textContent, 'STARTING…');
  assert.equal(env.timerCount(), 1);

  // Health becomes ready.
  env.runNextTimer();
  env.xhrs[2].respond(200, { state: 'running', running: true, version: '2026.12.07' });
  assert.equal(env.elements['vault-status-text'].textContent, 'RUNNING');
  assert.equal(env.elements['vault-apply-status'].style.display, 'none');
  assert.equal(env.elements['vault-control-error'].style.display, 'none');
  assert.equal(env.timerCount(), 0);
}

// 5. pagehide/beforeunload clears pending timers and aborts in-flight poll XHR.
{
  const env = makeEnv('starting');
  env.runNextTimer();
  assert.equal(env.xhrs.length, 1);
  for (const fn of (env.listeners['window:beforeunload'] || [])) fn();
  assert.equal(env.xhrs[0].aborted, true);
  assert.equal(env.timerCount(), 0);
}
`
	fullJS := "const SCRIPT_SOURCE = " + mustJSON(t, scriptBody) + ";\n" + harness
	cmd := exec.Command(node, "-e", fullJS)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Vault.page JS harness failed: %v\noutput: %s", err, string(out))
	}
}

func mustJSON(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
