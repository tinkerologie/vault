package pbs_test

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/tinkerologie/vault/internal/pbs"
)

const livePassphrase = "a throwaway passphrase"

// officialKey lets the official client make a keyfile. The client reads a new
// passphrase from a terminal only.
func officialKey(t *testing.T, kdf string) (file, content string) {
	t.Helper()
	for _, tool := range []string{"proxmox-backup-client", "script"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " is not installed")
		}
	}
	file = filepath.Join(t.TempDir(), "key.json")
	cmd := exec.CommandContext(t.Context(), "script", "-qec", "proxmox-backup-client key create "+file+" --kdf "+kdf, "/dev/null")
	if kdf != "none" {
		cmd.Stdin = strings.NewReader(livePassphrase + "\n" + livePassphrase + "\n")
	}
	if _, err := cmd.Output(); err != nil {
		t.Fatalf("key create: %v", err)
	}
	raw, err := os.ReadFile(file)
	must(t, err)
	return file, string(raw)
}

// The official client and Vault read each other's encrypted snapshots, with each
// type of keyfile, and share the unchanged data.
func TestLiveOfficialKeyfiles(t *testing.T) {
	tgt := liveTarget(t)
	for _, kdf := range []string{"none", "scrypt", "pbkdf2"} {
		t.Run(kdf, func(t *testing.T) {
			file, content := officialKey(t, kdf)
			cfg := tgt.cfg
			cfg.Keyfile = content
			if kdf != "none" {
				cfg.KeyPassphrase = livePassphrase
				t.Setenv("PBS_ENCRYPTION_PASSWORD", livePassphrase)
			}
			c, dir := connect(t, cfg), makeTree(t, 51)

			ref := newRef(t)
			b := begin(t, c, ref)
			_, err := b.AddArchive(t.Context(), "tree", pbs.Dir(dir))
			must(t, err)
			must(t, b.AddBlob(t.Context(), "vault.json", []byte("{}")))
			must(t, b.Commit(t.Context()))
			out := filepath.Join(t.TempDir(), "official")
			official(t, cfg, "restore", ref.String(), "tree.pxar", out, "--keyfile", file)
			sameTree(t, out, dir)
			out = filepath.Join(t.TempDir(), "vault.json")
			official(t, cfg, "restore", ref.String(), "vault.json", out, "--keyfile", file)
			if raw, err := os.ReadFile(out); err != nil || string(raw) != "{}" {
				t.Errorf("blob %q, %v", raw, err)
			}

			for _, mode := range []string{"legacy", "data"} {
				ref := newRef(t)
				ref.ID = strings.ToLower(ref.ID) + mode
				t.Cleanup(func() { official(t, tgt.cfg, "snapshot", "forget", ref.String()) })
				official(t, cfg, "backup", "tree.pxar:"+dir, "--backup-id", ref.ID, "--backup-time", strconv.FormatInt(ref.Time, 10),
					"--change-detection-mode", mode, "--keyfile", file)
				s := open(t, c, ref)
				if s.KeyFingerprint() == "" {
					t.Error("the snapshot is not encrypted")
				}
				sameTree(t, extract(t, s, "tree"), dir)
			}
		})
	}
}

// Nothing in the datastore shows a file name or a content. An unencrypted
// snapshot proves that the search finds them. This one runs on the server.
func TestLiveEncryptedDataIsNotReadable(t *testing.T) {
	tgt := liveTarget(t)
	raw, err := exec.CommandContext(t.Context(), "proxmox-backup-manager", "datastore", "show", tgt.cfg.Datastore, "--output-format", "json").Output()
	if err != nil {
		t.Skip("the datastore is not on this machine")
	}
	var store struct{ Path string }
	must(t, json.Unmarshal(raw, &store))
	decoder, err := zstd.NewReader(nil)
	must(t, err)
	defer decoder.Close()

	found := func(words ...string) map[string]int {
		hits := map[string]int{}
		for _, part := range []string{".chunks", "host"} {
			must(t, filepath.WalkDir(filepath.Join(store.Path, part), func(path string, e fs.DirEntry, err error) error {
				if err != nil || !e.Type().IsRegular() {
					return err
				}
				raw, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				all := append([]byte(path), raw...)
				if bytes.HasPrefix(raw, []byte{49, 185, 88, 66, 111, 182, 163, 127}) { // zstd, not encrypted
					plain, err := decoder.DecodeAll(raw[12:], nil)
					if err != nil {
						return err
					}
					all = append(all, plain...)
				}
				for _, w := range words {
					if bytes.Contains(all, []byte(w)) {
						hits[w]++
					}
				}
				return nil
			}))
		}
		return hits
	}

	unique := rand.Text() // the chunks of an earlier run stay until garbage collection
	name, content, blob := "name-"+unique, "content-"+unique, "blob-"+unique
	dir := t.TempDir()
	write(t, filepath.Join(dir, name), bytes.Repeat([]byte(content), 50), 0o600)
	store1 := func(cfg pbs.Config) {
		b := begin(t, connect(t, cfg), newRef(t))
		_, err := b.AddArchive(t.Context(), "data", pbs.Dir(dir))
		must(t, err)
		must(t, b.AddBlob(t.Context(), "list", []byte(blob)))
		must(t, b.Commit(t.Context()))
	}
	keyed, _ := withKey(t, tgt.cfg, "none")
	store1(keyed)
	if hits := found(name, content, blob); len(hits) != 0 {
		t.Errorf("readable in the datastore: %v", hits)
	}
	store1(tgt.cfg)
	hits := found(name, content, blob)
	if len(hits) != 3 {
		t.Errorf("the search finds only %v in an unencrypted snapshot", hits)
	}
	t.Logf("encrypted: nothing; unencrypted: %v", hits)
}
