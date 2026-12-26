package dedup

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"unicode/utf8"
)

// ManifestVersion bumps on incompatible manifest schema change. Consumers
// must refuse manifests with a Version higher than the constant they were
// compiled against.
const ManifestVersion = 1

// Manifest describes one backed-up item — a file tree + per-file chunk list.
// Stored in the repo as just another chunk (PutManifest writes it via Put,
// returns the manifest's chunk ID for restore_point.manifest_id).
type Manifest struct {
	Version int                      `json:"version"`
	Item    string                   `json:"item"`
	Files   map[string]ManifestEntry `json:"files"` // key = path relative to source root
	// Installer, when set, carries an out-of-tree payload that belongs to the
	// item but is NOT part of the restored file tree — currently the Unraid
	// plugin .plg installer for chunked plugin backups. It lives outside Files
	// so it can never collide with a real file path and so a folder restore
	// never materialises it into the tree. Its chunks are still reachable for
	// GC and deep verify (see RunGC and WalkManifestClosure).
	Installer *ManifestEntry `json:"installer,omitempty"`
	// Links holds the item's symbolic links, keyed like Files by the path
	// relative to the source root. It is absent when the item has none, and
	// in every manifest written before links were recorded. A link must never
	// be put in Files: a release that does not know this record would restore
	// it as an empty regular file (ADR 0020). Links own no chunks. Every
	// writer records the links of its own run; none are carried forward from
	// a parent. Call ValidateLinks before using them.
	Links map[string]ManifestLink `json:"links,omitempty"`
	// Root is the mode and owner of the item's own folder, which Files never
	// contains. It is absent in older manifests and has no chunks.
	Root *ManifestEntry `json:"root,omitempty"`
}

// ManifestEntry is one path's metadata + chunks. For directories, Chunks is
// nil and IsDir is true. For regular files, Chunks lists the content chunks
// in order; concatenating their plaintexts reproduces the file body.
type ManifestEntry struct {
	Mode    uint32 `json:"mode"`
	ModTime string `json:"modtime"` // RFC3339
	Size    int64  `json:"size"`
	IsDir   bool   `json:"is_dir,omitempty"`
	Chunks  []ID   `json:"chunks,omitempty"`

	// Numeric owner of the path, as recorded at backup time. Restoring these
	// matters on Unraid, where appdata belongs to an unprivileged account but
	// the daemon writing the restore is root. Both are pointers so that a
	// manifest written before ownership was captured stays distinguishable
	// from one that genuinely recorded root:root — the former must leave
	// ownership alone, the latter must set it.
	UID *int `json:"uid,omitempty"`
	GID *int `json:"gid,omitempty"`

	// SQLiteSnapshot marks a file stored as a verified SQLite Online Backup
	// snapshot (#791) rather than the live file. A later run carries such an
	// entry forward only while the database is unchanged; otherwise the
	// file is stored afresh, so a snapshot is never paired with a newer
	// raw -wal.
	SQLiteSnapshot bool `json:"sqlite_snapshot,omitempty"`

	// NameRaw is the path's bytes when they are not valid UTF-8. It exists in
	// the stored form only: see Manifest.MarshalJSON.
	NameRaw []byte `json:"name_raw,omitempty"`
}

// Owner returns the recorded numeric owner, or (-1, -1) when the manifest
// carries none — the same "leave unchanged" convention as chown(2).
func (e ManifestEntry) Owner() (uid, gid int) {
	uid, gid = -1, -1
	if e.UID != nil {
		uid = *e.UID
	}
	if e.GID != nil {
		gid = *e.GID
	}
	return uid, gid
}

// ManifestLink is one symbolic link. Target is exactly what readlink(2)
// returned and is untrusted: it may be absolute, dangling, or lead anywhere.
// A target that is not valid UTF-8 survives the JSON encoding unchanged.
type ManifestLink struct {
	Target  string
	ModTime string // RFC3339
	// Numeric owner of the link itself, nil when unknown, as in ManifestEntry.
	UID *int
	GID *int

	nameRaw []byte // as ManifestEntry.NameRaw
}

// Owner returns the link's recorded numeric owner, or (-1, -1) when it has
// none, like ManifestEntry.Owner.
func (l ManifestLink) Owner() (uid, gid int) {
	return ManifestEntry{UID: l.UID, GID: l.GID}.Owner()
}

// manifestLinkJSON is the stored form of a ManifestLink. JSON strings cannot
// hold arbitrary bytes, so a target that is not valid UTF-8 is also stored in
// target_raw, which then wins over the readable approximation in target.
type manifestLinkJSON struct {
	Target    string `json:"target"`
	TargetRaw []byte `json:"target_raw,omitempty"`
	ModTime   string `json:"modtime,omitempty"`
	UID       *int   `json:"uid,omitempty"`
	GID       *int   `json:"gid,omitempty"`
	NameRaw   []byte `json:"name_raw,omitempty"`
}

// MarshalJSON implements json.Marshaler.
func (l ManifestLink) MarshalJSON() ([]byte, error) {
	stored := manifestLinkJSON{Target: l.Target, ModTime: l.ModTime, UID: l.UID, GID: l.GID, NameRaw: l.nameRaw}
	if !utf8.ValidString(l.Target) {
		stored.TargetRaw = []byte(l.Target)
	}
	return json.Marshal(stored)
}

// UnmarshalJSON implements json.Unmarshaler.
func (l *ManifestLink) UnmarshalJSON(b []byte) error {
	var stored manifestLinkJSON
	if err := json.Unmarshal(b, &stored); err != nil {
		return err
	}
	*l = ManifestLink{Target: stored.Target, ModTime: stored.ModTime, UID: stored.UID, GID: stored.GID, nameRaw: stored.NameRaw}
	if len(stored.TargetRaw) > 0 {
		l.Target = string(stored.TargetRaw)
	}
	return nil
}

// storedManifest is Manifest without its JSON methods.
type storedManifest Manifest

// MarshalJSON implements json.Marshaler. A Linux file name can hold any bytes,
// but encoding/json replaces those that are not valid UTF-8, so different
// names became one key and only one file survived (#1034). Such a path is
// stored under a readable key of its own with its bytes in name_raw. A release
// that does not know name_raw restores the file under the readable name.
func (m Manifest) MarshalJSON() ([]byte, error) {
	m.Files = storedNames(m.Files, func(e ManifestEntry, raw []byte) ManifestEntry { e.NameRaw = raw; return e })
	m.Links = storedNames(m.Links, func(l ManifestLink, raw []byte) ManifestLink { l.nameRaw = raw; return l })
	return json.Marshal(storedManifest(m))
}

// UnmarshalJSON implements json.Unmarshaler.
func (m *Manifest) UnmarshalJSON(b []byte) error {
	var stored storedManifest
	if err := json.Unmarshal(b, &stored); err != nil {
		return err
	}
	if err := originalNames(stored.Files, func(e *ManifestEntry) []byte { raw := e.NameRaw; e.NameRaw = nil; return raw }); err != nil {
		return err
	}
	if err := originalNames(stored.Links, func(l *ManifestLink) []byte { raw := l.nameRaw; l.nameRaw = nil; return raw }); err != nil {
		return err
	}
	*m = Manifest(stored)
	return nil
}

// storedNames returns entries keyed as they are stored. It is entries itself
// when every path is valid UTF-8.
func storedNames[E any](entries map[string]E, withRaw func(E, []byte) E) map[string]E {
	var invalid []string
	for p := range entries {
		if !utf8.ValidString(p) {
			invalid = append(invalid, p)
		}
	}
	if len(invalid) == 0 {
		return entries
	}
	stored := maps.Clone(entries)
	for _, p := range invalid {
		delete(stored, p)
	}
	slices.Sort(invalid) // so that the same tree gives the same manifest
	for _, p := range invalid {
		key := ReadableName(p)
		for {
			if _, taken := stored[key]; !taken {
				break
			}
			key += "\uFFFD"
		}
		stored[key] = withRaw(entries[p], []byte(p))
	}
	return stored
}

// ReadableName returns p itself when it is valid UTF-8. Otherwise it writes each byte that is not valid UTF-8 as U+FFFD and its hex
// value, so different names, and the folders they are in, stay apart.
func ReadableName(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); {
		r, size := utf8.DecodeRuneInString(p[i:])
		if r == utf8.RuneError && size == 1 {
			fmt.Fprintf(&b, "\uFFFD%02X", p[i])
		} else {
			b.WriteString(p[i : i+size])
		}
		i += size
	}
	return b.String()
}

// originalNames undoes storedNames in place. Two entries for one path can only
// come from a damaged or tampered manifest.
func originalNames[E any](entries map[string]E, takeRaw func(*E) []byte) error {
	original := map[string]E{}
	for key, e := range entries {
		raw := takeRaw(&e)
		if len(raw) == 0 {
			continue
		}
		if _, taken := original[string(raw)]; taken {
			return fmt.Errorf("manifest has two entries for %q", raw)
		}
		delete(entries, key)
		original[string(raw)] = e
	}
	for p, e := range original {
		if _, taken := entries[p]; taken {
			return fmt.Errorf("manifest has two entries for %q", p)
		}
		entries[p] = e
	}
	return nil
}

// ErrInvalidLinks reports a link record that no Vault backup writes, so the
// manifest is damaged or was tampered with.
var ErrInvalidLinks = errors.New("manifest has an invalid symbolic link record")

// ValidateLinks checks the paths in the link record: each must be a clean
// relative path inside the item, and must not also be a file or directory, or
// a parent of one. It does not judge targets, because what is safe depends on
// where, and whether, the link is recreated. A manifest without links passes.
//
// Manifest paths are Linux paths wherever they are read (`vault recover` runs
// on Windows), so the rules are those of package path, not of this system.
func (m Manifest) ValidateLinks() error {
	if len(m.Links) == 0 {
		return nil
	}
	for p := range m.Links {
		if p == "." || p == ".." || strings.HasPrefix(p, "../") || path.IsAbs(p) ||
			strings.ContainsRune(p, 0) || path.Clean(p) != p {
			return fmt.Errorf("%w: path %q is not inside the item", ErrInvalidLinks, p)
		}
		if parent, ok := LinkAbove(m.Links, p); ok {
			return fmt.Errorf("%w: link %q is below link %q", ErrInvalidLinks, p, parent)
		}
	}
	for p := range m.Files {
		clean := path.Clean(p)
		if _, ok := m.Links[clean]; ok {
			return fmt.Errorf("%w: %q is both a link and a file or directory", ErrInvalidLinks, p)
		}
		if parent, ok := LinkAbove(m.Links, clean); ok {
			return fmt.Errorf("%w: %q is below link %q", ErrInvalidLinks, p, parent)
		}
	}
	return nil
}

// LinkAbove returns the one of links that is a strict parent of the clean path
// p.
func LinkAbove(links map[string]ManifestLink, p string) (string, bool) {
	for dir := path.Dir(p); dir != p; p, dir = dir, path.Dir(dir) {
		if _, ok := links[dir]; ok {
			return dir, true
		}
	}
	return "", false
}

// CompareLinkPaths orders manifest paths as a walk of the source does, which is
// the order of links in a classic archive. Links must be recreated in it:
// whether one is safe can depend on the links created before it.
func CompareLinkPaths(a, b string) int {
	return slices.Compare(strings.Split(a, "/"), strings.Split(b, "/"))
}

// maxLinkTarget is Linux's limit for a link target (PATH_MAX less the NUL).
const maxLinkTarget = 4095

// UsableLinkTarget reports whether a filesystem can hold target. Only a damaged
// or tampered backup has one that it cannot.
func UsableLinkTarget(target string) bool {
	return target != "" && len(target) <= maxLinkTarget && !strings.ContainsRune(target, 0)
}

// EncodeJSON returns the canonical JSON form. Stored as a chunk via
// Repo.PutManifest.
func (m Manifest) EncodeJSON() ([]byte, error) { return json.Marshal(m) }

// DecodeManifest parses a Manifest blob produced by EncodeJSON.
func DecodeManifest(b []byte) (Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// ManifestSegmentSize is the threshold above which a serialised manifest is
// split into multiple chunk-sized segments before storage. Manifests at or
// below this size are stored as a single chunk (v1 layout). 4 MiB aligns with
// ChunkMax so every segment is a normal-sized chunk, well under the packer's
// safety bound.
const ManifestSegmentSize = 4 * 1024 * 1024

// segmentedManifestType is the Type discriminator value carried by a
// SegmentedManifest envelope. A v1 Manifest blob has no "type" field, so its
// presence unambiguously identifies the segmented layout.
const segmentedManifestType = "segmented"

// SegmentedManifest is the small envelope stored in place of an oversized
// manifest. Segments lists the chunk IDs of the manifest-JSON pieces in order;
// concatenating their plaintexts and JSON-decoding the result reproduces the
// Manifest.
type SegmentedManifest struct {
	Type     string `json:"type"`
	Segments []ID   `json:"segments"`
}

// isSegmentedManifest reports whether data is a SegmentedManifest envelope (as
// opposed to a v1 Manifest blob). It probe-decodes only the "type"
// discriminator, so it is cheap and tolerant of the larger fields. Malformed
// or empty input returns false — the caller then attempts a v1 decode, which
// surfaces a precise JSON error.
func isSegmentedManifest(data []byte) bool {
	var probe struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return false
	}
	return probe.Type == segmentedManifestType
}
