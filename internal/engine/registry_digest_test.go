package engine

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const regDigest801 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

// fakeRegistry801 follows the Docker registry protocol: an anonymous HEAD is
// challenged with a Bearer realm; a token from the realm makes the HEAD
// answer with Docker-Content-Digest.
type fakeRegistry801 struct {
	mu      sync.Mutex
	methods []string
	status  int // forced manifest status after auth (0 = 200)
	token   int // forced token status (0 = 200)
	srv     *httptest.Server
}

func newFakeRegistry801(t *testing.T) (*fakeRegistry801, *RegistryChecker) {
	t.Helper()
	f := &fakeRegistry801{}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.methods = append(f.methods, r.Method+" "+r.URL.Path)
		f.mu.Unlock()
		switch {
		case r.URL.Path == "/token":
			if r.URL.Query().Get("scope") != "repository:linuxserver/plex:pull" || r.URL.Query().Get("service") != "registry.test" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if f.token != 0 {
				w.WriteHeader(f.token)
				return
			}
			_, _ = w.Write([]byte(`{"token":"anon-token"}`))
		case r.URL.Path == "/v2/linuxserver/plex/manifests/latest":
			if r.Method != http.MethodHead {
				t.Errorf("manifest %s: only HEAD is allowed (GET counts as a pull)", r.Method)
			}
			if !strings.Contains(r.Header.Get("Accept"), "application/vnd.oci.image.index.v1+json") {
				t.Errorf("Accept = %q", r.Header.Get("Accept"))
			}
			if r.Header.Get("Authorization") != "Bearer anon-token" {
				w.Header().Set("WWW-Authenticate", `Bearer realm="`+f.srv.URL+`/token",service="registry.test",scope="repository:linuxserver/plex:pull"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if f.status != 0 {
				w.WriteHeader(f.status)
				return
			}
			w.Header().Set("Docker-Content-Digest", regDigest801)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.srv.Close)
	rc := NewRegistryChecker()
	rc.client.Transport = f.srv.Client().Transport
	rc.baseURL = func(string) string { return f.srv.URL }
	return f, rc
}

func TestRegistryCheckerUsesHEADWithAnAnonymousToken(t *testing.T) {
	f, rc := newFakeRegistry801(t)
	digest, host, err := rc.ManifestDigest(context.Background(), "lscr.io/linuxserver/plex")
	if err != nil || digest != regDigest801 || host != "lscr.io" {
		t.Fatalf("ManifestDigest = %q, %q, %v", digest, host, err)
	}
	want := []string{"HEAD /v2/linuxserver/plex/manifests/latest", "GET /token", "HEAD /v2/linuxserver/plex/manifests/latest"}
	if strings.Join(f.methods, "|") != strings.Join(want, "|") {
		t.Fatalf("requests = %v", f.methods)
	}
}

func TestRegistryCheckerClassifiesFailures(t *testing.T) {
	cases := []struct {
		name          string
		status, token int
		want          error
	}{
		{"rate limited", http.StatusTooManyRequests, 0, ErrRegistryRateLimited},
		{"token rate limited", 0, http.StatusTooManyRequests, ErrRegistryRateLimited},
		{"private", http.StatusUnauthorized, 0, ErrRegistryUnauthorized},
		{"private 404", http.StatusNotFound, 0, ErrRegistryUnauthorized},
		{"token refused", 0, http.StatusForbidden, ErrRegistryUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, rc := newFakeRegistry801(t)
			f.status, f.token = tc.status, tc.token
			if _, _, err := rc.ManifestDigest(context.Background(), "lscr.io/linuxserver/plex:latest"); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
	f, rc := newFakeRegistry801(t)
	f.status = http.StatusInternalServerError
	if _, _, err := rc.ManifestDigest(context.Background(), "lscr.io/linuxserver/plex"); err == nil || errors.Is(err, ErrRegistryRateLimited) {
		t.Fatalf("err = %v", err)
	}
}

// A token realm over plain HTTP on another host is refused, so no request
// leaves unencrypted.
func TestRegistryCheckerRefusesAPlainHTTPRealm(t *testing.T) {
	rc := NewRegistryChecker()
	if _, err := rc.anonymousToken(context.Background(), "https://lscr.io", `Bearer realm="http://evil.test/token"`); err == nil {
		t.Fatal("plain HTTP realm accepted")
	}
	if _, err := rc.anonymousToken(context.Background(), "https://lscr.io", `Basic realm="x"`); !errors.Is(err, ErrRegistryUnauthorized) {
		t.Fatalf("basic challenge: %v", err)
	}
}

func TestRegistryRepoTagNormalisesDockerHub(t *testing.T) {
	domain, path, tag, err := registryRepoTag("mariadb")
	if err != nil || domain != "docker.io" || path != "library/mariadb" || tag != "latest" {
		t.Fatalf("= %q %q %q %v", domain, path, tag, err)
	}
	if got := NewRegistryChecker().baseURL("docker.io"); got != "https://registry-1.docker.io" {
		t.Fatalf("docker hub base = %q", got)
	}
	if _, _, _, err := registryRepoTag("bad ref!"); err == nil {
		t.Fatal("invalid reference accepted")
	}
}

func TestParseAuthChallenge(t *testing.T) {
	scheme, p := parseAuthChallenge(`Bearer realm="https://auth.docker.io/token",service="registry.docker.io",scope="repository:library/x:pull"`)
	if scheme != "Bearer" || p["realm"] != "https://auth.docker.io/token" || p["service"] != "registry.docker.io" || p["scope"] != "repository:library/x:pull" {
		t.Fatalf("= %q %v", scheme, p)
	}
	_, p = parseAuthChallenge(`Bearer realm=https://r.test/t,service=svc`)
	if p["realm"] != "https://r.test/t" || p["service"] != "svc" {
		t.Fatalf("unquoted = %v", p)
	}
}

func TestLocalManifestDigestMatchesTheRepository(t *testing.T) {
	digests := []string{"lscr.io/linuxserver/plex@" + shaA801, "ghcr.io/other/plex@" + shaB801}
	if got := localManifestDigest("lscr.io/linuxserver/plex:latest", digests); got != shaA801 {
		t.Fatalf("matched = %q", got)
	}
	if got := localManifestDigest("docker.io/x/y:1", digests); got != shaB801 {
		t.Fatalf("fallback = %q", got)
	}
	if got := localManifestDigest("x", nil); got != "" {
		t.Fatalf("none = %q", got)
	}
}

// registryWith801 serves handler over TLS and points a checker at it.
func registryWith801(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *RegistryChecker) {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	rc := NewRegistryChecker()
	rc.client.Transport = srv.Client().Transport
	rc.baseURL = func(string) string { return srv.URL }
	return srv, rc
}

// The token service's answers and the manifest's headers are checked.
func TestRegistryCheckerTokenAndDigestAnswers(t *testing.T) {
	cases := []struct {
		name      string
		token     func(w http.ResponseWriter)
		digest    string
		want      string
		wantError error
	}{
		{"access_token", func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"access_token":"anon-token"}`)) }, regDigest801, regDigest801, nil},
		{"no token", func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{}`)) }, regDigest801, "", ErrRegistryUnauthorized},
		{"bad token body", func(w http.ResponseWriter) { _, _ = w.Write([]byte(`not json`)) }, regDigest801, "", nil},
		{"token service error", func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) }, regDigest801, "", nil},
		{"no digest", func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"token":"anon-token"}`)) }, "md5:abc", "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var srv *httptest.Server
			srv, rc := registryWith801(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/token" {
					tc.token(w)
					return
				}
				if r.Header.Get("Authorization") != "Bearer anon-token" {
					w.Header().Set("WWW-Authenticate", `Bearer realm="`+srv.URL+`/token"`)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Header().Set("Docker-Content-Digest", tc.digest)
			})
			got, _, err := rc.ManifestDigest(context.Background(), "lscr.io/linuxserver/plex")
			if got != tc.want || (tc.want == "") != (err != nil) || (tc.wantError != nil && !errors.Is(err, tc.wantError)) {
				t.Fatalf("ManifestDigest = %q, %v", got, err)
			}
		})
	}
}

func TestRegistryCheckerTransportFailures(t *testing.T) {
	srv, rc := registryWith801(t, func(http.ResponseWriter, *http.Request) {})
	srv.Close()
	if _, _, err := rc.ManifestDigest(context.Background(), "lscr.io/linuxserver/plex"); err == nil || !strings.Contains(err.Error(), "asking the registry") {
		t.Fatalf("closed registry: %v", err)
	}
	if _, err := rc.anonymousToken(context.Background(), srv.URL, `Bearer realm="`+srv.URL+`/token"`); err == nil {
		t.Fatal("closed token service answered")
	}
	if _, err := rc.anonymousToken(context.Background(), "https://lscr.io", "Bearer realm=\"https://x\x7f\""); err == nil {
		t.Fatal("invalid realm accepted")
	}
	if _, _, err := rc.ManifestDigest(context.Background(), "bad ref!"); err == nil {
		t.Fatal("invalid reference accepted")
	}
	// The second HEAD (with the token) fails too.
	var hits int
	var srv2 *httptest.Server
	srv2, rc2 := registryWith801(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			_, _ = w.Write([]byte(`{"token":"t"}`))
			return
		}
		hits++
		if hits > 1 {
			srv2.CloseClientConnections()
			return
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+srv2.URL+`/token"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	if _, _, err := rc2.ManifestDigest(context.Background(), "lscr.io/linuxserver/plex"); err == nil {
		t.Fatal("dropped connection answered")
	}
}

func TestRegistryCheckerRedirectsAndDockerHub(t *testing.T) {
	rc := NewRegistryChecker()
	if got := rc.baseURL("docker.io"); got != "https://registry-1.docker.io" {
		t.Fatalf("docker.io base = %s", got)
	}
	if got := rc.baseURL("ghcr.io"); got != "https://ghcr.io" {
		t.Fatalf("ghcr.io base = %s", got)
	}
	plain, _ := http.NewRequest(http.MethodHead, "http://lscr.io/v2/", nil)
	secure, _ := http.NewRequest(http.MethodHead, "https://cdn.lscr.io/v2/", nil)
	if err := rc.client.CheckRedirect(plain, nil); err == nil {
		t.Fatal("redirect to plain HTTP allowed")
	}
	if err := rc.client.CheckRedirect(secure, nil); err != nil {
		t.Fatalf("https redirect refused: %v", err)
	}
	if err := rc.client.CheckRedirect(secure, make([]*http.Request, 5)); err == nil {
		t.Fatal("sixth redirect allowed")
	}
}
