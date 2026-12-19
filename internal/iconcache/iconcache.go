// Package iconcache downloads remote container icons that Unraid has not
// cached locally into a Vault-owned cache directory, in the background (#949).
//
// Unraid's Docker page downloads a container's icon lazily, so a container
// whose page was never opened has no icon on disk. The Fetcher reads each
// container's icon URL (from its net.unraid.docker.icon label or dockerMan
// template), fetches the ones with no local icon, and writes them as
// "<name>-icon.<ext>" so the icon handler finds them like any cached icon.
// It never runs in an HTTP request path.
package iconcache

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/tinkerologie/vault/internal/safepath"
)

const (
	// MaxIconBytes caps one downloaded icon, matching the icon handler.
	MaxIconBytes = 2 << 20
	fetchTimeout = 10 * time.Second
	maxRedirects = 3
)

// rasterExts maps the content types http.DetectContentType reports for the
// accepted raster formats to the cached file's extension. SVG and HTML are
// never accepted: an icon must not be able to carry script.
var rasterExts = map[string]string{
	"image/png":  ".png",
	"image/jpeg": ".jpg",
	"image/gif":  ".gif",
	"image/webp": ".webp",
}

// Source is a container and the remote icon URL Unraid would show for it.
type Source struct {
	Name string
	URL  string
}

// Fetcher downloads missing container icons into its cache directory.
type Fetcher struct {
	dir     string
	sources func(context.Context) ([]Source, error)
	client  *http.Client
	skip    func(name string) bool

	now      func() time.Time
	interval time.Duration
	mu       sync.Mutex
	failed   map[string]time.Time // failKey → retry after

	check   func(netip.AddrPort) error
	rootCAs *x509.CertPool
}

// Option configures a Fetcher.
type Option func(*Fetcher)

// New returns a Fetcher that caches icons in dir for the containers sources
// lists.
func New(dir string, sources func(context.Context) ([]Source, error), opts ...Option) *Fetcher {
	f := &Fetcher{
		dir:      dir,
		sources:  sources,
		check:    checkAddr,
		now:      time.Now,
		interval: syncInterval,
		failed:   map[string]time.Time{},
	}
	for _, opt := range opts {
		opt(f)
	}
	f.client = newClient(f.check, f.rootCAs)
	return f
}

// newClient builds the hardened HTTP client: every connection, redirects
// included, passes check after DNS resolution; no proxy, no cookie jar.
func newClient(check func(netip.AddrPort) error, rootCAs *x509.CertPool) *http.Client {
	dialer := &net.Dialer{Timeout: fetchTimeout, Control: dialControl(check)}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: rootCAs},
		TLSHandshakeTimeout:   fetchTimeout,
		ResponseHeaderTimeout: fetchTimeout,
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   fetchTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return fmt.Errorf("more than %d redirects", maxRedirects)
			}
			return checkURL(req.URL)
		},
	}
}

// checkURL accepts only https URLs with a host and no user credentials.
func checkURL(u *url.URL) error {
	switch {
	case u.Scheme != "https":
		return errors.New("icon URL is not https")
	case u.Host == "" || u.Hostname() == "":
		return errors.New("icon URL has no host")
	case u.User != nil:
		return errors.New("icon URL carries credentials")
	}
	return nil
}

// fetch downloads one icon and caches it atomically. Errors never carry the
// URL's path or query, which can hold tokens.
func (f *Fetcher) fetch(ctx context.Context, src Source) error {
	name, err := safepath.NormalizeComponent(src.Name)
	if err != nil {
		return fmt.Errorf("container name: %w", err)
	}
	u, err := url.Parse(src.URL)
	if err != nil {
		return errors.New("icon URL does not parse")
	}
	if err := checkURL(u); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return fmt.Errorf("building request to %s: %w", u.Host, err)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return fmt.Errorf("fetching from %s: %w", u.Host, unwrapURLError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fetching from %s: status %d", u.Host, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxIconBytes+1))
	if err != nil {
		return fmt.Errorf("reading from %s: %w", u.Host, unwrapURLError(err))
	}
	if len(data) > MaxIconBytes {
		return fmt.Errorf("icon from %s is larger than %d bytes", u.Host, MaxIconBytes)
	}
	if len(data) == 0 {
		return fmt.Errorf("icon from %s is empty", u.Host)
	}
	ext, ok := rasterExts[http.DetectContentType(data)]
	if !ok {
		return fmt.Errorf("icon from %s is not PNG, JPEG, GIF or WebP", u.Host)
	}
	return f.store(name, src.URL, data, ext)
}

// unwrapURLError drops *url.Error's wrapper, whose message repeats the full
// URL.
func unwrapURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// store writes data as "<name>-icon<ext>", drops the name's icon in any
// other format, and records the source URL's tag beside it, each file
// through a temporary file and a rename, so a reader never sees a partial
// icon. The tag is written last: a crash before it leaves an icon that the
// next sync prunes and fetches again. name has already passed
// safepath.NormalizeComponent, and every path is resolved inside an os.Root
// for the cache directory.
func (f *Fetcher) store(name, rawURL string, data []byte, ext string) error {
	root, err := os.OpenRoot(f.dir)
	if err != nil {
		return fmt.Errorf("opening icon cache: %w", err)
	}
	defer func() { _ = root.Close() }()
	if err := writeAtomic(root, name+"-icon"+ext, data); err != nil {
		return fmt.Errorf("publishing icon: %w", err)
	}
	for _, other := range rasterExts {
		if other != ext {
			if err := root.Remove(name + "-icon" + other); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("removing replaced icon: %w", err)
			}
		}
	}
	if err := writeAtomic(root, name+"-icon"+sourceExt, []byte(sourceTag(rawURL))); err != nil {
		return fmt.Errorf("recording icon source: %w", err)
	}
	return nil
}

// writeAtomic writes data to final inside root through a temporary file and
// a rename.
func writeAtomic(root *os.Root, final string, data []byte) error {
	tmp := ".tmp-" + rand.Text()
	file, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("creating temp file: %w", err)
	}
	_, werr := file.Write(data)
	cerr := file.Close()
	if err := errors.Join(werr, cerr); err != nil {
		_ = root.Remove(tmp)
		return fmt.Errorf("writing temp file: %w", err)
	}
	if err := root.Rename(tmp, final); err != nil {
		_ = root.Remove(tmp)
		return fmt.Errorf("renaming temp file: %w", err)
	}
	return nil
}
