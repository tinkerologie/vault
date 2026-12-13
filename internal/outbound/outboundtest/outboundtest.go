// Package outboundtest lets tests drive the outbound transport against local
// servers without weakening its address checks. A fake resolver maps test
// host names to realistic addresses (public, private LAN or blocked), the
// transport checks those addresses exactly as in production, and the injected
// dialer then connects every permitted address to an in-process server.
package outboundtest

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/outbound"
)

// StaticResolver answers lookups from a fixed table. Unknown names fail.
type StaticResolver map[string][]netip.Addr

// LookupNetIP implements outbound.Resolver.
func (r StaticResolver) LookupNetIP(_ context.Context, _ string, host string) ([]netip.Addr, error) {
	if addrs, ok := r[strings.ToLower(host)]; ok {
		return addrs, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

// Server is a pair of in-process HTTP servers, one plain and one TLS, reached
// through the outbound transport under made-up host names.
type Server struct {
	plain    *httptest.Server
	secure   *httptest.Server
	resolver StaticResolver
	roots    *x509.CertPool

	mu      sync.Mutex
	dialled []string
}

// New starts the servers. hosts maps each test host name to one or more
// comma-separated IP addresses that the transport will see for it. The TLS
// certificate is valid for every host name given. Connections to port 443 or
// 465 reach the TLS server; every other port reaches the plain one.
func New(t testing.TB, handler http.Handler, hosts map[string]string) *Server {
	t.Helper()
	s := &Server{resolver: StaticResolver{}}
	names := make([]string, 0, len(hosts))
	for host, ips := range hosts {
		names = append(names, host)
		for ip := range strings.SplitSeq(ips, ",") {
			s.resolver[strings.ToLower(host)] = append(s.resolver[strings.ToLower(host)], netip.MustParseAddr(strings.TrimSpace(ip)))
		}
	}
	cert, pool := certificate(t, names)
	s.roots = pool
	s.plain = httptest.NewServer(handler)
	s.secure = httptest.NewUnstartedServer(handler)
	s.secure.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	s.secure.StartTLS()
	t.Cleanup(func() {
		s.plain.Close()
		s.secure.Close()
	})
	return s
}

// Options returns transport options that resolve through the host table and
// dial the in-process servers.
func (s *Server) Options() outbound.Options {
	return outbound.Options{
		Resolver:  s.resolver,
		Dial:      s.dial,
		TLSConfig: &tls.Config{RootCAs: s.roots, MinVersion: tls.VersionTLS12},
		// Fixture addresses are fake; don't let the test machine's own
		// interfaces decide which of them are reachable.
		HostNetworks: func() []netip.Prefix { return nil },
	}
}

// Dialled returns every address the transport connected to, in order.
func (s *Server) Dialled() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.dialled...)
}

func (s *Server) dial(ctx context.Context, network, address string) (net.Conn, error) {
	s.mu.Lock()
	s.dialled = append(s.dialled, address)
	s.mu.Unlock()
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	target := s.plain.Listener.Addr().String()
	if port == "443" || port == "465" {
		target = s.secure.Listener.Addr().String()
	}
	var d net.Dialer
	return d.DialContext(ctx, network, target)
}

func certificate(t testing.TB, names []string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "outboundtest"},
		DNSNames:              names,
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, pool
}
