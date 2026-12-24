package dedup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"filippo.io/age"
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

// Whoever can write to the Destination chooses the scrypt work factor of its
// recovery copy, and each step doubles the memory and time it takes to open.
func TestEscrowWorkFactorIsCapped(t *testing.T) {
	r, _, cleanup := newTestRepo(t)
	defer cleanup()
	recipient, err := age.NewScryptRecipient("pw")
	if err != nil {
		t.Fatal(err)
	}
	recipient.SetWorkFactor(10)
	var sealed bytes.Buffer
	w, err := age.Encrypt(&sealed, recipient)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	// Only the number in the header changes: it is refused before any work.
	costly := strings.Replace(sealed.String(), " 10\n", " 20\n", 1)
	if costly == sealed.String() {
		t.Fatal("no work factor in the header")
	}
	if err := r.adapter.Write(escrowPath, strings.NewReader(costly)); err != nil {
		t.Fatal(err)
	}
	_, err = CheckUnlock(t.Context(), r.adapter, bytes.Repeat([]byte{0x7a}, SecretSize), "pw")
	if !errors.Is(err, ErrServerKeyMismatch) || !strings.Contains(err.Error(), "work factor too large") {
		t.Errorf("err = %v, want the work factor refused", err)
	}
}

// cancelAfterEscrow ends the request once the recovery copy was read.
type cancelAfterEscrow struct {
	*FakeAdapter
	cancel context.CancelFunc
}

func (c cancelAfterEscrow) Read(p string) (io.ReadCloser, error) {
	rc, err := c.FakeAdapter.Read(p)
	if p == escrowPath {
		body, readErr := io.ReadAll(rc)
		_ = rc.Close()
		c.cancel()
		return io.NopCloser(bytes.NewReader(body)), errors.Join(err, readErr)
	}
	return rc, err
}

// brokenEscrow fails while the recovery copy is being read.
type brokenEscrow struct{ *FakeAdapter }

func (b brokenEscrow) Read(p string) (io.ReadCloser, error) {
	if p == escrowPath {
		return io.NopCloser(iotest.ErrReader(errInjected)), nil
	}
	return b.FakeAdapter.Read(p)
}

func TestCheckUnlockStopsEarly(t *testing.T) {
	r, _, cleanup := newTestRepo(t)
	defer cleanup()
	if _, err := r.EnsurePassphraseEscrow("pw"); err != nil {
		t.Fatal(err)
	}
	fake := r.adapter.(*FakeAdapter)
	otherKey := bytes.Repeat([]byte{0x7a}, SecretSize)

	ended, end := context.WithCancel(t.Context())
	end()
	if _, err := CheckUnlock(ended, fake, otherKey, "pw"); !errors.Is(err, context.Canceled) {
		t.Errorf("ended request: %v", err)
	}
	// A client that gave up costs no key derivation.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if _, err := CheckUnlock(ctx, cancelAfterEscrow{fake, cancel}, otherKey, "pw"); !errors.Is(err, context.Canceled) {
		t.Errorf("request ended during the check: %v", err)
	}
	// Storage that fails says nothing about the keys.
	_, err := CheckUnlock(t.Context(), brokenEscrow{fake}, otherKey, "pw")
	if !errors.Is(err, errInjected) || !errors.Is(err, ErrEscrowUnreadable) || errors.Is(err, ErrServerKeyMismatch) {
		t.Errorf("unreadable recovery copy: %v", err)
	}
	if hint := UnlockHint(err); !strings.Contains(hint, "could not read the recovery copy") {
		t.Errorf("hint = %q, want the storage named", hint)
	}
}

// Only opening rebuilds the index, so only opening can fail on it.
func TestFallbackReportsFailedIndexRebuild(t *testing.T) {
	r, serverKey, cleanup := newTestRepo(t)
	defer cleanup()
	if _, err := r.EnsurePassphraseEscrow("pw"); err != nil {
		t.Fatal(err)
	}
	a := &autoRebuildListErrAdapter{FakeAdapter: r.adapter.(*FakeAdapter), listErr: errInjected}
	for _, tc := range []struct {
		name string
		key  []byte
	}{
		{"server key", serverKey},
		{"passphrase", bytes.Repeat([]byte{0x7a}, SecretSize)},
	} {
		if _, err := CheckUnlock(t.Context(), a, tc.key, "pw"); err != nil {
			t.Errorf("%s: CheckUnlock = %v", tc.name, err)
		}
		_, err := OpenRepoWithFallbackContext(t.Context(), r.db, a, r.storageID, tc.key, "pw")
		if !errors.Is(err, errInjected) || errors.Is(err, ErrServerKeyMismatch) {
			t.Errorf("%s: open = %v", tc.name, err)
		}
	}
}
