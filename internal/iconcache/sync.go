package iconcache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/tinkerologie/vault/internal/safepath"
)

const (
	// maxConcurrentFetches bounds the downloads one sync runs at once.
	maxConcurrentFetches = 4
	// negativeTTL is how long a failed fetch is remembered before the same
	// container and URL are tried again.
	negativeTTL = time.Hour
	// syncInterval is how often Run looks for containers with no icon.
	syncInterval = 10 * time.Minute
	// sourceExt names the record beside each cached icon,
	// "<name>-icon.src", that holds sourceTag of the URL it came from. The
	// icon handler serves raster extensions only, so it never serves it.
	sourceExt = ".src"
)

// sourceTag identifies an icon URL in the cache: its SHA-256, never the URL,
// whose path or query can hold tokens.
func sourceTag(rawURL string) string {
	sum := sha256.Sum256([]byte(rawURL))
	return hex.EncodeToString(sum[:])
}

// WithSkip sets a check for containers that already have a local icon, so
// they are never fetched.
func WithSkip(skip func(name string) bool) Option {
	return func(f *Fetcher) { f.skip = skip }
}

// Run syncs once straight away and then every interval until ctx ends.
func (f *Fetcher) Run(ctx context.Context) {
	ticker := time.NewTicker(f.interval)
	defer ticker.Stop()
	for {
		f.Sync(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Sync first prunes cached icons that no listed container's current URL
// produced: the container is gone, has no icon URL, or its URL changed.
// Then it fetches the icon of every listed container that has none, at most
// maxConcurrentFetches at a time, and returns when they are done. Failures
// are logged once and remembered for negativeTTL.
func (f *Fetcher) Sync(ctx context.Context) {
	if f == nil || f.sources == nil {
		return
	}
	srcs, err := f.sources(ctx)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("Warning: listing container icon URLs: %v", err)
		}
		return
	}
	if err := os.MkdirAll(f.dir, 0o700); err != nil {
		log.Printf("Warning: creating icon cache directory: %v", err)
		return
	}
	if err := f.prune(srcs); err != nil {
		log.Printf("Warning: pruning icon cache: %v", err)
	}

	sem := make(chan struct{}, maxConcurrentFetches)
	var wg sync.WaitGroup
	for _, src := range srcs {
		if ctx.Err() != nil {
			break
		}
		if !f.wanted(src) {
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			continue
		}
		wg.Go(func() {
			defer func() { <-sem }()
			if err := f.fetch(ctx, src); err != nil && ctx.Err() == nil {
				f.remember(src)
				log.Printf("Warning: icon for container %q not cached: %v", src.Name, err)
			}
		})
	}
	wg.Wait()
}

// wanted reports whether src should be fetched now: it has a URL and a
// valid name, has no local icon nor one cached from this URL, and has no
// remembered failure.
func (f *Fetcher) wanted(src Source) bool {
	if src.URL == "" {
		return false
	}
	name, err := safepath.NormalizeComponent(src.Name)
	if err != nil || name != src.Name {
		return false
	}
	if f.skip != nil && f.skip(name) {
		return false
	}
	if f.cachedFrom(name, src.URL) {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	until, failed := f.failed[failKey(src)]
	if failed && f.now().Before(until) {
		return false
	}
	delete(f.failed, failKey(src))
	return true
}

func (f *Fetcher) remember(src Source) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failed[failKey(src)] = f.now().Add(negativeTTL)
}

func failKey(src Source) string { return src.Name + "\x00" + src.URL }

// cachedFrom reports whether the cache holds a regular icon file for name,
// in any accepted format, fetched from rawURL.
func (f *Fetcher) cachedFrom(name, rawURL string) bool {
	root, err := os.OpenRoot(f.dir)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	if storedTag(root, name) != sourceTag(rawURL) {
		return false
	}
	for _, ext := range rasterExts {
		if info, err := root.Lstat(name + "-icon" + ext); err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// storedTag returns the source tag recorded for name's cached icon, or ""
// when there is none.
func storedTag(root *os.Root, name string) string {
	file := name + "-icon" + sourceExt
	if info, err := root.Lstat(file); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	data, err := root.ReadFile(file)
	if err != nil {
		return ""
	}
	return string(data)
}

// prune removes every cached icon, and its source record, that srcs does
// not want as it is: its container is not listed, has no icon URL, or was
// fetched from another URL. A container's name may be reused, and its icon
// URL edited, so an icon only stays while its record matches.
func (f *Fetcher) prune(srcs []Source) error {
	want := make(map[string]string, len(srcs))
	for _, src := range srcs {
		if src.URL != "" {
			want[src.Name] = sourceTag(src.URL)
		}
	}
	root, err := os.OpenRoot(f.dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	entries, err := dir.ReadDir(-1)
	_ = dir.Close()
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		name, ok := cachedName(entry.Name())
		if !ok || entry.IsDir() {
			continue
		}
		if tag, listed := want[name]; listed && storedTag(root, name) == tag {
			continue
		}
		if err := root.Remove(entry.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// cachedName returns the container name of a cache file the Fetcher writes,
// "<name>-icon<ext>" with a raster extension or sourceExt.
func cachedName(file string) (string, bool) {
	for _, ext := range append(rasterExtList(), sourceExt) {
		if name, ok := strings.CutSuffix(file, "-icon"+ext); ok && name != "" {
			return name, true
		}
	}
	return "", false
}

func rasterExtList() []string {
	exts := make([]string, 0, len(rasterExts))
	for _, ext := range rasterExts {
		exts = append(exts, ext)
	}
	return exts
}
