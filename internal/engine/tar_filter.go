package engine

import (
	"path"
	"strings"
)

// tarIncludeSet is the path-filter used by untarDirectoryFiltered to select
// only the tar entries explicitly requested by a partial restore. An empty
// set means "extract everything" — the legacy behaviour callers fall back
// to when no file-paths filter is supplied.
type tarIncludeSet struct {
	// exact holds the literal entry names (forward-slash separated, no
	// leading slash) the user picked from the file tree.
	exact map[string]struct{}
	// ancestors holds every strict parent directory of an exact entry.
	ancestors map[string]struct{}
	// found collects the exact entries that matches has seen, or has seen
	// something below, for missingError.
	found map[string]struct{}
}

// newIncludeSet builds a tarIncludeSet from a list of paths. Empty input
// yields a permissive set whose matches() always returns true.
func newIncludeSet(paths []string) tarIncludeSet {
	if len(paths) == 0 {
		return tarIncludeSet{}
	}
	set := tarIncludeSet{
		exact:     make(map[string]struct{}, len(paths)),
		ancestors: make(map[string]struct{}),
		found:     make(map[string]struct{}),
	}
	for _, p := range paths {
		p = strings.Trim(strings.ReplaceAll(p, "\\", "/"), "/")
		if p == "" {
			continue
		}
		set.exact[p] = struct{}{}
		for parent := path.Dir(p); parent != "." && parent != "/"; parent = path.Dir(parent) {
			set.ancestors[parent] = struct{}{}
		}
	}
	return set
}

// SelectedEntries returns the rule by which a partial restore picks the entries
// of an archive. Without paths every entry is picked.
func SelectedEntries(paths []string) func(name string) bool {
	return newIncludeSet(paths).matches
}

// matches reports whether a tar entry's Name should be extracted. The empty
// set always matches (legacy whole-archive extract).
func (s tarIncludeSet) matches(name string) bool {
	if s.exact == nil {
		return true
	}
	// The picker shows names as the sidecar has them.
	clean := strings.Trim(strings.ReplaceAll(ListedName(name), "\\", "/"), "/")
	if clean == "" {
		return false
	}
	matched := false
	// The entry itself, or a descendant of a directory the caller picked. The
	// walk goes up from the entry, so a selection of many files stays fast.
	for p := clean; ; {
		if _, ok := s.exact[p]; ok {
			s.found[p] = struct{}{}
			matched = true
		}
		end := strings.LastIndexByte(p, '/')
		if end < 0 {
			return matched
		}
		p = p[:end]
	}
}

// isAncestorOf reports whether name is a strict ancestor directory of an
// explicitly requested path. Partial restores select leaf files, so the
// directories containing them never match; a caller that sees one of these
// directory entries can still restore its recorded metadata (#442) without
// pulling in any sibling content.
func (s tarIncludeSet) isAncestorOf(name string) bool {
	clean := strings.Trim(strings.ReplaceAll(ListedName(name), "\\", "/"), "/")
	_, ok := s.ancestors[clean]
	return ok
}
