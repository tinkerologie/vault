package pbs_test

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/pbs"
)

// The live tests need a real Proxmox Backup Server and are skipped without one.
// docs/agents/pbs-testing.md tells how to set it up and lists the variables.

func liveTarget(t *testing.T) *target {
	t.Helper()
	addr := os.Getenv("VAULT_PBS_TEST_ADDR")
	if addr == "" {
		t.Skip("VAULT_PBS_TEST_ADDR is not set")
	}
	host, port, err := net.SplitHostPort(addr)
	must(t, err)
	cfg := pbs.Config{
		Host:        host,
		Datastore:   os.Getenv("VAULT_PBS_TEST_DATASTORE"),
		TokenID:     os.Getenv("VAULT_PBS_TEST_TOKEN"),
		TokenSecret: os.Getenv("VAULT_PBS_TEST_SECRET"),
		Fingerprint: os.Getenv("VAULT_PBS_TEST_FINGERPRINT"),
	}
	cfg.Port, err = strconv.Atoi(port)
	must(t, err)
	tgt := &target{cfg: cfg, other: cfg, none: cfg}
	tgt.other.TokenID = os.Getenv("VAULT_PBS_TEST_OTHER_TOKEN")
	tgt.other.TokenSecret = os.Getenv("VAULT_PBS_TEST_OTHER_SECRET")
	tgt.none.TokenID = os.Getenv("VAULT_PBS_TEST_NONE_TOKEN")
	tgt.none.TokenSecret = os.Getenv("VAULT_PBS_TEST_NONE_SECRET")
	tgt.user = withPassword(cfg, os.Getenv("VAULT_PBS_TEST_USER"), os.Getenv("VAULT_PBS_TEST_PASSWORD"))
	// The certificate of a new server signs itself.
	conn, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true}) // #nosec G402 -- a test server
	must(t, err)
	defer func() { _ = conn.Close() }()
	tgt.caCert = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: conn.ConnectionState().PeerCertificates[0].Raw}))
	return tgt
}

func TestLiveContract(t *testing.T) {
	tgt := liveTarget(t)
	for name, test := range contract {
		t.Run(name, func(t *testing.T) { test(t, tgt) })
	}
}

func TestLiveMemory(t *testing.T) {
	tgt := liveTarget(t)
	const limit = 200 << 20
	for _, size := range []int64{150 << 20, 900 << 20} {
		if res := moveBigFile(t, tgt, size); res.up > limit || res.down > limit {
			t.Errorf("more than %d MiB", limit>>20)
		}
	}
}

// TestLiveIdle leaves a session alone for VAULT_PBS_TEST_IDLE, such as "10m".
func TestLiveIdle(t *testing.T) {
	tgt := liveTarget(t)
	idle, err := time.ParseDuration(os.Getenv("VAULT_PBS_TEST_IDLE"))
	if err != nil {
		t.Skip("VAULT_PBS_TEST_IDLE is not set")
	}
	c, ref := connect(t, tgt.cfg), newRef(t)
	b := begin(t, c, ref)
	_, err = b.AddArchive(t.Context(), "before", small)
	must(t, err)
	time.Sleep(idle)
	_, err = b.AddArchive(t.Context(), "after", small)
	must(t, err)
	must(t, b.Commit(t.Context()))
	s := open(t, c, ref)
	time.Sleep(idle)
	extract(t, s, "after")
}

// official runs proxmox-backup-client, or skips the test.
func official(t *testing.T, cfg pbs.Config, args ...string) {
	t.Helper()
	if _, err := exec.LookPath("proxmox-backup-client"); err != nil {
		t.Skip("proxmox-backup-client is not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute) // also runs in a cleanup
	defer cancel()
	cmd := exec.CommandContext(ctx, "proxmox-backup-client", args...)
	cmd.Env = append(os.Environ(),
		"PBS_REPOSITORY="+cfg.TokenID+"@"+net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))+":"+cfg.Datastore,
		"PBS_PASSWORD="+cfg.TokenSecret, "PBS_FINGERPRINT="+cfg.Fingerprint)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("proxmox-backup-client %s: %v\n%s", args[0], err, out)
	}
}

// The official client restores what Vault wrote.
func TestLiveOfficialRestore(t *testing.T) {
	tgt := liveTarget(t)
	c, ref := connect(t, tgt.cfg), newRef(t)
	trees := map[string]string{"one": makeTree(t, 21), "two": makeTree(t, 81)}
	b := begin(t, c, ref)
	for name, dir := range trees {
		_, err := b.AddArchive(t.Context(), name, pbs.Dir(dir))
		must(t, err)
	}
	must(t, b.AddBlob(t.Context(), "vault.json", []byte("{}")))
	must(t, b.Commit(t.Context()))
	s := open(t, c, ref)
	for name, dir := range trees {
		out := filepath.Join(t.TempDir(), "official")
		official(t, tgt.cfg, "restore", ref.String(), name+".pxar", out)
		sameTree(t, out, dir)
		sameTree(t, extract(t, s, name), dir)
	}
	out := filepath.Join(t.TempDir(), "vault.json")
	official(t, tgt.cfg, "restore", ref.String(), "vault.json", out)
	if raw, err := os.ReadFile(out); err != nil || string(raw) != "{}" {
		t.Errorf("blob %q, %v", raw, err)
	}
}

// Vault restores what the official client wrote: "legacy" is PXAR version 1,
// and "data" is version 2.
func TestLiveOfficialBackup(t *testing.T) {
	tgt := liveTarget(t)
	c := connect(t, tgt.cfg)
	for _, mode := range []string{"legacy", "data"} {
		t.Run(mode, func(t *testing.T) {
			dir, ref := makeTree(t, 31), newRef(t)
			ref.ID = strings.ToLower(ref.ID)
			t.Cleanup(func() { official(t, tgt.cfg, "snapshot", "forget", ref.String()) })
			official(t, tgt.cfg, "backup", "tree.pxar:"+dir, "--backup-id", ref.ID,
				"--backup-time", strconv.FormatInt(ref.Time, 10), "--change-detection-mode", mode)
			files, err := c.Files(t.Context(), ref)
			must(t, err)
			for _, f := range files {
				t.Logf("%s %d bytes", f.Name, f.Size)
			}
			sameTree(t, extract(t, open(t, c, ref), "tree"), dir)
		})
	}
}

// PBS finds no fault in what Vault wrote. This one runs on the server itself.
func TestLiveVerify(t *testing.T) {
	tgt := liveTarget(t)
	if _, err := exec.LookPath("proxmox-backup-manager"); err != nil {
		t.Skip("proxmox-backup-manager is not installed")
	}
	c, ref := connect(t, tgt.cfg), newRef(t)
	b := begin(t, c, ref)
	_, err := b.AddArchive(t.Context(), "bad", brokenTree(func() error { return errSource }))
	wantErr(t, err, errSource)
	_, err = b.AddArchive(t.Context(), "one", pbs.Dir(makeTree(t, 41)))
	must(t, err)
	must(t, b.Commit(t.Context()))
	out, err := exec.CommandContext(t.Context(), "proxmox-backup-manager", "verify", tgt.cfg.Datastore,
		"--ignore-verified", "false").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "TASK OK") || !strings.Contains(string(out), ref.ID) {
		t.Errorf("verify: %v\n%s", err, out)
	}
	for line := range strings.Lines(string(out)) {
		t.Log(strings.TrimSpace(line))
	}
}

// TestLiveTickets needs a server whose clock can be moved: VAULT_PBS_TEST_CLOCK
// names a file for libfaketime. The server is then three hours ahead, so its
// tickets have ended while a backup and a restore are open.
func TestLiveTickets(t *testing.T) {
	tgt := liveTarget(t)
	clock := os.Getenv("VAULT_PBS_TEST_CLOCK")
	if clock == "" {
		t.Skip("VAULT_PBS_TEST_CLOCK is not set")
	}
	jump := func(to string) {
		t.Helper()
		// libfaketime ends the server when it reads an empty file.
		must(t, os.WriteFile(clock+".new", []byte(to), 0o644)) // #nosec G306 -- the server reads it as another user
		must(t, os.Rename(clock+".new", clock))
		time.Sleep(2 * time.Second)
	}
	c, old, ref := connect(t, tgt.user), connect(t, tgt.user), newRef(t)
	b := begin(t, c, ref)
	_, err := b.AddArchive(t.Context(), "before", small)
	must(t, err)
	jump("+3h")
	_, err = b.AddArchive(t.Context(), "after", small)
	must(t, err)
	must(t, b.Commit(t.Context()))
	must(t, c.SetNotes(t.Context(), ref, "with a new ticket"))
	s := open(t, c, ref)
	_, err = old.Status(t.Context())
	must(t, err)
	jump("+6h")
	extract(t, s, "after")
	open(t, c, ref)
}
