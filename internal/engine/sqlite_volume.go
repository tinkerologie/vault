package engine

import (
	"archive/tar"
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/dedup"
)

// SettingSQLiteOnlineBackup is the Job Item setting that turns SQLite Online
// Backup on or off for one item. Unset means the default: on for a live
// (Keep running, no_stop) container, off for everything else.
const SettingSQLiteOnlineBackup = "sqlite_online_backup"

// sqliteMaxDatabasesPerItem bounds how many databases one item snapshots;
// any beyond it are archived as raw files with a warning.
const sqliteMaxDatabasesPerItem = 128

// sqliteExtensions are the file name extensions discovery treats as SQLite
// candidates; any file with an adjacent -wal is one too.
var sqliteExtensions = []string{".db", ".sqlite", ".sqlite3", ".db3"}

// sqliteSidecarSuffixes are the companion files of a database. A clean
// snapshot replaces the database, so they are left out of the archive: a
// stale -wal or hot -journal restored beside it would be replayed over it.
var sqliteSidecarSuffixes = []string{"-wal", "-shm", "-journal"}

// unraidUserSharePrefixes are Unraid's shfs (FUSE) user-share mount points.
// A variable so tests can stand a temporary directory in for them.
var unraidUserSharePrefixes = []string{"/mnt/user/", "/mnt/user0/"}

// SQLiteOnlineBackupEnabled reports whether SQLite Online Backup applies to
// an item: an explicit setting wins; otherwise it is on only for a container
// that is backed up live (no_stop).
func SQLiteOnlineBackupEnabled(itemType string, settings map[string]any) bool {
	if itemType != "container" && itemType != "folder" {
		return false
	}
	if v, ok := settings[SettingSQLiteOnlineBackup].(bool); ok {
		return v
	}
	if itemType != "container" {
		return false
	}
	noStop, _ := settings["no_stop"].(bool)
	return noStop
}

// SQLiteSnapshotRecord describes one database archived as a verified Online
// Backup snapshot.
type SQLiteSnapshotRecord struct {
	// Volume is the container mount destination (or the folder path) the
	// database lives under.
	Volume string `json:"volume"`
	// Path is the database's path relative to Volume, slash-separated.
	Path string `json:"path"`
	// Bytes is the snapshot's size.
	Bytes int64 `json:"bytes"`
	// Check is the verification that passed: integrity_check or quick_check.
	Check string `json:"check"`
}

// sqliteSubstitute is a verified snapshot that stands in for a database file.
type sqliteSubstitute struct {
	staged string
	size   int64
}

// sqliteVolumeSet tells the archive walkers how one volume's databases are
// archived: which files are replaced by a snapshot and which sidecars are
// left out. All paths are absolute, under the volume's resolved root. A nil
// set changes nothing.
type sqliteVolumeSet struct {
	root     string
	subs     map[string]sqliteSubstitute
	omit     map[string]struct{}
	omitDirs []string
}

// substitute returns the snapshot standing in for path, if any.
func (s *sqliteVolumeSet) substitute(path string) (sqliteSubstitute, bool) {
	if s == nil {
		return sqliteSubstitute{}, false
	}
	sub, ok := s.subs[path]
	return sub, ok
}

// omitted reports whether path is a sidecar (or Vault's own staging) that
// must not be archived.
func (s *sqliteVolumeSet) omitted(path string) bool {
	if s == nil {
		return false
	}
	if _, ok := s.omit[path]; ok {
		return true
	}
	for _, d := range s.omitDirs {
		if path == d || strings.HasPrefix(path, d+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// omittedRels lists the omitted sidecars relative to the volume root, for the
// effective listing (they are not in the archive).
func (s *sqliteVolumeSet) omittedRels() []string {
	if s == nil {
		return nil
	}
	rels := make([]string, 0, len(s.omit))
	for p := range s.omit {
		if rel, err := filepath.Rel(s.root, p); err == nil {
			rels = append(rels, filepath.ToSlash(rel))
		}
	}
	sort.Strings(rels)
	return rels
}

type sqliteVolumeSetKey struct{}

func withSQLiteVolumeSet(ctx context.Context, s *sqliteVolumeSet) context.Context {
	if s == nil {
		return ctx
	}
	return context.WithValue(ctx, sqliteVolumeSetKey{}, s)
}

// sqliteVolumeSetFrom returns the set the walkers under ctx apply, or nil.
func sqliteVolumeSetFrom(ctx context.Context) *sqliteVolumeSet {
	s, _ := ctx.Value(sqliteVolumeSetKey{}).(*sqliteVolumeSet)
	return s
}

// sqliteVolume is one directory an item archives.
type sqliteVolume struct {
	// Root is the resolved directory the archive walk reads — the same
	// layer the container itself mounts, never a translated /mnt/<pool> or
	// /mnt/user twin.
	Root string
	// Label names the volume in records and messages: the container mount
	// destination, or the folder path.
	Label string
	// Exclusions are the volume-relative patterns the archive walk applies.
	Exclusions []string
	// ChangedSince is the differential/incremental reference time; zero
	// for a full backup.
	ChangedSince time.Time
	// Known reports whether a relative path was in the parent backup. Nil
	// means every path was.
	Known func(rel string) bool
}

// sqliteItemSnapshots runs SQLite Online Backup for every volume of one item
// and collects the item's report.
type sqliteItemSnapshots struct {
	itemName  string
	stageRoot string

	records   []SQLiteSnapshotRecord
	bytes     int64
	failures  []string
	warnings  []string
	attempted int
}

func newSQLiteItemSnapshots(itemName, stageRoot string) *sqliteItemSnapshots {
	return &sqliteItemSnapshots{itemName: itemName, stageRoot: stageRoot}
}

// sqliteCandidate is a database discovery found in a volume.
type sqliteCandidate struct {
	abs, rel string
	info     os.FileInfo
	changed  bool
}

// prepareVolume discovers the volume's databases, snapshots and verifies
// each, and returns ctx carrying the set the archive walk applies, plus a
// release that removes the staged snapshots once the walk is done. A
// database that cannot be snapshotted or fails its check is archived as its
// raw files and recorded as a failure (fail-soft Partial Backup).
func (s *sqliteItemSnapshots) prepareVolume(ctx context.Context, vol sqliteVolume) (context.Context, func()) {
	noop := func() {}
	if s == nil {
		return ctx, noop
	}
	cands, truncated := discoverSQLiteDatabases(ctx, vol, s.stageRoot, sqliteMaxDatabasesPerItem-s.attempted)
	if truncated {
		s.warnings = append(s.warnings, fmt.Sprintf("more than %d SQLite databases under %s; the rest were backed up as raw files", sqliteMaxDatabasesPerItem, vol.Label))
	}
	if len(cands) == 0 {
		return ctx, noop
	}
	if onUnraidUserShare(vol.Root) {
		s.warnings = append(s.warnings, fmt.Sprintf(
			"SQLite databases under %s are read through Unraid's user share layer (%s); "+
				"for reliable locking, make the share an Exclusive Share or point the container at /mnt/<pool>/appdata directly",
			vol.Label, vol.Root))
	}

	set := &sqliteVolumeSet{root: vol.Root, subs: map[string]sqliteSubstitute{}, omit: map[string]struct{}{}}
	if inside(vol.Root, s.stageRoot) {
		set.omitDirs = append(set.omitDirs, filepath.Clean(s.stageRoot))
	}
	var changed []sqliteCandidate
	for _, c := range cands {
		if c.changed {
			changed = append(changed, c)
			continue
		}
		// Unchanged since the parent backup, which already holds its
		// snapshot: nothing to copy, and its sidecars stay out of the
		// chain as they did then.
		omitSidecars(set, c.abs)
	}
	if len(changed) == 0 {
		return withSQLiteVolumeSet(ctx, set), noop
	}
	if s.stageRoot == "" {
		for _, c := range changed {
			s.fail(vol, c, fmt.Errorf("no staging directory is available for the snapshot"))
		}
		return withSQLiteVolumeSet(ctx, set), noop
	}
	stage, err := os.MkdirTemp(s.stageRoot, StagedDumpPrefix+"sqlite-*")
	if err != nil {
		for _, c := range changed {
			s.fail(vol, c, fmt.Errorf("creating snapshot staging directory: %w", err))
		}
		return withSQLiteVolumeSet(ctx, set), noop
	}
	release := func() { _ = os.RemoveAll(stage) }
	for i, c := range changed {
		if ctx.Err() != nil {
			break
		}
		s.attempted++
		dst := filepath.Join(stage, fmt.Sprintf("%04d.db", i))
		sub, check, err := snapshotAndVerify(ctx, c, dst)
		if err != nil {
			_ = os.Remove(dst)
			s.fail(vol, c, err)
			continue
		}
		set.subs[c.abs] = sub
		omitSidecars(set, c.abs)
		s.bytes += sub.size
		s.records = append(s.records, SQLiteSnapshotRecord{Volume: vol.Label, Path: c.rel, Bytes: sub.size, Check: check.Mode})
		log.Printf("engine: %s: SQLite Online Backup of %s/%s verified with %s (%d bytes)", s.itemName, vol.Label, c.rel, check.Mode, sub.size)
	}
	return withSQLiteVolumeSet(ctx, set), release
}

func (s *sqliteItemSnapshots) fail(vol sqliteVolume, c sqliteCandidate, err error) {
	msg := fmt.Sprintf("%s/%s: %v", strings.TrimSuffix(vol.Label, "/"), c.rel, err)
	log.Printf("engine: %s: SQLite Online Backup failed, backing up the raw files instead: %s", s.itemName, msg)
	s.failures = append(s.failures, msg)
}

func omitSidecars(set *sqliteVolumeSet, abs string) {
	for _, suffix := range sqliteSidecarSuffixes {
		set.omit[abs+suffix] = struct{}{}
	}
}

// snapshotAndVerify snapshots one database into dst and checks the copy. The
// source must still be the same regular file afterwards: a database swapped
// for a link or another file mid-copy is refused, so the snapshot can only
// ever be of the file inside the volume.
func snapshotAndVerify(ctx context.Context, c sqliteCandidate, dst string) (sqliteSubstitute, SQLiteCheck, error) {
	before, err := os.Lstat(c.abs)
	if err != nil || !before.Mode().IsRegular() || !os.SameFile(before, c.info) {
		return sqliteSubstitute{}, SQLiteCheck{}, fmt.Errorf("the database changed before it could be copied")
	}
	n, err := snapshotSQLite(ctx, c.abs, dst)
	if err != nil {
		return sqliteSubstitute{}, SQLiteCheck{}, err
	}
	after, err := os.Lstat(c.abs)
	if err != nil || !after.Mode().IsRegular() || !os.SameFile(before, after) {
		return sqliteSubstitute{}, SQLiteCheck{}, fmt.Errorf("the database was replaced while it was being copied")
	}
	check, err := CheckSQLiteIntegrity(ctx, dst)
	if err != nil {
		return sqliteSubstitute{}, check, fmt.Errorf("verifying the snapshot: %w", err)
	}
	if !check.OK {
		return sqliteSubstitute{}, check, fmt.Errorf("%s failed: %s", check.Mode, strings.Join(check.Problems, "; "))
	}
	return sqliteSubstitute{staged: dst, size: n}, check, nil
}

// discoverSQLiteDatabases walks a volume for SQLite databases: files with a
// SQLite extension or an adjacent -wal, confirmed by the 16-byte header. It
// honours the volume's exclusions, never follows links, never enters Vault's
// staging directory and stops at limit (truncated is then true).
func discoverSQLiteDatabases(ctx context.Context, vol sqliteVolume, stageRoot string, limit int) (cands []sqliteCandidate, truncated bool) {
	type file struct {
		rel  string
		info os.FileInfo
	}
	files := map[string]file{}
	var named, walTargets []string
	_ = filepath.Walk(vol.Root, func(p string, info os.FileInfo, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return nil
		}
		rel, relErr := filepath.Rel(vol.Root, p)
		if relErr != nil || rel == "." {
			return nil
		}
		if info.IsDir() {
			if shouldExcludePath(rel, vol.Exclusions) || (stageRoot != "" && p == filepath.Clean(stageRoot)) {
				return filepath.SkipDir
			}
			return nil
		}
		if !info.Mode().IsRegular() || shouldExcludePath(rel, vol.Exclusions) {
			return nil
		}
		files[p] = file{rel: rel, info: info}
		if hasSQLiteExtension(p) {
			named = append(named, p)
		}
		if strings.HasSuffix(p, "-wal") {
			walTargets = append(walTargets, strings.TrimSuffix(p, "-wal"))
		}
		return nil
	})
	seen := map[string]struct{}{}
	var paths []string
	for _, p := range append(named, walTargets...) {
		if _, dup := seen[p]; dup {
			continue
		}
		if _, ok := files[p]; !ok {
			continue
		}
		seen[p] = struct{}{}
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		if ctx.Err() != nil {
			break
		}
		if !IsSQLiteDatabaseFile(p) {
			continue
		}
		if len(cands) >= limit {
			return cands, true
		}
		f := files[p]
		cands = append(cands, sqliteCandidate{
			abs: p, rel: filepath.ToSlash(f.rel), info: f.info,
			changed: sqliteChangedSince(p, f.info, filepath.ToSlash(f.rel), vol),
		})
	}
	return cands, false
}

// sqliteChangedSince reports whether a database needs a fresh snapshot in a
// differential or incremental run: its main file or -wal changed after the
// reference time, or the parent backup does not hold it.
func sqliteChangedSince(abs string, info os.FileInfo, rel string, vol sqliteVolume) bool {
	if vol.ChangedSince.IsZero() {
		return true
	}
	if info.ModTime().After(vol.ChangedSince) {
		return true
	}
	if wal, err := os.Lstat(abs + "-wal"); err == nil && wal.ModTime().After(vol.ChangedSince) {
		return true
	}
	return vol.Known != nil && !vol.Known(rel)
}

func hasSQLiteExtension(p string) bool {
	ext := strings.ToLower(filepath.Ext(p))
	for _, e := range sqliteExtensions {
		if ext == e {
			return true
		}
	}
	return false
}

// onUnraidUserShare reports whether path is on Unraid's shfs user-share layer.
func onUnraidUserShare(path string) bool {
	clean := filepath.Clean(path) + string(filepath.Separator)
	for _, prefix := range unraidUserSharePrefixes {
		if strings.HasPrefix(clean, prefix) {
			return true
		}
	}
	return false
}

// inside reports whether target is root or below it.
func inside(root, target string) bool {
	if root == "" || target == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(target))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// report returns the item's Database Dump report, or false when SQLite Online
// Backup found nothing to do.
func (s *sqliteItemSnapshots) report() (DatabaseDumpReport, bool) {
	if s == nil || (s.attempted == 0 && len(s.failures) == 0 && len(s.warnings) == 0) {
		return DatabaseDumpReport{}, false
	}
	rep := DatabaseDumpReport{
		ItemName: s.itemName,
		Captured: len(s.records) > 0,
		Meta: DatabaseDumpMeta{
			Kind:              DatabaseSQLite,
			UncompressedBytes: s.bytes,
			Validated:         len(s.records) > 0 && len(s.failures) == 0,
		},
		Warnings: append([]string(nil), s.warnings...),
	}
	if len(s.failures) > 0 {
		rep.Failure = "SQLite Online Backup failed for " + strings.Join(s.failures, "; ")
	}
	return rep, true
}

// mergeSQLiteReport folds the SQLite outcome into the report of a dump the
// item already took (a PostgreSQL/MySQL container that also keeps SQLite
// files). The exec dump keeps the kind, size and metadata; SQLite failures
// and warnings are added.
func mergeSQLiteReport(base, sq DatabaseDumpReport) DatabaseDumpReport {
	out := base
	out.Warnings = append(append([]string(nil), base.Warnings...), sq.Warnings...)
	if sq.Failure != "" {
		if out.Failure != "" {
			out.Failure += "; " + sq.Failure
		} else {
			out.Failure = sq.Failure
		}
		out.Meta.Validated = false
	}
	return out
}

// writeArchivedFile writes one regular file of a volume walk into the tar:
// the verified SQLite snapshot when ctx carries one for path, otherwise the
// file itself through root.
func writeArchivedFile(ctx context.Context, root *os.Root, tw *tar.Writer, path, rel string, header *tar.Header) (bool, error) {
	sub, ok := sqliteVolumeSetFrom(ctx).substitute(path)
	if !ok {
		return writeRegularFileToTar(ctx, root, tw, rel, header)
	}
	f, err := os.Open(sub.staged) // #nosec G304 -- a Vault-staged snapshot
	if err != nil {
		return false, fmt.Errorf("opening SQLite snapshot of %s: %w", rel, err)
	}
	defer f.Close()
	header.Size = sub.size
	return writeTarEntry(ctx, tw, rel, header, f)
}

// knownIn adapts a previous listing set to sqliteVolume.Known.
func knownIn(prev map[string]struct{}) func(string) bool {
	if prev == nil {
		return nil
	}
	return func(rel string) bool {
		_, ok := prev[rel]
		return ok
	}
}

// knownInManifest adapts a parent dedup manifest to sqliteVolume.Known.
func knownInManifest(parent *dedup.Manifest) func(string) bool {
	if parent == nil {
		return nil
	}
	return func(rel string) bool {
		_, ok := parent.Files[rel]
		return ok
	}
}

// listingSkips adds the sidecars a SQLite snapshot left out of the archive
// to the files the effective listing must not claim.
func listingSkips(ctx context.Context, skipped []string) []string {
	omitted := sqliteVolumeSetFrom(ctx).omittedRels()
	if len(omitted) == 0 {
		return skipped
	}
	return append(append(make([]string, 0, len(skipped)+len(omitted)), skipped...), omitted...)
}
