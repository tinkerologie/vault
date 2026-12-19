package iconcache

import (
	"context"
	"log"
	"os"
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
)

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

// Sync fetches the icon of every listed container that has none yet, at
// most maxConcurrentFetches at a time, and returns when they are done.
// Failures are logged once and remembered for negativeTTL.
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
// valid name, has no local or cached icon, and has no remembered failure.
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
	if f.cached(name) {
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

// cached reports whether the cache already holds a regular icon file for
// name, in any accepted format.
func (f *Fetcher) cached(name string) bool {
	root, err := os.OpenRoot(f.dir)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	for _, ext := range rasterExts {
		if info, err := root.Lstat(name + "-icon" + ext); err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}
