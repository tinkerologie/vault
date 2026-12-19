package cli

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tinkerologie/vault/internal/api/handlers"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/iconcache"
)

// iconCacheDir is where the daemon caches remote container icons that
// Unraid has not (#949). It sits beside the hybrid working database on the
// RAM-backed root filesystem, so icons never wear the flash drive and are
// removed on uninstall.
var iconCacheDir = filepath.Join(hybridWorkingDir, "icons")

// newIconFetcher returns the daemon's background icon fetcher. Containers
// that already have an icon the icon handler would serve are not fetched.
func newIconFetcher(dir string) *iconcache.Fetcher {
	local := handlers.NewIconHandler(dir)
	return iconcache.New(dir, iconSources(dockerIconURLs),
		iconcache.WithSkip(func(name string) bool { return local.HasIcon("container", name) }))
}

// dockerIconURLs lists container icon URLs from Docker and the dockerMan
// templates.
func dockerIconURLs(ctx context.Context) (map[string]string, error) {
	h, err := engine.NewContainerHandler()
	if err != nil {
		return nil, fmt.Errorf("connecting to docker: %w", err)
	}
	defer func() { _ = h.Close() }()
	return h.IconURLs(ctx)
}

// iconSources adapts a name → icon URL listing to the fetcher's sources,
// ordered by name.
func iconSources(list func(context.Context) (map[string]string, error)) func(context.Context) ([]iconcache.Source, error) {
	return func(ctx context.Context) ([]iconcache.Source, error) {
		urls, err := list(ctx)
		if err != nil {
			return nil, err
		}
		srcs := make([]iconcache.Source, 0, len(urls))
		for name, url := range urls {
			srcs = append(srcs, iconcache.Source{Name: name, URL: url})
		}
		slices.SortFunc(srcs, func(a, b iconcache.Source) int { return strings.Compare(a.Name, b.Name) })
		return srcs, nil
	}
}
