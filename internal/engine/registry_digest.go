package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/distribution/reference"
)

// Registry digest check for the post-backup auto-update (#801).
//
// Before it pulls, Vault asks the registry which manifest the tag names with
// an HTTP HEAD request to /v2/<repository>/manifests/<tag>, the same version
// check Unraid's Docker tab makes. Docker Hub does not count HEAD requests
// towards its pull rate limit (docs.docker.com/docker-hub/usage/pulls), so an
// unchanged image costs no pull. Only a different digest leads to a pull.
// Requests are anonymous: Vault sends no registry credentials.

// ErrRegistryRateLimited is a 429 from the registry; Vault stops asking that
// registry for the rest of the Backup Run.
var ErrRegistryRateLimited = errors.New("the registry is rate-limiting requests (HTTP 429)")

// ErrRegistryUnauthorized means the registry wants credentials for the
// image, which Vault does not send: a private image.
var ErrRegistryUnauthorized = errors.New("the registry requires credentials for this image")

// registryRequestTimeout bounds each registry request.
var registryRequestTimeout = 30 * time.Second

// maxRegistryBody caps how much of a registry response Vault reads.
const maxRegistryBody = 64 << 10

var manifestDigestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// manifestAccept lists the manifest types Docker itself accepts, so the
// registry answers with the digest Docker records in RepoDigests (the index
// digest for a multi-platform image).
var manifestAccept = []string{
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.v2+json",
}

// ManifestChecker returns the digest a registry currently serves for ref
// and the registry's host.
type ManifestChecker interface {
	ManifestDigest(ctx context.Context, ref string) (digest, registry string, err error)
}

// RegistryChecker is the HTTP ManifestChecker.
type RegistryChecker struct {
	client *http.Client
	// baseURL maps a registry domain to the URL Vault calls; tests point it
	// at a local server.
	baseURL func(domain string) string
}

// NewRegistryChecker returns a checker that talks HTTPS to registries.
func NewRegistryChecker() *RegistryChecker {
	return &RegistryChecker{
		client: &http.Client{
			Timeout: registryRequestTimeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("too many redirects")
				}
				if req.URL.Scheme != "https" {
					return fmt.Errorf("refusing a redirect to %s", req.URL.Scheme)
				}
				return nil
			},
		},
		baseURL: func(domain string) string {
			if domain == "docker.io" {
				domain = "registry-1.docker.io"
			}
			return "https://" + domain
		},
	}
}

// registryRepoTag splits ref into registry domain, repository path and tag.
func registryRepoTag(ref string) (domain, path, tag string, err error) {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return "", "", "", fmt.Errorf("parsing %s: %w", ref, err)
	}
	named = reference.TagNameOnly(named)
	tagged, ok := named.(reference.Tagged)
	if !ok {
		return "", "", "", fmt.Errorf("%s has no tag", ref)
	}
	return reference.Domain(named), reference.Path(named), tagged.Tag(), nil
}

// ManifestDigest asks the registry for the digest of ref's tag with a HEAD
// request, fetching an anonymous bearer token when the registry asks for one.
func (rc *RegistryChecker) ManifestDigest(ctx context.Context, ref string) (string, string, error) {
	domain, path, tag, err := registryRepoTag(ref)
	if err != nil {
		return "", "", err
	}
	base := rc.baseURL(domain)
	manifestURL := fmt.Sprintf("%s/v2/%s/manifests/%s", base, path, url.PathEscape(tag))

	resp, err := rc.head(ctx, manifestURL, "")
	if err != nil {
		return "", domain, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		token, terr := rc.anonymousToken(ctx, base, resp.Header.Get("WWW-Authenticate"))
		if terr != nil {
			return "", domain, terr
		}
		if resp, err = rc.head(ctx, manifestURL, token); err != nil {
			return "", domain, err
		}
	}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return "", domain, ErrRegistryRateLimited
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return "", domain, ErrRegistryUnauthorized
	case resp.StatusCode == http.StatusNotFound:
		// Registries answer 404 for a private repository to anonymous
		// clients as often as for a missing one.
		return "", domain, fmt.Errorf("%w (or the tag does not exist)", ErrRegistryUnauthorized)
	case resp.StatusCode != http.StatusOK:
		return "", domain, fmt.Errorf("the registry answered HTTP %d", resp.StatusCode)
	}
	digest := strings.TrimSpace(resp.Header.Get("Docker-Content-Digest"))
	if !manifestDigestPattern.MatchString(digest) {
		return "", domain, errors.New("the registry did not report a sha256 manifest digest")
	}
	return digest, domain, nil
}

func (rc *RegistryChecker) head(ctx context.Context, target, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", strings.Join(manifestAccept, ", "))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := rc.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("asking the registry: %w", err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxRegistryBody))
	_ = resp.Body.Close()
	return resp, nil
}

// anonymousToken follows a Bearer challenge (RFC 6750 / the Docker token
// protocol) without credentials. The realm must be HTTPS, or the registry's
// own origin, so no token request leaves over plain HTTP.
func (rc *RegistryChecker) anonymousToken(ctx context.Context, base, challenge string) (string, error) {
	scheme, params := parseAuthChallenge(challenge)
	if !strings.EqualFold(scheme, "bearer") || params["realm"] == "" {
		return "", ErrRegistryUnauthorized
	}
	realm, err := url.Parse(params["realm"])
	if err != nil {
		return "", fmt.Errorf("the registry sent an invalid token realm: %w", err)
	}
	baseURL, _ := url.Parse(base)
	if realm.Scheme != "https" && (baseURL == nil || realm.Scheme != baseURL.Scheme || realm.Host != baseURL.Host) {
		return "", fmt.Errorf("refusing a token realm over %s", realm.Scheme)
	}
	q := realm.Query()
	for _, k := range []string{"service", "scope"} {
		if v := params[k]; v != "" {
			q.Set(k, v)
		}
	}
	realm.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return "", err
	}
	resp, err := rc.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("asking the registry for an anonymous token: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return "", ErrRegistryRateLimited
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return "", ErrRegistryUnauthorized
	case resp.StatusCode != http.StatusOK:
		return "", fmt.Errorf("the registry's token service answered HTTP %d", resp.StatusCode)
	}
	var body struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxRegistryBody)).Decode(&body); err != nil {
		return "", fmt.Errorf("reading the registry's token: %w", err)
	}
	if body.Token != "" {
		return body.Token, nil
	}
	if body.AccessToken != "" {
		return body.AccessToken, nil
	}
	return "", ErrRegistryUnauthorized
}

// parseAuthChallenge parses `Bearer realm="…",service="…",scope="…"`.
func parseAuthChallenge(h string) (string, map[string]string) {
	scheme, rest, _ := strings.Cut(strings.TrimSpace(h), " ")
	params := map[string]string{}
	for rest != "" {
		rest = strings.TrimLeft(rest, ", ")
		key, after, ok := strings.Cut(rest, "=")
		if !ok {
			break
		}
		key = strings.ToLower(strings.TrimSpace(key))
		var val string
		if strings.HasPrefix(after, `"`) {
			end := strings.Index(after[1:], `"`)
			if end < 0 {
				val, rest = after[1:], ""
			} else {
				val, rest = after[1:end+1], after[end+2:]
			}
		} else {
			val, rest, _ = strings.Cut(after, ",")
		}
		params[key] = val
	}
	return scheme, params
}

// localManifestDigest returns the digest the local image was pulled by for
// ref's repository, falling back to the last RepoDigest (as Unraid does).
func localManifestDigest(ref string, repoDigests []string) string {
	named, err := reference.ParseNormalizedNamed(ref)
	if err == nil {
		for _, rd := range repoDigests {
			if d, err := reference.ParseNormalizedNamed(rd); err == nil && d.Name() == named.Name() {
				if c, ok := d.(reference.Canonical); ok {
					return c.Digest().String()
				}
			}
		}
	}
	if sha := lastRepoDigestSHA(repoDigests); sha != "" {
		return sha
	}
	return ""
}

// repoDigestsFor returns every digest in repoDigests for ref's repository.
// An image re-pushed with a new index digest but the same content keeps
// both, and either may be what the registry names now (R2-4).
func repoDigestsFor(ref string, repoDigests []string) []string {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return nil
	}
	var out []string
	for _, rd := range repoDigests {
		if d, err := reference.ParseNormalizedNamed(rd); err == nil && d.Name() == named.Name() {
			if c, ok := d.(reference.Canonical); ok {
				out = append(out, c.Digest().String())
			}
		}
	}
	return out
}
