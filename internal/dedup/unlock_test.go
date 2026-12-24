package dedup

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

// callCounter counts every storage call by operation and path.
type callCounter struct {
	*FakeAdapter
	calls map[string]int
}

func (c callCounter) Read(p string) (io.ReadCloser, error) {
	c.calls["read "+p]++
	return c.FakeAdapter.Read(p)
}

func (c callCounter) Write(p string, r io.Reader) error {
	c.calls["write "+p]++
	return c.FakeAdapter.Write(p, r)
}

// Pre-flight runs often and on slow storage, so a check reads the header once
// and the recovery copy at most once, however many passphrases it tries.
func TestCheckUnlockReadsLittle(t *testing.T) {
	r, serverKey, cleanup := newTestRepo(t)
	defer cleanup()
	if _, err := r.EnsurePassphraseEscrow("pw"); err != nil {
		t.Fatal(err)
	}
	otherKey := bytes.Repeat([]byte{0x7a}, SecretSize)
	for _, tc := range []struct {
		name         string
		key          []byte
		passphrases  []string
		byPassphrase bool
		want         error
		escrowReads  int
	}{
		{"server key", serverKey, []string{"wrong", "pw"}, false, nil, 0},
		{"second passphrase", otherKey, []string{"wrong", "pw"}, true, nil, 1},
		{"wrong passphrases", otherKey, []string{"wrong", "wrong", "bad"}, false, ErrPassphraseMismatch, 1},
		{"no passphrase", otherKey, []string{"", ""}, false, ErrPassphraseRequired, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := callCounter{FakeAdapter: r.adapter.(*FakeAdapter), calls: map[string]int{}}
			byPassphrase, err := CheckUnlock(t.Context(), a, tc.key, tc.passphrases...)
			if !errors.Is(err, tc.want) || byPassphrase != tc.byPassphrase {
				t.Errorf("CheckUnlock = %v, %v; want %v, %v", byPassphrase, err, tc.byPassphrase, tc.want)
			}
			total := 0
			for _, n := range a.calls {
				total += n
			}
			if a.calls["read "+repoConfigPath] != 1 || a.calls["read "+escrowPath] != tc.escrowReads || total != 1+tc.escrowReads {
				t.Errorf("storage calls = %v", a.calls)
			}
		})
	}
}

func TestOversizedEscrowIsRefused(t *testing.T) {
	r, _, cleanup := newTestRepo(t)
	defer cleanup()
	if err := r.adapter.Write(escrowPath, strings.NewReader(strings.Repeat("x", maxEscrowBytes+1))); err != nil {
		t.Fatal(err)
	}
	_, err := CheckUnlock(t.Context(), r.adapter, bytes.Repeat([]byte{0x7a}, SecretSize), "pw")
	if !errors.Is(err, ErrServerKeyMismatch) || !strings.Contains(err.Error(), "too large") {
		t.Errorf("err = %v, want a size error", err)
	}
}
