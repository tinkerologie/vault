package pbs_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
)

// shortTickets makes tickets end after life, in the client and on the server.
// Tests that use it cannot run in parallel.
func shortTickets(t *testing.T, srv *pbstest.Server, life time.Duration) {
	t.Helper()
	old := pbs.TicketLifetime
	pbs.TicketLifetime = life
	t.Cleanup(func() { pbs.TicketLifetime = old })
	srv.SetTicketLife(life)
}

func wantLogins(t *testing.T, srv *pbstest.Server, password, renewed int) {
	t.Helper()
	if p, r := srv.Logins(); p != password || r != renewed {
		t.Errorf("%d logins with the password and %d renewals, want %d and %d", p, r, password, renewed)
	}
}

// A run that lasts longer than its ticket keeps its session, and later requests
// and sessions use a new ticket (#1130).
func TestRunOutlivesItsTicket(t *testing.T) {
	const life = 600 * time.Millisecond
	srv, tgt := newFake(t)
	shortTickets(t, srv, life)
	c, ref, ctx := connect(t, tgt.user), newRef(t), t.Context()
	b := begin(t, c, ref)
	_, err := b.AddArchive(ctx, "before", small)
	must(t, err)
	time.Sleep(life * 6 / 10)
	_, err = c.Status(ctx) // in the middle of the session
	must(t, err)
	wantLogins(t, srv, 1, 1)
	time.Sleep(life * 12 / 10) // both tickets have ended
	_, err = b.AddArchive(ctx, "after", small)
	must(t, err)
	must(t, b.Commit(ctx))
	must(t, c.SetNotes(ctx, ref, "done"))
	wantLogins(t, srv, 2, 1)

	s := open(t, c, ref)
	time.Sleep(life * 12 / 10)
	extract(t, s, "after")
	open(t, c, ref)
	wantLogins(t, srv, 3, 1)
}

// Requests that run at the same time share one login.
func TestRequestsShareATicket(t *testing.T) {
	srv, tgt := newFake(t)
	c := connect(t, tgt.user)
	together := func() {
		t.Helper()
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				if _, err := c.Status(t.Context()); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
	}
	together()
	wantLogins(t, srv, 1, 0)
	// The server ends every ticket early, as after a change of its key.
	srv.DropTickets()
	together()
	wantLogins(t, srv, 2, 0)
	srv.DropTickets()
	b, err := c.StartBackup(t.Context(), newRef(t))
	must(t, err)
	b.Close()
	wantLogins(t, srv, 3, 0)
}

// The password gets a new ticket when the old one is not renewed. While the old
// one is valid, a login that fails does no harm.
func TestTicketRenewalFails(t *testing.T) {
	const life = 2 * time.Second
	srv, tgt := newFake(t)
	shortTickets(t, srv, life)
	c := connect(t, tgt.user)
	_, err := c.Status(t.Context())
	must(t, err)
	var refuse, asked int
	var mu sync.Mutex
	srv.SetHook(func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/access/ticket") {
			return false
		}
		mu.Lock()
		defer mu.Unlock()
		asked++
		if asked > refuse {
			return false
		}
		w.WriteHeader(http.StatusUnauthorized)
		return true
	})
	refuse = 2
	time.Sleep(life * 6 / 10)
	_, err = c.Status(t.Context())
	must(t, err)
	mu.Lock()
	if asked != 2 {
		t.Errorf("%d requests for a ticket, want the renewal and the password", asked)
	}
	refuse, asked = 1, 0
	mu.Unlock()
	_, err = c.Status(t.Context())
	must(t, err)
	wantLogins(t, srv, 2, 0)
}

func TestTwoFactorUser(t *testing.T) {
	srv, tgt := newFake(t)
	srv.AddUser("two@pbs", "pw", pbstest.PowerUser, true)
	c := connect(t, withPassword(tgt.cfg, "two@pbs", "pw"))
	_, err := c.Status(t.Context())
	wantErr(t, err, pbs.ErrTwoFactor)
	_, err = c.StartBackup(t.Context(), newRef(t))
	wantErr(t, err, pbs.ErrTwoFactor)
}

func TestNoTicketInTheAnswer(t *testing.T) {
	srv, tgt := newFake(t)
	srv.SetHook(func(w http.ResponseWriter, _ *http.Request) bool {
		_, _ = w.Write([]byte(`{"data":{}}`))
		return true
	})
	_, err := connect(t, tgt.user).Status(t.Context())
	wantErr(t, err, pbs.ErrLogin)
}

// A request that waits for the login of another one can be cancelled.
func TestCancelDuringALogin(t *testing.T) {
	srv, tgt := newFake(t)
	release, waiting := make(chan struct{}), make(chan struct{}, 1)
	srv.SetHook(func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/access/ticket") {
			waiting <- struct{}{}
			<-release
		}
		return false
	})
	c := connect(t, tgt.user)
	first := make(chan error, 1)
	go func() {
		_, err := c.Status(t.Context())
		first <- err
	}()
	<-waiting
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	_, err := c.Status(ctx)
	wantErr(t, err, context.DeadlineExceeded)
	close(release)
	must(t, <-first)
}

func TestLoginConfig(t *testing.T) {
	good := pbs.Config{Host: "pbs.example", Datastore: "store", Username: "vault@pbs", Password: "p"}
	key := strings.ReplaceAll("-----BEGIN X-----\nAAAA\n-----END X-----\n", "X", "PRIVATE"+" KEY")
	for name, tc := range map[string]struct {
		change func(*pbs.Config)
		want   string
	}{
		"good":                 {func(*pbs.Config) {}, ""},
		"name with an @":       {func(c *pbs.Config) { c.Username = "me@example.com@ldap" }, ""},
		"CA":                   {func(c *pbs.Config) { c.CACert = "a comment\r\n" + strings.ReplaceAll(otherCA(t), "\n", "\r\n") }, ""},
		"no realm":             {func(c *pbs.Config) { c.Username = "root" }, "user@pbs"},
		"token as user":        {func(c *pbs.Config) { c.Username = "vault@pbs!token" }, "user@pbs"},
		"no password":          {func(c *pbs.Config) { c.Password = "" }, "password is required"},
		"both logins":          {func(c *pbs.Config) { c.TokenID = "vault@pbs!t" }, "not both"},
		"no PEM":               {func(c *pbs.Config) { c.CACert = "hello" }, "PEM"},
		"private key":          {func(c *pbs.Config) { c.CACert = otherCA(t) + key }, "private key"},
		"damaged":              {func(c *pbs.Config) { c.CACert = strings.ReplaceAll(key, "PRIVATE KEY", "CERTIFICATE") }, "not valid"},
		"huge":                 {func(c *pbs.Config) { c.CACert = strings.Repeat("x", 300<<10) }, "too large"},
		"skip and CA":          {func(c *pbs.Config) { c.SkipVerify, c.CACert = true, otherCA(t) }, "only one"},
		"skip and fingerprint": {func(c *pbs.Config) { c.SkipVerify, c.Fingerprint = true, strings.Repeat("ab", 32) }, "only one"},
		"CA and fingerprint":   {func(c *pbs.Config) { c.CACert, c.Fingerprint = otherCA(t), strings.Repeat("ab", 32) }, "only one"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := good
			tc.change(&cfg)
			_, err := pbs.New(cfg)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
		})
	}
}
