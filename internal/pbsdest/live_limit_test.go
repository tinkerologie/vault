package pbsdest_test

import (
	"context"
	"io"
	"io/fs"
	"math/rand/v2"
	"net"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/storage"
)

// TestLiveBandwidth measures what really passes the network in both directions,
// with the fixed limit and with the adaptive one. VAULT_PBS_TEST_MBPS changes the
// limit and VAULT_PBS_TEST_MB the amount of data.
func TestLiveBandwidth(t *testing.T) {
	srv := liveServer(t)
	mbps, size := 80, int64(100_000_000)
	if n, err := strconv.Atoi(os.Getenv("VAULT_PBS_TEST_MBPS")); err == nil {
		mbps = n
	}
	if n, err := strconv.ParseInt(os.Getenv("VAULT_PBS_TEST_MB"), 10, 64); err == nil {
		size = n * 1_000_000
	}
	wire := &meter{}
	host, port := wire.listen(t, net.JoinHostPort(srv.Host, strconv.Itoa(srv.Port)))
	for name, limit := range map[string]int{"fixed": mbps, "adaptive": 0} {
		t.Run(name, func(t *testing.T) {
			storage.SetAutoThrottleLimit(0)
			if limit == 0 {
				storage.SetAutoThrottleLimit(float64(mbps) * 1_000_000 / 8)
				t.Cleanup(func() { storage.SetAutoThrottleLimit(0) })
			}
			d := open(t, config(t, srv, map[string]any{"host": host, "port": port, "bandwidth_limit_mbps": limit}))
			ref := pbs.Ref{Group: pbs.Group{ID: "limit-" + name}, Time: time.Now().Unix()}
			// check compares the time with the limit. The first second is free.
			check := func(direction string, moved *atomic.Int64, do func()) {
				t.Helper()
				moved.Store(0)
				start := time.Now()
				do()
				took := time.Since(start)
				n := moved.Load()
				got := float64(n) * 8 / 1e6 / took.Seconds()
				most := float64(mbps) * (took.Seconds() + 1.5) / took.Seconds()
				t.Logf("%s %s: %d bytes in %.1f s, %.1f Mbps with a limit of %d", name, direction, n, took.Seconds(), got, mbps)
				if n < size || got > most || got < float64(mbps)*0.8 {
					t.Errorf("%s: %.1f Mbps, want %d (at most %.1f with the first second)", direction, got, mbps, most)
				}
			}
			b, err := d.Client.StartBackup(t.Context(), ref)
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			t.Cleanup(func() { _ = d.Client.Forget(context.Background(), ref) })
			check("up", &wire.up, func() {
				if _, err := b.AddArchive(t.Context(), "noise", noise(size)); err != nil {
					t.Fatal(err)
				}
			})
			if err := b.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			s, err := d.Client.OpenSnapshot(t.Context(), ref)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			a, err := s.OpenArchive(t.Context(), "noise")
			if err != nil {
				t.Fatal(err)
			}
			check("down", &wire.down, func() {
				err := a.Walk(t.Context(), func(_ pbs.Entry, content io.Reader) error {
					if content == nil {
						return nil
					}
					_, err := io.Copy(io.Discard, content)
					return err
				})
				if err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

// noise is a tree with one file that does not compress, new in each run.
func noise(size int64) pbs.Tree {
	return func(_ context.Context, w *pbs.TreeWriter) error {
		if err := w.Add(pbs.Entry{Path: ".", Mode: fs.ModeDir | 0o755}, nil); err != nil {
			return err
		}
		seed := [32]byte{}
		for i := range seed {
			seed[i] = byte(rand.Uint32()) // #nosec G115 G404 -- test data
		}
		return w.Add(pbs.Entry{Path: "noise", Mode: 0o644, Size: size}, rand.NewChaCha8(seed))
	}
}

// meter forwards connections and counts their bytes.
type meter struct{ up, down atomic.Int64 }

func (m *meter) listen(t *testing.T, to string) (string, int) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	pipe := func(dst, src net.Conn, n *atomic.Int64) {
		defer dst.Close()
		_, _ = io.Copy(io.MultiWriter(dst, counter{n}), src)
	}
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", to)
			if err != nil {
				_ = in.Close()
				continue
			}
			go pipe(out, in, &m.up)
			go pipe(in, out, &m.down)
		}
	}()
	addr := l.Addr().(*net.TCPAddr)
	return addr.IP.String(), addr.Port
}

type counter struct{ n *atomic.Int64 }

func (c counter) Write(p []byte) (int, error) {
	c.n.Add(int64(len(p)))
	return len(p), nil
}
