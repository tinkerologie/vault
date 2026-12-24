package engine

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// RestoreWarnings collects what a person must know about a restore that
// succeeded. The runner attaches one per item.
type RestoreWarnings struct {
	mu   sync.Mutex
	list []string
	// skippedLinks holds the symbolic links left out of the restore: the name
	// in the backup by the path it would have had. List sums them up in one
	// warning, because an item can have thousands.
	skippedLinks map[string]string
}

// maxNamedSkippedLinks is how many left-out links the warning names.
const maxNamedSkippedLinks = 3

func (w *RestoreWarnings) add(message string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.list = append(w.list, message)
}

// linkSkipped records that the link at target, called name in the backup, was
// left out. A later step of a backup chain can still restore it.
func (w *RestoreWarnings) linkSkipped(target, name string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.skippedLinks == nil {
		w.skippedLinks = map[string]string{}
	}
	w.skippedLinks[target] = name
}

func (w *RestoreWarnings) linkRestored(target string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.skippedLinks, target)
}

// skippedLinksWarning sums up the links left out, or returns "". It gives
// their names, never their targets. The caller holds w.mu.
func (w *RestoreWarnings) skippedLinksWarning() string {
	n := len(w.skippedLinks)
	if n == 0 {
		return ""
	}
	names := make([]string, 0, n)
	for _, name := range w.skippedLinks {
		names = append(names, strconv.Quote(name))
	}
	slices.Sort(names)
	shown := strings.Join(names[:min(n, maxNamedSkippedLinks)], ", ")
	if n > maxNamedSkippedLinks {
		shown += fmt.Sprintf(" and %d more", n-maxNamedSkippedLinks)
	}
	if n == 1 {
		return fmt.Sprintf("Vault did not restore 1 symbolic link, because its target leads outside this item or is not valid: %s.", shown)
	}
	return fmt.Sprintf("Vault did not restore %d symbolic links, because their targets lead outside this item or are not valid: %s.", n, shown)
}

// List returns the warnings in the order they were raised, then one for all
// the symbolic links left out.
func (w *RestoreWarnings) List() []string {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	list := slices.Clone(w.list)
	if links := w.skippedLinksWarning(); links != "" {
		list = append(list, links)
	}
	return list
}

type restoreWarningsKey struct{}

// WithRestoreWarnings attaches w to ctx.
func WithRestoreWarnings(ctx context.Context, w *RestoreWarnings) context.Context {
	return context.WithValue(ctx, restoreWarningsKey{}, w)
}

// RestoreWarningsFrom returns the collector on ctx, or nil.
func RestoreWarningsFrom(ctx context.Context) *RestoreWarnings {
	w, _ := ctx.Value(restoreWarningsKey{}).(*RestoreWarnings)
	return w
}
