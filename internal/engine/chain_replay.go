package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// ChainReplay is what the steps of one classic chain restore share. Each step
// is written over the one before it, so an earlier step must not write a path
// that the newest point no longer has, or has as another type: a file cannot
// be written where a folder is, nor below a file (#1032).
type ChainReplay struct {
	// isDir maps each path of the newest point's effective listing to whether
	// it is a directory. Nil when that point has no listing: every step is
	// then written in full.
	isDir map[string]bool
	// ownsRoot says that the first step created or emptied the target folder.
	ownsRoot bool
}

// NewChainReplay starts a chain restore. listing is the effective listing of
// the newest point, nil when there is none.
func NewChainReplay(listing *TarIndex) *ChainReplay {
	replay := &ChainReplay{}
	if listing != nil {
		replay.isDir = make(map[string]bool, len(listing.Files))
		for _, f := range listing.Files {
			replay.isDir[strings.TrimSuffix(f.Path, "/")] = f.IsDir
		}
	}
	return replay
}

// CheckSelection refuses a partial restore that names a path the newest point
// does not have. Without a listing nothing is known, so nothing is refused.
func (c *ChainReplay) CheckSelection(selected []string) error {
	if c.isDir == nil {
		return nil
	}
	include := newIncludeSet(selected)
	for p := range c.isDir {
		include.matches(p)
	}
	return include.missingError()
}

type chainStepKey struct{}

type chainStep struct {
	replay *ChainReplay
	newest bool
}

// WithChainStep marks the restore of one step of a chain. The newest step is
// always written in full.
func WithChainStep(ctx context.Context, replay *ChainReplay, newest bool) context.Context {
	return context.WithValue(ctx, chainStepKey{}, chainStep{replay, newest})
}

func chainStepFrom(ctx context.Context) (chainStep, bool) {
	step, ok := ctx.Value(chainStepKey{}).(chainStep)
	return step, ok
}

// stale reports whether an earlier step's entry must not be written.
func (s chainStep) stale(name string, isDir bool) bool {
	if s.replay == nil || s.newest || s.replay.isDir == nil {
		return false
	}
	listedDir, listed := s.replay.isDir[ListedName(strings.TrimSuffix(name, "/"))]
	return !listed || listedDir != isDir
}

// ListedName is name as a JSON sidecar holds it: each byte that is not valid
// UTF-8 is replaced with U+FFFD.
func ListedName(name string) string {
	if utf8.ValidString(name) {
		return name
	}
	return string([]rune(name))
}

// MissingPathsError refuses a selection that names paths the Restore Point does
// not have.
type MissingPathsError struct{ list string }

func (e *MissingPathsError) Error() string {
	return "this Restore Point does not contain: " + e.list
}

// missingError names the selected paths that matches never found.
func (s tarIncludeSet) missingError() error {
	var missing []string
	for p := range s.exact {
		if _, ok := s.found[p]; !ok {
			missing = append(missing, p)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	slices.Sort(missing)
	more := ""
	if n := len(missing) - 5; n > 0 {
		missing, more = missing[:5], fmt.Sprintf(" and %d more", n)
	}
	return &MissingPathsError{list: strings.Join(missing, ", ") + more}
}
