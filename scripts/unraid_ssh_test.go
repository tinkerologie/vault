package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	fixtureHost = "unraid-fixture.invalid"
	fixtureUser = "fixtureuser"
	fixtureKey  = "id_fixture_key"
)

const fixtureInventory = `all:
  vars:
    ansible_host: wrong-scope.invalid
  hosts:
    other:
      ansible_host: other.invalid
    unraid:
      # ansible_host: commented.invalid
      ansible_host: ` + fixtureHost + ` # the test server
      ansible_user: "` + fixtureUser + `"
      ansible_ssh_private_key_file: '~/keys dir/` + fixtureKey + `'
      ansible_ssh_common_args: >-
        -o IdentitiesOnly=yes
      api_port: 24999
`

// fakeSSH records each call, one argument per line, and keeps the master
// connection's state in a file. Like ssh, its errors name the host and key.
const fakeSSH = `#!/usr/bin/env bash
record="$(printf '%s\n' CALL "$@")"
printf '%s\n' "$record" >>"$FAKE_ROOT/calls"
case " $* " in
	*" -O check "*) [ -f "$FAKE_ROOT/master" ] || { echo "no master for ` + fixtureHost + `" >&2; exit 255; } ;;
	*" -O exit "*) rm -f "$FAKE_ROOT/master" ;;
	*" -O forward "*) [ -z "${FAKE_FORWARD_FAILS:-}" ] || { echo "` + fixtureHost + ` forward failed" >&2; exit 255; } ;;
	*" -M "*)
		if [ -n "${FAKE_CONNECT_ERROR:-}" ]; then
			echo "` + fixtureUser + `@` + fixtureHost + `: $FAKE_CONNECT_ERROR (` + fixtureKey + `)" >&2
			exit 255
		fi
		sleep "${FAKE_CONNECT_DELAY:-0}"
		touch "$FAKE_ROOT/master"
		;;
	*) echo "remote output"; exit "${FAKE_REMOTE_EXIT:-0}" ;;
esac
`

type sshHarness struct {
	t    *testing.T
	root string
}

func newSSHHarness(t *testing.T, inventory string) *sshHarness {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs bash")
	}
	h := &sshHarness{t: t, root: t.TempDir()}
	h.write("bin/ssh", fakeSSH, 0o700)
	h.write("keys dir/"+fixtureKey, "synthetic key material\n", 0o600)
	if inventory != "" {
		h.write("inventory.yml", inventory, 0o600)
	}
	return h
}

func (h *sshHarness) write(name, content string, mode os.FileMode) {
	h.t.Helper()
	path := filepath.Join(h.root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		h.t.Fatal(err)
	}
}

// run runs the script and fails the test if any private value is printed.
func (h *sshHarness) run(env []string, args ...string) (output string, exit int) {
	h.t.Helper()
	cmd := exec.Command("./unraid-ssh", args...)
	cmd.Env = append([]string{
		"HOME=" + h.root,
		"FAKE_ROOT=" + h.root,
		"PATH=" + filepath.Join(h.root, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"),
		"VAULT_INVENTORY=" + filepath.Join(h.root, "inventory.yml"),
	}, env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if _, ok := err.(*exec.ExitError); !ok {
			h.t.Fatal(err)
		}
	}
	for _, private := range []string{fixtureHost, fixtureUser, fixtureKey, "keys dir", "synthetic key material"} {
		if strings.Contains(string(out), private) {
			h.t.Errorf("%v printed the private value %q:\n%s", args, private, out)
		}
	}
	return string(out), cmd.ProcessState.ExitCode()
}

// calls returns the recorded ssh calls, each with its arguments joined by "|".
func (h *sshHarness) calls() []string {
	h.t.Helper()
	data, err := os.ReadFile(filepath.Join(h.root, "calls"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		h.t.Fatal(err)
	}
	var calls []string
	for _, call := range strings.Split(string(data), "CALL\n")[1:] {
		calls = append(calls, strings.ReplaceAll(strings.TrimSuffix(call, "\n"), "\n", "|"))
	}
	return calls
}

func (h *sshHarness) masters() (masters []string) {
	h.t.Helper()
	for _, call := range h.calls() {
		if strings.Contains(call, "|-M|") {
			masters = append(masters, call)
		}
	}
	return masters
}

func TestUnraidSSHRunsCommandsOverOneConnection(t *testing.T) {
	h := newSSHHarness(t, fixtureInventory)
	for range 2 {
		if out, exit := h.run(nil, "docker", "ps -a"); exit != 0 || out != "remote output\n" {
			t.Fatalf("exit %d, output %q", exit, out)
		}
	}
	masters := h.masters()
	if len(masters) != 1 {
		t.Fatalf("opened %d connections, want 1 shared by both commands: %v", len(masters), masters)
	}
	for _, want := range []string{
		"|-i|" + filepath.Join(h.root, "keys dir", fixtureKey) + "|", "|-l|" + fixtureUser + "|--|" + fixtureHost,
		"|IdentitiesOnly=yes|", "|BatchMode=yes|", "|StrictHostKeyChecking=accept-new|",
	} {
		if !strings.Contains(masters[0], want) {
			t.Errorf("connection arguments %q lack %q", masters[0], want)
		}
	}
	calls := h.calls()
	last := calls[len(calls)-1]
	if !strings.HasSuffix(last, "|--|"+fixtureHost+"|docker|ps -a") || !strings.Contains(last, "|ProxyCommand=false|") {
		t.Errorf("command call = %q", last)
	}
	if _, exit := h.run([]string{"FAKE_REMOTE_EXIT=7"}, "false"); exit != 7 {
		t.Errorf("exit = %d, want the remote command's 7", exit)
	}
}

// Calls that start together must share one connection, not replace each other's.
func TestUnraidSSHConcurrentCallsShareOneConnection(t *testing.T) {
	h := newSSHHarness(t, fixtureInventory)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if out, exit := h.run([]string{"FAKE_CONNECT_DELAY=0.3"}, "uptime"); exit != 0 {
				t.Errorf("exit %d, output %q", exit, out)
			}
		})
	}
	wg.Wait()
	if masters := h.masters(); len(masters) != 1 {
		t.Errorf("opened %d connections, want 1", len(masters))
	}
	if locks, _ := filepath.Glob(filepath.Join(h.root, ".ssh", "*.lock")); len(locks) != 0 {
		t.Errorf("lock left behind: %v", locks)
	}
}

// Closing while another call connects must not leave that connection running.
func TestUnraidSSHCloseWaitsForAConnectingCall(t *testing.T) {
	h := newSSHHarness(t, fixtureInventory)
	done := make(chan struct{})
	go func() {
		defer close(done)
		// Its command may find the connection closed again, so ignore the result.
		h.run([]string{"FAKE_CONNECT_DELAY=1"}, "uptime")
	}()
	for start := time.Now(); len(h.masters()) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 20*time.Second {
			t.Fatal("the first call never started to connect")
		}
	}
	if out, exit := h.run(nil, "--close"); exit != 0 {
		t.Errorf("--close: exit %d, output %q", exit, out)
	}
	<-done
	if _, err := os.Stat(filepath.Join(h.root, "master")); !os.IsNotExist(err) {
		t.Errorf("a connection is still open after --close: %v", err)
	}
}

func TestUnraidSSHTunnelAndClose(t *testing.T) {
	h := newSSHHarness(t, fixtureInventory)
	out, exit := h.run(nil, "--tunnel")
	if exit != 0 || out != "Vault API: http://127.0.0.1:24185/api/v1\n" {
		t.Fatalf("exit %d, output %q", exit, out)
	}
	calls := h.calls()
	if last := calls[len(calls)-1]; !strings.Contains(last, "|-O|forward|-L|127.0.0.1:24185:127.0.0.1:24999|") {
		t.Errorf("tunnel call = %q", last)
	}
	if out, exit := h.run([]string{"VAULT_TUNNEL_PORT=24186", "FAKE_FORWARD_FAILS=1"}, "--tunnel"); exit != 1 || !strings.Contains(out, "port 24186 may be in use") {
		t.Errorf("busy port: exit %d, output %q", exit, out)
	}

	for range 2 { // closing again is not an error
		if out, exit := h.run(nil, "--close"); exit != 0 || out != "" {
			t.Errorf("--close: exit %d, output %q", exit, out)
		}
	}
	if _, err := os.Stat(filepath.Join(h.root, "master")); !os.IsNotExist(err) {
		t.Errorf("the shared connection is still open: %v", err)
	}
}

func TestUnraidSSHConnectionErrorsNameNothingPrivate(t *testing.T) {
	for message, want := range map[string]string{
		"Permission denied (publickey).": "refused the SSH key",
		"Host key verification failed.":  "host key changed",
		"Connection timed out":           "could not connect",
	} {
		h := newSSHHarness(t, fixtureInventory)
		out, exit := h.run([]string{"FAKE_CONNECT_ERROR=" + message}, "uptime")
		if exit != 1 || !strings.Contains(out, want) {
			t.Errorf("%s: exit %d, output %q; want %q", message, exit, out, want)
		}
	}
}

func TestUnraidSSHRejectsBadInput(t *testing.T) {
	replace := func(from, to string) string {
		if !strings.Contains(fixtureInventory, from) {
			t.Fatalf("fixture lacks %q", from)
		}
		return strings.Replace(fixtureInventory, from, to, 1)
	}
	for name, tc := range map[string]struct {
		inventory string
		env, args []string
		want      string
		exit      int
	}{
		"no inventory":     {"", nil, []string{"uptime"}, "no inventory found", 1},
		"no unraid host":   {replace("    unraid:", "    tower:"), nil, []string{"uptime"}, "ansible_host is missing", 1},
		"no host":          {replace("ansible_host: "+fixtureHost, "unused: x"), nil, []string{"uptime"}, "ansible_host is missing", 1},
		"option as host":   {replace(fixtureHost, "-oProxyCommand=x"), nil, []string{"uptime"}, "ansible_host is missing or not a plain", 1},
		"no user":          {replace("ansible_user", "unused"), nil, []string{"uptime"}, "ansible_user is missing", 1},
		"no key":           {replace("ansible_ssh_private_key_file", "unused"), nil, []string{"uptime"}, "ansible_ssh_private_key_file is missing", 1},
		"key file is gone": {replace(fixtureKey, "nowhere"), nil, []string{"uptime"}, "does not exist", 1},
		"bad port":         {replace("24999", "http"), nil, []string{"--tunnel"}, "must be port numbers", 1},
		"bad tunnel port":  {fixtureInventory, []string{"VAULT_TUNNEL_PORT=1:evil"}, []string{"--tunnel"}, "must be port numbers", 1},
		"no arguments":     {fixtureInventory, nil, nil, "usage:", 2},
		"unknown option":   {fixtureInventory, nil, []string{"--verbose"}, "usage:", 2},
		"tunnel and more":  {fixtureInventory, nil, []string{"--tunnel", "uptime"}, "usage:", 2},
		"help":             {"", nil, []string{"--help"}, "usage:", 0},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSSHHarness(t, tc.inventory)
			out, exit := h.run(tc.env, tc.args...)
			if exit != tc.exit || !strings.Contains(out, tc.want) {
				t.Errorf("exit %d, output %q; want %d, %q", exit, out, tc.exit, tc.want)
			}
			if calls := h.calls(); len(calls) != 0 {
				t.Errorf("ssh was called: %v", calls)
			}
		})
	}
}
