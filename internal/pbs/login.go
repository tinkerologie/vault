package pbs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// login gives the headers that log a request in.
type login interface {
	// headers returns the headers for one request. rejected is what an earlier
	// call returned and the server refused, or nil.
	headers(ctx context.Context, rejected http.Header) (http.Header, error)
}

// authorized calls do with the login. A ticket can end before its time, for
// example when the server gets a new key, so do gets a second try with a new one.
func (c *Client) authorized(ctx context.Context, do func(http.Header) error) error {
	l := c.login()
	auth, err := l.headers(ctx, nil)
	if err != nil {
		return err
	}
	err = do(auth)
	if _, isTicket := l.(*ticketLogin); !isTicket || !errors.Is(err, ErrLogin) {
		return err
	}
	if auth, err = l.headers(ctx, auth); err != nil {
		return err
	}
	return do(auth)
}

// tokenLogin is the Authorization header of an API token.
type tokenLogin string

func (t tokenLogin) headers(context.Context, http.Header) (http.Header, error) {
	return http.Header{"Authorization": {string(t)}}, nil
}

// TicketLifetime is how long PBS accepts a ticket. It is a variable for the
// tests.
var TicketLifetime = 2 * time.Hour

// ticketLogin logs a user in with a ticket. All requests of a client share the
// ticket. It is replaced at half of its life by the first request that needs it,
// so a client that nobody uses asks for nothing.
type ticketLogin struct {
	user, password string
	request        func(ctx context.Context, user, password string) (*ticket, error)

	// turn holds one value while a request reads or replaces current. It is a
	// channel, so that a cancelled request does not wait for a slow login.
	turn    chan struct{}
	current *ticket
}

// ticket is the answer to a login.
type ticket struct {
	Ticket string `json:"ticket"`
	CSRF   string `json:"CSRFPreventionToken"`

	header http.Header
	issued time.Time
}

func newTicketLogin(user, password string, request func(context.Context, string, string) (*ticket, error)) *ticketLogin {
	return &ticketLogin{user: user, password: password, request: request, turn: make(chan struct{}, 1)}
}

func (l *ticketLogin) headers(ctx context.Context, rejected http.Header) (http.Header, error) {
	select {
	case l.turn <- struct{}{}:
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
	defer func() { <-l.turn }()

	// Another request can have replaced a rejected ticket meanwhile.
	if t := l.current; t != nil && rejected != nil && t.header.Get("Cookie") == rejected.Get("Cookie") {
		l.current = nil
	}
	old := l.current
	valid := old != nil && time.Since(old.issued) < TicketLifetime
	if valid && time.Since(old.issued) < TicketLifetime/2 {
		return old.header, nil
	}
	var next *ticket
	var err error
	if valid {
		next, err = l.request(ctx, l.user, old.Ticket)
	}
	if next == nil {
		next, err = l.request(ctx, l.user, l.password)
	}
	if err != nil {
		if valid && ctx.Err() == nil {
			return old.header, nil // it still works, and the next request tries again
		}
		return nil, err
	}
	l.current = next
	return next.header, nil
}

// requestTicket asks for a ticket. password can also be a ticket that is still
// valid.
func (c *Client) requestTicket(ctx context.Context, user, password string) (*ticket, error) {
	t := &ticket{issued: time.Now()} // before the request: the server's clock starts later
	in := map[string]string{"username": user, "password": password}
	if err := c.send(ctx, http.MethodPost, "access/ticket", nil, in, t, nil); err != nil {
		return nil, err
	}
	switch {
	case strings.HasPrefix(t.Ticket, "PBS:!tfa!"):
		return nil, ErrTwoFactor
	case !strings.HasPrefix(t.Ticket, "PBS:"):
		return nil, fmt.Errorf("%w: it gave no ticket", ErrLogin)
	}
	t.header = http.Header{
		"Cookie":              {"PBSAuthCookie=" + url.PathEscape(t.Ticket)},
		"Csrfpreventiontoken": {t.CSRF},
	}
	return t, nil
}
