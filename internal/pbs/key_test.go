package pbs_test

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
)

var keyKinds = map[string]string{"none": "", "scrypt": "correct horse", "pbkdf2": "battery ü staple"}

func withKey(t *testing.T, cfg pbs.Config, kdf string) (pbs.Config, string) {
	t.Helper()
	file, fingerprint := pbstest.Keyfile(t, kdf, keyKinds[kdf])
	cfg.Keyfile, cfg.KeyPassphrase = file, keyKinds[kdf]
	return cfg, fingerprint
}

// testEncryption covers everything that a key changes, for each type of keyfile.
func testEncryption(t *testing.T, tgt *target) {
	for kdf := range keyKinds {
		t.Run(kdf, func(t *testing.T) {
			cfg, fingerprint := withKey(t, tgt.cfg, kdf)
			testRoundTrip(t, &target{cfg: cfg})
			testUnchangedData(t, &target{cfg: cfg})
			testFailedArchive(t, &target{cfg: cfg})

			c, ref := connect(t, cfg), newRef(t)
			commitSmall(t, c, ref)
			if got := open(t, c, ref).KeyFingerprint(); got != fingerprint {
				t.Errorf("fingerprint %q, want %q", got, fingerprint)
			}
			files, err := c.Files(t.Context(), ref)
			must(t, err)
			for _, f := range files {
				if f.CryptMode != "encrypt" && f.Name != "index.json.blob" {
					t.Errorf("%s has the mode %q", f.Name, f.CryptMode)
				}
			}

			_, err = connect(t, tgt.cfg).OpenSnapshot(t.Context(), ref)
			wantErr(t, err, pbs.ErrEncrypted)
			var needs *pbs.KeyError
			if !errors.As(err, &needs) || needs.Needed != fingerprint {
				t.Errorf("without a keyfile: %v", err)
			}
			other, otherPrint := withKey(t, tgt.cfg, "none")
			_, err = connect(t, other).OpenSnapshot(t.Context(), ref)
			wantErr(t, err, pbs.ErrWrongKey)
			if !errors.As(err, &needs) || needs.Needed != fingerprint || needs.Have != otherPrint {
				t.Errorf("with another keyfile: %v", err)
			}
		})
	}

	// A keyfile does not stop Vault from reading what is not encrypted.
	plain := newRef(t)
	commitSmall(t, connect(t, tgt.cfg), plain)
	cfg, _ := withKey(t, tgt.cfg, "none")
	s := open(t, connect(t, cfg), plain)
	extract(t, s, "data")
	if got := s.KeyFingerprint(); got != "" {
		t.Errorf("an unencrypted snapshot has the key %s", got)
	}
}

func TestEncryptedDataIsNotReadable(t *testing.T) {
	srv, tgt := newFake(t)
	cfg, _ := withKey(t, tgt.cfg, "none")
	dir := t.TempDir()
	write(t, filepath.Join(dir, "SecretName.txt"), bytes.Repeat([]byte("SecretContent"), 100), 0o600)
	store := func(cfg pbs.Config) {
		b := begin(t, connect(t, cfg), newRef(t))
		_, err := b.AddArchive(t.Context(), "data", pbs.Dir(dir))
		must(t, err)
		must(t, b.AddBlob(t.Context(), "list", []byte("SecretBlob")))
		must(t, b.Commit(t.Context()))
	}
	store(cfg)
	for _, secret := range []string{"SecretName", "SecretContent", "SecretBlob"} {
		if bytes.Contains(srv.Stored(), []byte(secret)) {
			t.Errorf("the server can read %s", secret)
		}
	}
	// The search works: without a key it finds all three.
	store(tgt.cfg)
	for _, secret := range []string{"SecretName", "SecretContent", "SecretBlob"} {
		if !bytes.Contains(srv.Stored(), []byte(secret)) {
			t.Errorf("the search does not find %s in unencrypted data", secret)
		}
	}
}

// Every encrypted part has its own IV, also when the same data is sent twice.
func TestEveryIVIsNew(t *testing.T) {
	srv, tgt := newFake(t)
	cfg, _ := withKey(t, tgt.cfg, "none")
	seen := make(chan string, 1000)
	srv.SetHook(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/dynamic_chunk" || r.URL.Path == "/blob" && r.URL.Query().Get("file-name") != "index.json.blob" {
			raw := new(bytes.Buffer)
			_, _ = raw.ReadFrom(r.Body)
			seen <- string(raw.Bytes()[12:28])
			r.Body = http.NoBody
			return true // PBS says yes, but the chunk is not stored
		}
		return false
	})
	for range 3 {
		b := begin(t, connect(t, cfg), newRef(t))
		for range 3 {
			_ = b.AddBlob(t.Context(), fmt.Sprintf("b%d", len(seen)), []byte("the same data"))
		}
		_, _ = b.AddArchive(t.Context(), "data", small)
		b.Close()
	}
	close(seen)
	ivs := map[string]bool{}
	n := 0
	for iv := range seen {
		ivs[iv], n = true, n+1
	}
	if n < 12 || len(ivs) != n {
		t.Errorf("%d parts with %d different IVs", n, len(ivs))
	}
}

// repack returns data as an unencrypted blob, and replaces old in it.
func repack(t *testing.T, raw []byte, change func(map[string]any)) []byte {
	t.Helper()
	var m map[string]any
	must(t, json.Unmarshal(decode(t, raw), &m))
	change(m)
	out, err := json.Marshal(m)
	must(t, err)
	return blob(out)
}

// A server that changes an encrypted snapshot, or puts another one in its
// place, is found out before a byte of it is restored.
func TestTamperedSnapshot(t *testing.T) {
	flip := func(raw []byte, at int) []byte {
		out := bytes.Clone(raw)
		out[at] ^= 1
		binary.LittleEndian.PutUint32(out[8:], crc32.ChecksumIEEE(out[44:]))
		return out
	}
	files := func(m map[string]any) []any { return m["files"].([]any) }
	for name, tc := range map[string]struct {
		file   string // of /download, or "chunk"
		change func(t *testing.T, raw []byte) []byte
	}{
		"IV":                {"chunk", func(_ *testing.T, raw []byte) []byte { return flip(raw, 12) }},
		"tag":               {"chunk", func(_ *testing.T, raw []byte) []byte { return flip(raw, 28) }},
		"ciphertext":        {"chunk", func(_ *testing.T, raw []byte) []byte { return flip(raw, 44) }},
		"cut off":           {"chunk", func(_ *testing.T, raw []byte) []byte { return raw[:20] }},
		"unencrypted chunk": {"chunk", func(*testing.T, []byte) []byte { return blob([]byte("chosen by the server")) }},
		"blob":              {"b.blob", func(_ *testing.T, raw []byte) []byte { return flip(raw, 44) }},
		"unencrypted blob":  {"b.blob", func(*testing.T, []byte) []byte { return blob([]byte("chosen by the server")) }},
		"size in the manifest": {"index.json.blob", func(t *testing.T, raw []byte) []byte {
			return repack(t, raw, func(m map[string]any) { files(m)[0].(map[string]any)["size"] = 5 })
		}},
		"file left out": {"index.json.blob", func(t *testing.T, raw []byte) []byte {
			return repack(t, raw, func(m map[string]any) { m["files"] = files(m)[1:] })
		}},
		"signature removed": {"index.json.blob", func(t *testing.T, raw []byte) []byte {
			return repack(t, raw, func(m map[string]any) { delete(m, "signature") })
		}},
		"signature of nothing": {"index.json.blob", func(t *testing.T, raw []byte) []byte {
			return repack(t, raw, func(m map[string]any) { m["signature"] = strings.Repeat("0", 64) })
		}},
		"mode of a file": {"index.json.blob", func(t *testing.T, raw []byte) []byte {
			return repack(t, raw, func(m map[string]any) { files(m)[0].(map[string]any)["crypt-mode"] = "none" })
		}},
		"mode of all files": {"index.json.blob", func(t *testing.T, raw []byte) []byte {
			return repack(t, raw, func(m map[string]any) {
				for _, f := range files(m) {
					f.(map[string]any)["crypt-mode"] = "none"
				}
			})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv, tgt := newFake(t)
			cfg, _ := withKey(t, tgt.cfg, "none")
			c, ref := connect(t, cfg), newRef(t)
			b := begin(t, c, ref)
			must(t, b.AddBlob(t.Context(), "b", []byte("blob")))
			_, err := b.AddArchive(t.Context(), "data", small)
			must(t, err)
			must(t, b.Commit(t.Context()))
			srv.Rewrite(func(file string, raw []byte) []byte {
				if file == tc.file {
					return tc.change(t, raw)
				}
				return raw
			})
			out := filepath.Join(t.TempDir(), "x")
			err = func() error {
				s, err := c.OpenSnapshot(t.Context(), ref)
				if err != nil {
					return err
				}
				defer s.Close()
				if tc.file == "b.blob" {
					_, err = s.ReadBlob(t.Context(), "b", 1<<20)
					return err
				}
				a, err := s.OpenArchive(t.Context(), "data")
				if err != nil {
					return err
				}
				_, err = a.Extract(t.Context(), out)
				return err
			}()
			if err == nil {
				t.Fatal("the change was not noticed")
			}
			if tc.file != "b.blob" {
				wantErr(t, err, pbs.ErrTampered)
			}
			if left, _ := filepath.Glob(filepath.Join(out, "*")); len(left) > 0 {
				t.Errorf("restored %q", left)
			}
		})
	}
}

// An older snapshot of the same key has a valid signature, but it is not the one
// that was asked for.
func TestSwappedSnapshot(t *testing.T) {
	srv, tgt := newFake(t)
	cfg, _ := withKey(t, tgt.cfg, "none")
	c := connect(t, cfg)
	first, second := newRef(t), newRef(t)
	commitSmall(t, c, first)
	commitSmall(t, c, second)
	srv.Copy(first.ID, first.Time, second.Time)
	_, err := c.OpenSnapshot(t.Context(), second)
	wantErr(t, err, pbs.ErrTampered)
	if err == nil || !strings.Contains(err.Error(), first.String()) {
		t.Errorf("the error does not name the snapshot: %v", err)
	}
	open(t, c, first)

	// An unencrypted one opens, and says that it is not encrypted.
	third := newRef(t)
	commitSmall(t, connect(t, tgt.cfg), third)
	srv.Copy(first.ID, third.Time, second.Time)
	if got := open(t, c, second).KeyFingerprint(); got != "" {
		t.Errorf("a snapshot without encryption has the key %s", got)
	}
}

func TestKeyfileChecks(t *testing.T) {
	good := map[string]string{}
	for kdf, passphrase := range keyKinds {
		good[kdf], _ = pbstest.Keyfile(t, kdf, passphrase)
	}
	// edit changes one value of a keyfile. A path is separated by dots.
	edit := func(kdf, path string, value any) string {
		var m map[string]any
		must(t, json.Unmarshal([]byte(good[kdf]), &m))
		at := m
		parts := strings.Split(path, ".")
		for _, p := range parts[:len(parts)-1] {
			at = at[p].(map[string]any)
		}
		at[parts[len(parts)-1]] = value
		raw, err := json.Marshal(m)
		must(t, err)
		return string(raw)
	}
	b64 := func(n int) string { return base64.StdEncoding.EncodeToString(make([]byte, n)) }
	_, otherPrint := pbstest.Keyfile(t, "none", "")

	for name, tc := range map[string]struct {
		file, passphrase string
		want             error
	}{
		"no JSON":                {"-----BEGIN KEY-----", "", pbs.ErrKeyfile},
		"JSON of something else": {"{}", "", pbs.ErrKeyfile},
		"null":                   {"null", "", pbs.ErrKeyfile},
		"too large":              {edit("none", "hint", strings.Repeat("x", 20_000)), "", pbs.ErrKeyfile},
		"short key":              {edit("none", "data", b64(31)), "", pbs.ErrKeyfile},
		"short sealed key":       {edit("scrypt", "data", b64(32)), "x", pbs.ErrKeyfile},
		"unknown derivation":     {edit("none", "kdf", map[string]any{"Argon2": 1}), "x", pbs.ErrKeyfile},
		"two derivations":        {edit("scrypt", "kdf.PBKDF2", map[string]any{"iter": 1000, "salt": b64(32)}), "x", pbs.ErrKeyfile},
		"scrypt memory":          {edit("scrypt", "kdf.Scrypt.n", 1<<30), "x", pbs.ErrKeyfile},
		"scrypt block size":      {edit("scrypt", "kdf.Scrypt.r", 1<<30), "x", pbs.ErrKeyfile},
		"scrypt overflow":        {edit("scrypt", "kdf.Scrypt.r", 1<<62), "x", pbs.ErrKeyfile},
		"scrypt time":            {edit("scrypt", "kdf.Scrypt.p", 1<<20), "x", pbs.ErrKeyfile},
		"scrypt n is odd":        {edit("scrypt", "kdf.Scrypt.n", 1000), "x", pbs.ErrKeyfile},
		"scrypt n is negative":   {edit("scrypt", "kdf.Scrypt.n", -1024), "x", pbs.ErrKeyfile},
		"scrypt r is zero":       {edit("scrypt", "kdf.Scrypt.r", 0), "x", pbs.ErrKeyfile},
		"scrypt p is zero":       {edit("scrypt", "kdf.Scrypt.p", 0), "x", pbs.ErrKeyfile},
		"pbkdf2 time":            {edit("pbkdf2", "kdf.PBKDF2.iter", 1<<40), "x", pbs.ErrKeyfile},
		"pbkdf2 without rounds":  {edit("pbkdf2", "kdf.PBKDF2.iter", 0), "x", pbs.ErrKeyfile},
		"no salt":                {edit("scrypt", "kdf.Scrypt.salt", ""), "x", pbs.ErrKeyfile},
		"huge salt":              {edit("scrypt", "kdf.Scrypt.salt", b64(5000)), "x", pbs.ErrKeyfile},
		"bad fingerprint":        {edit("none", "fingerprint", "ab:cd"), "", pbs.ErrKeyfile},
		"another fingerprint":    {edit("none", "fingerprint", otherPrint), "", pbs.ErrKeyfile},
		"wrong passphrase":       {good["scrypt"], "wrong-passphrase", pbs.ErrKeyPassphrase},
		"missing passphrase":     {good["pbkdf2"], "", pbs.ErrKeyPassphrase},
		"passphrase for nothing": {good["none"], "x", pbs.ErrKeyPassphrase},
		"no fingerprint":         {edit("none", "fingerprint", nil), "", nil},
		"other spelling":         {edit("none", "fingerprint", strings.ToUpper(strings.ReplaceAll(fingerprintOf(t, good["none"]), ":", ""))), "", nil},
		"usual cost of scrypt":   {edit("scrypt", "kdf.Scrypt.n", 65536), "correct horse", pbs.ErrKeyPassphrase},
		"usual cost of pbkdf2":   {edit("pbkdf2", "kdf.PBKDF2.iter", 65535), "battery ü staple", pbs.ErrKeyPassphrase},
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			c, err := pbs.New(pbs.Config{
				Host: "h", Datastore: "d", TokenID: "a@pbs!b", TokenSecret: "s", Keyfile: tc.file, KeyPassphrase: tc.passphrase,
			})
			if err == nil {
				_, err = c.KeyFingerprint()
			}
			if tc.want == nil {
				must(t, err)
				return
			}
			wantErr(t, err, tc.want)
			if len(tc.passphrase) > 1 && strings.Contains(err.Error(), tc.passphrase) {
				t.Errorf("the error holds the passphrase: %v", err)
			}
			if took := time.Since(start); took > 5*time.Second {
				t.Errorf("took %v", took)
			}
		})
	}
}

func fingerprintOf(t *testing.T, file string) string {
	var m struct{ Fingerprint string }
	must(t, json.Unmarshal([]byte(file), &m))
	return m.Fingerprint
}

func TestKeyIsNeverPrinted(t *testing.T) {
	_, tgt := newFake(t)
	file, _ := pbstest.Keyfile(t, "scrypt", "do-not-print")
	cfg := tgt.cfg
	cfg.Keyfile, cfg.KeyPassphrase = file, "do-not-print"
	c := connect(t, cfg)
	_, err := c.KeyFingerprint()
	must(t, err)
	raw, err := json.Marshal(cfg)
	must(t, err)
	var m struct{ Data string }
	must(t, json.Unmarshal([]byte(file), &m))
	all := fmt.Sprintf("%v %+v %#v %v %+v %#v %s", cfg, cfg, cfg, c, c, c, raw)
	if strings.Contains(all, "do-not-print") || strings.Contains(all, m.Data) {
		t.Errorf("printed: %s", all)
	}
}
