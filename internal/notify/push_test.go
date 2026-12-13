package notify

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/tinkerologie/vault/internal/outbound/outboundtest"
)

// recordedRequest is one request a fake provider received.
type recordedRequest struct {
	Method string
	Path   string
	Query  string
	Header http.Header
	Body   []byte
}

// fakeProvider is a provider endpoint reached through the real outbound
// policy. hosts maps the provider's host names to the addresses the
// transport sees, so tier checks (https on public hosts, LAN rules) apply.
type fakeProvider struct {
	mu       sync.Mutex
	requests []recordedRequest
	status   int
	body     string
	ctype    string
	env      Env
	server   *outboundtest.Server
}

func newFakeProvider(t *testing.T, hosts map[string]string, status int, body, ctype string) *fakeProvider {
	t.Helper()
	f := &fakeProvider{status: status, body: body, ctype: ctype}
	f.server = outboundtest.New(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.requests = append(f.requests, recordedRequest{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Header: r.Header.Clone(), Body: raw})
		status, body, ctype := f.status, f.body, f.ctype
		f.mu.Unlock()
		if ctype != "" {
			w.Header().Set("Content-Type", ctype)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}), hosts)
	f.env = Env{Outbound: f.server.Options()}
	return f
}

func (f *fakeProvider) respond(status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.body = status, body
}

func (f *fakeProvider) last(t *testing.T) recordedRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		t.Fatal("provider received nothing")
	}
	return f.requests[len(f.requests)-1]
}

func (f *fakeProvider) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func backupMsg(t *testing.T, status string) Message {
	t.Helper()
	m, ok := BackupMessage(BackupOutcome{JobName: "Nightly <Apps> & DBs", Status: status, Done: 2, Failed: 1, SizeBytes: 2048, FailedNames: []string{"plex"}})
	if !ok {
		t.Fatalf("no message for %s", status)
	}
	return m
}

func deliver(t *testing.T, env Env, typ, config string, m Message) error {
	t.Helper()
	return Deliver(context.Background(), env, typ, config, m)
}

// sealedValue has the shape of a secret this server's key cannot open.
var sealedValue = "vault-sealed:v1:" + strings.Repeat("A", 40)
