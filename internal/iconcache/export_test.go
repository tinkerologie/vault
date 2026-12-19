package iconcache

import (
	"crypto/x509"
	"net/netip"
	"time"
)

// withDialCheck replaces the address check; tests use it to reach their
// loopback servers.
func withDialCheck(check func(netip.AddrPort) error) Option {
	return func(f *Fetcher) { f.check = check }
}

// withRootCAs makes the fetcher trust a test server's certificate.
func withRootCAs(pool *x509.CertPool) Option {
	return func(f *Fetcher) { f.rootCAs = pool }
}

func withClock(now func() time.Time) Option {
	return func(f *Fetcher) { f.now = now }
}

func withInterval(d time.Duration) Option {
	return func(f *Fetcher) { f.interval = d }
}

// Test hooks for the external test package.
var (
	WithDialCheck = withDialCheck
	WithRootCAs   = withRootCAs
)
