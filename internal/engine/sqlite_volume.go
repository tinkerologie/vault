package engine

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
)

// SettingSQLiteOnlineBackup is the Job Item setting that turns SQLite Online
// Backup on or off for one item. Unset means the default: on for a live
// (Keep running, no_stop) container, off for everything else.
const SettingSQLiteOnlineBackup = "sqlite_online_backup"

// SettingSQLiteChangedSince is the reference time (RFC 3339) a differential
// or incremental compares databases against: when the parent run started,
// so a database written while that run was still going counts as changed.
// The runner sets it; without it every database is snapshotted.
const SettingSQLiteChangedSince = "sqlite_changed_since"

// sqliteReference returns the SettingSQLiteChangedSince time, or zero.
func sqliteReference(settings map[string]any) time.Time {
	raw, _ := settings[SettingSQLiteChangedSince].(string)
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}
	}
	return t
}

// sqliteMaxDatabasesPerItem bounds how many databases one item snapshots;
// any beyond it are archived as raw files and recorded as a failure.
const sqliteMaxDatabasesPerItem = 128

var (
	// sqliteMaxCandidatesPerItem bounds how many candidate files (a SQLite
	// extension, or a -wal beside them) discovery opens to read a header,
	// across all of an item's volumes. Discovery stops there, and records a
	// failure if there are more.
	sqliteMaxCandidatesPerItem = 1024
	// sqliteItemTimeBudget bounds the wall time one item spends on SQLite
	// Online Backup. Databases not snapshotted in time are archived raw and
	// recorded as failures.
	sqliteItemTimeBudget = 30 * time.Minute
	// sqliteItemBusyBudget bounds the total time one item waits for locked
	// databases, so an app holding its databases exclusively costs one
	// budget, not one per database.
	sqliteItemBusyBudget = 60 * time.Second
	// sqliteRAMStageCap is the most snapshot data one volume may stage at a
	// time when the only staging space is RAM-backed (tmpfs/ramfs).
	sqliteRAMStageCap int64 = 256 << 20
	// stagingOnRAM reports a RAM-backed staging directory. A variable so
	// tests can stand in for tmpfs.
	stagingOnRAM = ramBackedFilesystem
)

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
	return db.KeepRunning(settings)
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
	// carried holds the databases that did not change since a parent that
	// holds a clean snapshot of them: the parent's copy stands.
	carried map[string]sqliteCandidate
	// late snapshots a carried database the archive walk finds written
	// since discovery; it reports whether the snapshot is now in subs.
	late func(c sqliteCandidate) bool
}

func newSQLiteVolumeSet(root string) *sqliteVolumeSet {
	return &sqliteVolumeSet{
		root:    root,
		subs:    map[string]sqliteSubstitute{},
		omit:    map[string]struct{}{},
		carried: map[string]sqliteCandidate{},
	}
}

// recheckCarried is called by an archive walk for every file it reaches,
// with the file's current modification time and the walk's reference time.
// A carried database written since discovery (its mtime is now after the
// reference, so the walk would read it raw) is no longer carried: it is
// snapshotted now, or, when that fails, archived raw with its sidecars and
// recorded as a failure. Either way it is not marked as a carried snapshot.
// The walk calls this on a database before its sidecars, which sort after it.
func (s *sqliteVolumeSet) recheckCarried(path string, mtime, ref time.Time) {
	if s == nil || !mtime.After(ref) {
		return
	}
	c, ok := s.carried[path]
	if !ok {
		return
	}
	delete(s.carried, path)
	if s.late != nil && s.late(c) {
		return
	}
	for _, suffix := range sqliteSidecarSuffixes {
		delete(s.omit, path+suffix)
	}
}

// carriedSnapshot reports whether path is a database whose parent snapshot
// this run keeps.
func (s *sqliteVolumeSet) carriedSnapshot(path string) bool {
	if s == nil {
		return false
	}
	_, ok := s.carried[path]
	return ok
}

// snapshotRels lists, relative to the volume root, the databases this
// backup holds as verified snapshots: those it snapshotted and those it
// carries from its parent. The effective listing marks them.
func (s *sqliteVolumeSet) snapshotRels() map[string]struct{} {
	if s == nil || len(s.subs)+len(s.carried) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(s.subs)+len(s.carried))
	add := func(p string) {
		if rel, err := filepath.Rel(s.root, p); err == nil {
			out[filepath.ToSlash(rel)] = struct{}{}
		}
	}
	for p := range s.subs {
		add(p)
	}
	for p := range s.carried {
		add(p)
	}
	return out
}

// snapshotted reports whether this run snapshotted any database in the
// volume.
func (s *sqliteVolumeSet) snapshotted() bool {
	return s != nil && len(s.subs) > 0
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

type parentLookup = func(rel string, info os.FileInfo) (held, snapshot bool)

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
	// Parent reports how the parent backup held a relative path: held is
	// false when it did not hold it, snapshot is true when it held a
	// verified SQLite snapshot there that still fits the file info
	// describes. Nil means there is no parent to compare with, so every
	// database is snapshotted.
	Parent parentLookup
	// Snapshot is true when Root is a read-only filesystem snapshot taken
	// while the container was stopped (Snapshot-and-Resume): nothing can
	// write it, and SQLite cannot create a -shm there.
	Snapshot bool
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
	// sets are the item's volume sets; what is still carried in them when
	// the item reports stands in the Restore Point as the parent's snapshot.
	sets []*sqliteVolumeSet

	// Discovery and budget accounting across the item's volumes.
	found      int
	sniffed    int
	started    time.Time
	busyWaited time.Duration
}

func newSQLiteItemSnapshots(itemName, stageRoot string) *sqliteItemSnapshots {
	return &sqliteItemSnapshots{itemName: itemName, stageRoot: stageRoot}
}

// sqliteCandidate is a database discovery found in a volume.
type sqliteCandidate struct {
	abs, rel string
	info     os.FileInfo
	wal      bool
	changed  bool
}

// prepareVolume discovers the volume's databases, snapshots and verifies
// each, and returns ctx carrying the set the archive walk applies, plus a
// release that removes the staged snapshots once the walk is done. A
// database that cannot be snapshotted, fails its check, or is left over when
// one of the item's limits is reached is archived as its raw files
// and recorded as a failure (fail-soft Partial Backup).
func (s *sqliteItemSnapshots) prepareVolume(ctx context.Context, vol sqliteVolume) (context.Context, func()) {
	noop := func() {}
	if s == nil {
		return ctx, noop
	}
	if s.started.IsZero() {
		s.started = time.Now()
	}
	cands, sniffed, truncated := discoverSQLiteDatabases(ctx, vol, s.stageRoot,
		sqliteMaxDatabasesPerItem-s.found, sqliteMaxCandidatesPerItem-s.sniffed)
	s.sniffed += sniffed
	s.found += len(cands)
	if truncated {
		msg := fmt.Sprintf("%s: the item reached its limit of %d databases or %d candidate files, so any further databases were backed up as raw files",
			vol.Label, sqliteMaxDatabasesPerItem, sqliteMaxCandidatesPerItem)
		log.Printf("engine: %s: SQLite Online Backup stopped looking for databases: %s", s.itemName, msg)
		s.failures = append(s.failures, msg)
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

	set := newSQLiteVolumeSet(vol.Root)
	s.sets = append(s.sets, set)
	if inside(vol.Root, s.stageRoot) {
		set.omitDirs = append(set.omitDirs, filepath.Clean(s.stageRoot))
	}
	var changed []sqliteCandidate
	for _, c := range cands {
		if c.changed {
			changed = append(changed, c)
			continue
		}
		// Unchanged since a parent that provably holds a clean snapshot of
		// it: the parent's copy stands, and its sidecars stay out of the
		// chain as they did then.
		omitSidecars(set, c.abs)
		set.carried[c.abs] = c
	}
	st := &sqliteVolumeStage{}
	for _, c := range changed {
		if ctx.Err() != nil {
			break
		}
		s.snapshotOne(ctx, vol, set, st, c, "")
	}
	// A carried database the walk finds written since discovery is
	// snapshotted then, with the same staging and budgets.
	set.late = func(c sqliteCandidate) bool {
		info, err := os.Lstat(c.abs)
		if err != nil || !info.Mode().IsRegular() {
			s.fail(vol, c, fmt.Errorf("changed after discovery and is no longer a regular file"))
			return false
		}
		c.info = info
		return s.snapshotOne(ctx, vol, set, st, c, "changed after discovery: ")
	}
	return withSQLiteVolumeSet(ctx, set), st.release
}

// sqliteVolumeStage is one volume's snapshot staging directory, made on
// first use, and the bytes staged in it.
type sqliteVolumeStage struct {
	dir    string
	onRAM  bool
	n      int
	staged int64
}

func (st *sqliteVolumeStage) release() {
	if st.dir != "" {
		_ = os.RemoveAll(st.dir)
	}
}

// snapshotOne snapshots and verifies one database into the volume's staging
// and records the result in set; a database that cannot be snapshotted is
// recorded as a failure (why, if set, prefixes the reason) and left to be
// archived raw.
func (s *sqliteItemSnapshots) snapshotOne(ctx context.Context, vol sqliteVolume, set *sqliteVolumeSet, st *sqliteVolumeStage, c sqliteCandidate, why string) bool {
	fail := func(err error) bool {
		if why != "" {
			err = fmt.Errorf("%s%w", why, err)
		}
		s.fail(vol, c, err)
		return false
	}
	if err := s.budgetSpent(); err != nil {
		return fail(err)
	}
	if s.stageRoot == "" {
		return fail(fmt.Errorf("no staging directory is available for the snapshot"))
	}
	if st.dir == "" {
		dir, err := os.MkdirTemp(s.stageRoot, StagedDumpPrefix+"sqlite-*")
		if err != nil {
			return fail(fmt.Errorf("creating snapshot staging directory: %w", err))
		}
		st.dir, st.onRAM = dir, stagingOnRAM(s.stageRoot)
	}
	if st.onRAM {
		if need := sqliteFootprint(c); st.staged+need > sqliteRAMStageCap {
			return fail(fmt.Errorf("the only staging space is RAM-backed and the snapshot (about %s) would take more than the %s allowed there; set a disk staging directory",
				humanizeBytes(float64(need)), humanizeBytes(float64(sqliteRAMStageCap))))
		}
	}
	s.attempted++
	dst := filepath.Join(st.dir, fmt.Sprintf("%04d.db", st.n))
	st.n++
	sub, check, err := s.snapshotAndVerify(ctx, vol, c, dst)
	if err != nil {
		_ = os.Remove(dst)
		return fail(err)
	}
	st.staged += sub.size
	set.subs[c.abs] = sub
	omitSidecars(set, c.abs)
	s.bytes += sub.size
	s.records = append(s.records, SQLiteSnapshotRecord{Volume: vol.Label, Path: c.rel, Bytes: sub.size, Check: check.Mode})
	log.Printf("engine: %s: SQLite Online Backup of %s/%s verified with %s (%d bytes)", s.itemName, vol.Label, c.rel, check.Mode, sub.size)
	return true
}

// budgetSpent returns why the item may not start another snapshot, or nil.
func (s *sqliteItemSnapshots) budgetSpent() error {
	if time.Since(s.started) >= sqliteItemTimeBudget {
		return fmt.Errorf("skipped: the item's SQLite Online Backup time budget (%s) is spent", sqliteItemTimeBudget)
	}
	if s.busyWaited >= sqliteItemBusyBudget {
		return fmt.Errorf("skipped: the item already waited %s for locked databases", sqliteItemBusyBudget)
	}
	return nil
}

// sqliteFootprint estimates a snapshot's size: the main file plus its -wal.
func sqliteFootprint(c sqliteCandidate) int64 {
	n := c.info.Size()
	if wal, err := os.Lstat(c.abs + "-wal"); err == nil && wal.Mode().IsRegular() {
		n += wal.Size()
	}
	return n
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

// snapshotAndVerify snapshots one database into dst and checks the copy.
// The copy reads only the file discovery found: the path is resolved beneath
// the volume root without links before and after, and SQLite's own open is
// confirmed (sqliteOpenGuard). The item's remaining lock-wait and time
// budgets bound the copy and the check.
func (s *sqliteItemSnapshots) snapshotAndVerify(ctx context.Context, vol sqliteVolume, c sqliteCandidate, dst string) (sqliteSubstitute, SQLiteCheck, error) {
	guard, err := newSQLiteOpenGuard(vol.Root, c.rel, c.info)
	if err != nil {
		return sqliteSubstitute{}, SQLiteCheck{}, err
	}
	opts := sqliteSnapshotOpts{WAL: c.wal, Guard: guard, Immutable: vol.Snapshot && !hasSQLiteJournal(c.abs)}
	if left := sqliteItemBusyBudget - s.busyWaited; left < opts.busyBudget() {
		opts.BusyBudget = left
	}
	budgetCtx, cancel := context.WithDeadline(ctx, s.started.Add(sqliteItemTimeBudget))
	defer cancel()
	outOfTime := func(err error) error {
		if ctx.Err() == nil && errors.Is(budgetCtx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("the item's SQLite Online Backup time budget (%s) ran out: %w", sqliteItemTimeBudget, err)
		}
		return err
	}
	stats, err := snapshotSQLite(budgetCtx, c.abs, dst, opts)
	s.busyWaited += stats.BusyWait
	if err != nil {
		return sqliteSubstitute{}, SQLiteCheck{}, outOfTime(err)
	}
	check, err := CheckSQLiteIntegrity(budgetCtx, dst)
	if err != nil {
		return sqliteSubstitute{}, check, outOfTime(fmt.Errorf("verifying the snapshot: %w", err))
	}
	if !check.OK {
		return sqliteSubstitute{}, check, fmt.Errorf("%s failed: %s", check.Mode, strings.Join(check.Problems, "; "))
	}
	return sqliteSubstitute{staged: dst, size: stats.Bytes}, check, nil
}

// hasSQLiteJournal reports whether anything stands beside a database that
// may hold committed or rolled-back pages: a -wal or a -journal, even an
// empty one. Only a database without either is complete in its main file.
func hasSQLiteJournal(abs string) bool {
	for _, suffix := range []string{"-wal", "-journal"} {
		if _, err := os.Lstat(abs + suffix); !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return false
}

// discoverSQLiteDatabases walks a volume once for SQLite databases. Only
// candidates are looked at closely: files with a SQLite extension, and the
// file beside a -wal; each is confirmed by its header. Nothing else is
// stat'ed or kept, so memory grows with the candidates, not the volume. The
// walk honours the volume's exclusions as it goes, never follows links,
// never enters Vault's staging directory, and stops (truncated) at a candidate
// past maxSniff, which may be a database, or at a database past maxDBs.
func discoverSQLiteDatabases(ctx context.Context, vol sqliteVolume, stageRoot string, maxDBs, maxSniff int) (cands []sqliteCandidate, sniffed int, truncated bool) {
	stage := ""
	if stageRoot != "" {
		stage = filepath.Clean(stageRoot)
	}
	seen := map[string]struct{}{}
	consider := func(p string) {
		if _, dup := seen[p]; dup {
			return
		}
		rel, err := filepath.Rel(vol.Root, p)
		if err != nil || shouldExcludePath(rel, vol.Exclusions) {
			return
		}
		if sniffed >= maxSniff {
			truncated = true
			return
		}
		seen[p] = struct{}{}
		sniffed++
		info, err := os.Lstat(p)
		if err != nil || !info.Mode().IsRegular() {
			return
		}
		head, ok := readSQLiteHeader(p)
		if !ok {
			return
		}
		if len(cands) >= maxDBs {
			truncated = true
			return
		}
		slashRel := filepath.ToSlash(rel)
		cands = append(cands, sqliteCandidate{
			abs: p, rel: slashRel, info: info, wal: sqliteWALMode(head),
			changed: sqliteChangedSince(p, info, slashRel, vol),
		})
	}
	_ = filepath.WalkDir(vol.Root, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return nil
		}
		if truncated {
			return fs.SkipAll
		}
		rel, relErr := filepath.Rel(vol.Root, p)
		if relErr != nil || rel == "." {
			return nil
		}
		if d.IsDir() {
			if shouldExcludePath(rel, vol.Exclusions) || p == stage {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || shouldExcludePath(rel, vol.Exclusions) {
			return nil
		}
		switch {
		case hasSQLiteExtension(p):
			consider(p)
		case strings.HasSuffix(p, "-wal"):
			consider(strings.TrimSuffix(p, "-wal"))
		}
		return nil
	})
	sort.Slice(cands, func(i, j int) bool { return cands[i].rel < cands[j].rel })
	return cands, sniffed, truncated
}

// readSQLiteHeader returns the first 20 bytes of a SQLite database file, or
// false when path is not one.
func readSQLiteHeader(path string) ([]byte, bool) {
	f, err := os.Open(path) // #nosec G304 -- callers pass paths inside an authorised backup source or staging directory
	if err != nil {
		return nil, false
	}
	defer f.Close()
	head := make([]byte, 20)
	n, err := io.ReadFull(f, head)
	if n < len(sqliteHeader) || (err != nil && !errors.Is(err, io.ErrUnexpectedEOF)) {
		return nil, false
	}
	if string(head[:len(sqliteHeader)]) != string(sqliteHeader) {
		return nil, false
	}
	return head[:n], true
}

// sqliteChangedSince reports whether a database needs a fresh snapshot. It
// is unchanged only when all of these hold: the run has a reference time
// and a parent, neither the main file nor its -wal was written after the
// reference, and the parent holds a clean snapshot of it — marked as one,
// with no -wal or -journal beside it. A parent that held the raw files
// (taken before #791, by a raw fallback, or with the feature off) gets a
// fresh snapshot, because its copy may depend on a -wal this run would
// otherwise leave out. So does a database whose mode or owner changed.
func sqliteChangedSince(abs string, info os.FileInfo, rel string, vol sqliteVolume) bool {
	if vol.ChangedSince.IsZero() || vol.Parent == nil {
		return true
	}
	if info.ModTime().After(vol.ChangedSince) {
		return true
	}
	if wal, err := os.Lstat(abs + "-wal"); err == nil && wal.ModTime().After(vol.ChangedSince) {
		return true
	}
	if held, snapshot := vol.Parent(rel, info); !held || !snapshot {
		return true
	}
	for _, sidecar := range []string{"-wal", "-journal"} {
		if held, _ := vol.Parent(rel+sidecar, info); held {
			return true
		}
	}
	return false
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

// carried returns how many databases the Restore Point holds as the parent's
// snapshot (unchanged, not snapshotted again) and their size, estimated from
// the live files (main file and -wal), which did not change since.
func (s *sqliteItemSnapshots) carried() (n int, bytes int64) {
	for _, set := range s.sets {
		for _, c := range set.carried {
			n++
			bytes += sqliteFootprint(c)
		}
	}
	return n, bytes
}

// report returns the item's Database Dump report, or false when SQLite Online
// Backup found nothing to do. It covers the effective set the Restore Point
// holds: the snapshots taken now and those carried from the parent.
func (s *sqliteItemSnapshots) report() (DatabaseDumpReport, bool) {
	if s == nil {
		return DatabaseDumpReport{}, false
	}
	carried, carriedBytes := s.carried()
	if s.attempted == 0 && carried == 0 && len(s.failures) == 0 && len(s.warnings) == 0 {
		return DatabaseDumpReport{}, false
	}
	held := len(s.records)+carried > 0
	rep := DatabaseDumpReport{
		ItemName: s.itemName,
		Captured: held,
		Meta: DatabaseDumpMeta{
			Kind:              DatabaseSQLite,
			UncompressedBytes: s.bytes + carriedBytes,
			Validated:         held && len(s.failures) == 0,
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

// parentInListing adapts a parent's effective-listing path set (as
// ListingPaths builds it) to sqliteVolume.Parent.
func parentInListing(prev map[string]struct{}) parentLookup {
	if prev == nil {
		return nil
	}
	return func(rel string, info os.FileInfo) (bool, bool) {
		_, held := prev[rel]
		_, snapshot := prev[sqliteSnapshotListingMark+rel]
		return held, held && snapshot && !accessChanged(prev, rel, info)
	}
}

// parentInManifest adapts a parent dedup manifest to sqliteVolume.Parent. The
// mode and owner do not matter here: carriedEntry takes them from this run.
func parentInManifest(parent *dedup.Manifest) parentLookup {
	if parent == nil {
		return nil
	}
	return func(rel string, _ os.FileInfo) (bool, bool) {
		e, held := parent.Files[filepath.FromSlash(rel)]
		return held, held && e.SQLiteSnapshot
	}
}

// prevSnapshotted reports whether a parent listing set marks rel as a
// database the parent archived as a SQLite snapshot.
func prevSnapshotted(prev map[string]struct{}, rel string) bool {
	_, ok := prev[sqliteSnapshotListingMark+rel]
	return ok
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

// listingSnapshots returns the databases the effective listing marks as
// SQLite snapshots, relative to the volume root.
func listingSnapshots(ctx context.Context) map[string]struct{} {
	return sqliteVolumeSetFrom(ctx).snapshotRels()
}
