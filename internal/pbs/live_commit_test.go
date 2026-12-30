package pbs_test

import (
	"context"
	"errors"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/pbs"
)

// cutter is a TCP proxy in front of a server that can cut its connections.
type cutter struct {
	net.Listener
	armed  atomic.Int64  // cut after this many parts from the client; 0 is never
	drop   bool          // lose that part too, not only the answer to it
	linger time.Duration // how long the server still sees the connection
}

func newCutter(t *testing.T, cfg *pbs.Config, drop bool, linger time.Duration) *cutter {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	c := &cutter{Listener: l, drop: drop, linger: linger}
	server := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			client, err := l.Accept()
			if err != nil {
				return
			}
			go c.join(client, server)
		}
	}()
	addr := l.Addr().(*net.TCPAddr)
	cfg.Host, cfg.Port = addr.IP.String(), addr.Port
	return c
}

func (c *cutter) join(client net.Conn, addr string) {
	defer func() { _ = client.Close() }()
	server, err := net.Dial("tcp", addr)
	if err != nil {
		return
	}
	var once sync.Once
	cut := func(wait time.Duration) {
		once.Do(func() {
			_ = client.Close()
			time.AfterFunc(wait, func() { _ = server.Close() })
		})
	}
	var silent atomic.Bool
	go func() {
		defer cut(0)
		buf := make([]byte, 64<<10)
		for {
			n, err := server.Read(buf)
			if n > 0 && !silent.Load() {
				if _, err := client.Write(buf[:n]); err != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	buf := make([]byte, 64<<10)
	for {
		n, err := client.Read(buf)
		if n > 0 {
			last := c.armed.Load() > 0 && c.armed.Add(-1) == 0
			if last {
				silent.Store(true) // the answer to this part is lost
			}
			if !last || !c.drop {
				if _, err := server.Write(buf[:n]); err != nil {
					cut(0)
					return
				}
			}
			if last {
				time.Sleep(20 * time.Millisecond)
				cut(c.linger)
				return
			}
		}
		if err != nil {
			cut(0)
			return
		}
	}
}

// commitLimiter does not limit. In a commit, it arms the cutter for the manifest
// itself, or for what comes after the answer to it: the finish.
type commitLimiter struct {
	proxy  *cutter
	finish bool
	on     atomic.Bool
}

func (l *commitLimiter) Rate() float64 { return 0 }

func (l *commitLimiter) WaitN(_ context.Context, _ int, upload bool) error {
	if upload != l.finish && l.on.Swap(false) {
		l.proxy.armed.Store(1)
	}
	return nil
}

// A connection that drops in a commit: Committed says what PBS has. A commit has
// two requests, the manifest and the finish.
func TestLiveLostCommit(t *testing.T) {
	tgt := liveTarget(t)
	direct := connect(t, tgt.cfg)
	for _, tc := range []struct {
		name   string
		finish bool
		drop   bool // the request is lost too, not only its answer
		linger time.Duration
		want   bool
	}{
		{"manifest", false, false, 0, false},
		{"finish-request", true, true, 0, false},
		{"finish-request-slow", true, true, 3 * time.Second, false},
		{"finish-answer", true, false, 0, true},
		{"finish-answer-slow", true, false, 3 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, ref := tgt.cfg, newRef(t)
			t.Cleanup(func() { _ = direct.Forget(context.Background(), ref) })
			proxy := newCutter(t, &cfg, tc.drop, tc.linger)
			limiter := &commitLimiter{proxy: proxy, finish: tc.finish}
			cfg.Limiter = limiter
			b := begin(t, connect(t, cfg), ref)
			_, err := b.AddArchive(t.Context(), "a", small)
			must(t, err)
			limiter.on.Store(true)
			err = b.Commit(t.Context())
			if unclear := errors.Is(err, pbs.ErrCommitUnclear); err == nil || unclear != tc.finish {
				t.Errorf("commit: %v", err)
			}
			s, openErr := direct.OpenSnapshot(t.Context(), ref)
			if openErr == nil {
				s.Close()
			}
			list, err := direct.ListSnapshots(t.Context(), ref.Group)
			must(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			start := time.Now()
			got, err := direct.Committed(ctx, ref)
			must(t, err)
			t.Logf("committed %v after %v. Before: opened: %v; listed %d, with a manifest: %v", got,
				time.Since(start).Round(time.Millisecond), openErr, len(list), len(list) == 1 && list[0].Finished())
			list, err = direct.ListSnapshots(t.Context(), ref.Group)
			must(t, err)
			if exists := len(list) == 1 && list[0].Finished(); got != tc.want || got != exists {
				t.Errorf("committed %v, want %v; PBS lists %+v", got, tc.want, list)
			}
		})
	}
}
