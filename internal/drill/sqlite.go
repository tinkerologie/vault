package drill

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// SQLite proves SQLite databases restorable on the host, with no container.
// It plans from the backup's own file list: every database the backup holds
// as a verified SQLite Online Backup snapshot (#791), and, for an item whose
// recorded Database Dump is SQLite, every file named like a database. Only
// those files and their sidecars are restored. Each database found is opened
// read-only and checked with PRAGMA integrity_check (quick_check above
// 1 GiB) under a 5-minute timeout (engine.CheckSQLiteIntegrity), one at a
// time. The item passes only when every expected database was found and
// passed.
type SQLite struct {
	// Check is the integrity check; nil means engine.CheckSQLiteIntegrity.
	Check func(ctx context.Context, path string) (engine.SQLiteCheck, error)
}

// SQLite bounds, matching the backup side (#791). maxSQLiteCandidates bounds
// the listed files named like a database; maxSQLiteDatabases bounds the real
// databases (by header) checked per item. Hitting either makes the item
// incomplete, never passed.
const (
	maxSQLiteDatabases  = 128
	maxSQLiteCandidates = 1024
	// maxProblemsShown bounds the integrity findings stored per database.
	maxProblemsShown = 3
)

// sqliteExtensions are the names that make a file a candidate, as in backup
// discovery; a file with a listed -wal beside it is one too.
var sqliteExtensions = []string{".db", ".sqlite", ".sqlite3", ".db3"}

// sqliteSidecars are restored with each database so the check sees what a
// real restore would.
var sqliteSidecars = []string{"-wal", "-shm", "-journal"}

// Engine is "sqlite".
func (SQLite) Engine() string { return string(engine.DatabaseSQLite) }

// Plan applies to an item whose recorded Database Dump is SQLite, and to any
// item whose file list holds a verified SQLite snapshot (a container with
// another dump engine and SQLite Online Backup on, for example). It never
// applies to raw database files the backup did not treat as databases.
func (SQLite) Plan(c Candidate, l Listing) (Plan, bool) {
	listed := make(map[string]engine.TarIndexEntry, len(l.Files))
	for _, f := range l.Files {
		if !f.IsDir && !f.IsSymlink {
			listed[cleanListed(f.Path)] = f
		}
	}
	recordedKind := c.DumpKind == string(engine.DatabaseSQLite)
	var expected []engine.TarIndexEntry
	for p, f := range listed {
		switch {
		case f.SQLiteSnapshot:
			expected = append(expected, f)
		case recordedKind && looksLikeSQLite(p, listed):
			expected = append(expected, f)
		}
	}
	if !recordedKind && len(expected) == 0 {
		return Plan{}, false
	}
	sort.Slice(expected, func(i, j int) bool {
		// Verified snapshots first, so a bound never drops one in favour of
		// a file that only looks like a database.
		if expected[i].SQLiteSnapshot != expected[j].SQLiteSnapshot {
			return expected[i].SQLiteSnapshot
		}
		return cleanListed(expected[i].Path) < cleanListed(expected[j].Path)
	})
	p := Plan{}
	if len(expected) > maxSQLiteCandidates {
		p.Omitted = len(expected) - maxSQLiteCandidates
		expected = expected[:maxSQLiteCandidates]
	}
	p.Expected = expected
	for _, f := range expected {
		p.Paths = append(p.Paths, f.Path)
		for _, suffix := range sqliteSidecars {
			if side, ok := listed[cleanListed(f.Path)+suffix]; ok {
				p.Paths = append(p.Paths, side.Path)
			}
		}
	}
	return p, true
}

// looksLikeSQLite reports whether a listed file is named like a database: a
// database extension, or a -wal listed beside it.
func looksLikeSQLite(p string, listed map[string]engine.TarIndexEntry) bool {
	ext := strings.ToLower(path.Ext(p))
	for _, want := range sqliteExtensions {
		if ext == want {
			return true
		}
	}
	_, hasWAL := listed[p+"-wal"]
	return hasWAL && !hasSidecarSuffix(p)
}

func hasSidecarSuffix(p string) bool {
	for _, s := range sqliteSidecars {
		if strings.HasSuffix(p, s) {
			return true
		}
	}
	return false
}

// cleanListed normalises a listed path for comparison: slash-separated, no
// leading "/" or "./".
func cleanListed(p string) string {
	p = path.Clean("/" + filepath.ToSlash(p))
	return strings.TrimPrefix(p, "/")
}

// Drill checks every expected database under ws.Dir.
func (k SQLite) Drill(ctx context.Context, ws Workspace, p Plan) Result {
	check := k.Check
	if check == nil {
		check = engine.CheckSQLiteIntegrity
	}
	if len(p.Expected) == 0 {
		return Result{Status: db.DrillItemFailed, Error: "The backup recorded SQLite databases for this item, but its file list holds none"}
	}
	staged, err := stagedFiles(ctx, ws.Dir)
	if err != nil {
		if ctx.Err() != nil {
			return Result{Status: db.DrillItemCancelled, Error: "Restore Drill cancelled while looking for the restored databases"}
		}
		return Result{Status: db.DrillItemFailed, Error: "Could not read the restored files: " + err.Error()}
	}
	located := locate(ws.Item.Type, p.Expected, staged)
	planned := make(map[string]bool, len(p.Paths))
	for _, path := range p.Paths {
		planned[cleanListed(path)] = true
	}

	var passed, failed []string
	checked, notChecked := 0, 0
	for i, f := range p.Expected {
		name := cleanListed(f.Path)
		if ctx.Err() != nil {
			return Result{Status: db.DrillItemCancelled, ProbeDetail: probeDetail(passed, failed, notChecked+p.Omitted),
				Error: fmt.Sprintf("Restore Drill cancelled after %d SQLite databases", len(passed)+len(failed))}
		}
		rel := located[i]
		if rel == "" {
			failed = append(failed, name+": listed in the backup but not restored")
			continue
		}
		abs := filepath.Join(ws.Dir, filepath.FromSlash(rel))
		info, err := os.Lstat(abs)
		if err != nil || !info.Mode().IsRegular() {
			failed = append(failed, name+": restored, but not as a regular file")
			continue
		}
		if !engine.IsSQLiteDatabaseFile(abs) {
			switch {
			case f.SQLiteSnapshot:
				failed = append(failed, name+": the backup verified it as an SQLite database, but the restored file is not one")
			case expectsSQLite(name, planned, abs, info.Size()):
				failed = append(failed, name+": restored, but it is not a readable SQLite database (its header is damaged)")
			}
			// Otherwise named like a database but recognisably not one
			// (Thumbs.db, Berkeley DB, text): the backup did not treat it
			// as a database either.
			continue
		}
		if checked == maxSQLiteDatabases {
			notChecked++
			continue
		}
		checked++
		if err := dropLinkedSidecars(abs); err != nil {
			failed = append(failed, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		res, err := check(ctx, abs)
		switch {
		case err != nil && ctx.Err() != nil && !errors.Is(err, context.DeadlineExceeded):
			return Result{Status: db.DrillItemCancelled, ProbeDetail: probeDetail(passed, failed, notChecked+p.Omitted),
				Error: fmt.Sprintf("Restore Drill cancelled after %d SQLite databases", len(passed)+len(failed))}
		case err != nil:
			failed = append(failed, fmt.Sprintf("%s: %v", name, err))
		case !res.OK:
			problems := res.Problems
			extra := ""
			if len(problems) > maxProblemsShown {
				extra = fmt.Sprintf(" (+%d more)", len(problems)-maxProblemsShown)
				problems = problems[:maxProblemsShown]
			}
			failed = append(failed, fmt.Sprintf("%s: %s failed: %s%s", name, res.Mode, strings.Join(problems, "; "), extra))
		default:
			passed = append(passed, fmt.Sprintf("%s (%s, %s)", name, res.Mode, humanBytes(res.Bytes)))
		}
	}
	unchecked := notChecked + p.Omitted
	out := Result{Status: db.DrillItemPassed, ProbeDetail: probeDetail(passed, failed, unchecked)}
	switch {
	case len(failed) > 0:
		out.Status = db.DrillItemFailed
		out.Error = strings.Join(failed, "\n")
	case unchecked > 0:
		out.Status = db.DrillItemIncomplete
		out.Error = fmt.Sprintf("%d more %s not checked: a Restore Drill checks at most %d per item, so this item is not proven restorable",
			unchecked, plural(unchecked, "database was", "databases were"), maxSQLiteDatabases)
	case len(passed) == 0:
		out.Status = db.DrillItemFailed
		out.Error = "None of the files the backup listed as SQLite databases is one"
	}
	return out
}

// expectsSQLite reports whether a name-matched file that is not SQLite after
// the restore was a database before it: an SQLite-only extension, a listed
// -wal, -shm or -journal beside it, or at least 512 bytes that are not a
// recognisable other format. Such a file is a damaged database, not a
// look-alike.
func expectsSQLite(name string, planned map[string]bool, abs string, size int64) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".sqlite", ".sqlite3", ".db3":
		return true
	}
	for _, suffix := range sqliteSidecars {
		if planned[name+suffix] {
			return true
		}
	}
	if size < 512 {
		return false
	}
	return !otherKnownFormat(abs)
}

// otherKnownFormat reports whether the start of a file is a format commonly
// named *.db that is not SQLite: an OLE compound file (Thumbs.db), a Berkeley
// DB file, or text.
func otherKnownFormat(abs string) bool {
	f, err := os.Open(abs) // #nosec G304 -- a file Vault restored into its own drill staging
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	if bytes.HasPrefix(head, []byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}) {
		return true
	}
	if len(head) >= 16 {
		for _, magic := range [][]byte{{0x62, 0x31, 0x05, 0x00}, {0x00, 0x05, 0x31, 0x62}, {0x61, 0x15, 0x06, 0x00}, {0x00, 0x06, 0x15, 0x61}} {
			if bytes.Equal(head[12:16], magic) {
				return true
			}
		}
	}
	return len(head) > 0 && utf8.Valid(head) && !bytes.ContainsRune(head, 0)
}

func probeDetail(passed, failed []string, more int) string {
	var b strings.Builder
	total := len(passed) + len(failed)
	fmt.Fprintf(&b, "%d of %d SQLite %s passed", len(passed), total, plural(total, "database", "databases"))
	if len(passed) > 0 {
		b.WriteString(": ")
		b.WriteString(strings.Join(passed, "; "))
	}
	if more > 0 {
		fmt.Fprintf(&b, ". %d more not checked (limit %d per item)", more, maxSQLiteDatabases)
	}
	return b.String()
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// stagedFiles returns the regular files under dir, slash-separated and
// relative to it. Links are never followed: WalkDir does not descend into a
// linked directory, and only regular files are listed.
func stagedFiles(ctx context.Context, dir string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if p == dir {
				return walkErr
			}
			return nil // an unreadable subdirectory holds nothing we can check
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return nil
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	sort.Strings(out)
	return out, err
}

// locate maps each expected listed database to the restored file that holds
// it, relative to the workspace, or "" when none does.
//
// A folder restores each listed path at the same relative path. A container
// restores each volume under a directory named after the volume's source,
// so the listed container path ("/config/sub/app.db") ends with the restored
// path minus that first directory ("sub/app.db"). Each restored file is
// matched once, longest match first, so two volumes holding the same name
// cannot both claim one file.
func locate(itemType string, expected []engine.TarIndexEntry, staged []string) []string {
	out := make([]string, len(expected))
	if itemType != "container" {
		have := make(map[string]bool, len(staged))
		for _, s := range staged {
			have[s] = true
		}
		for i, f := range expected {
			if p := cleanListed(f.Path); have[p] {
				out[i] = p
			}
		}
		return out
	}
	type stagedFile struct {
		rel, rest string
	}
	files := make([]stagedFile, 0, len(staged))
	for _, s := range staged {
		rest := s
		if _, after, ok := strings.Cut(s, "/"); ok {
			rest = after
		}
		files = append(files, stagedFile{rel: s, rest: rest})
	}
	sort.SliceStable(files, func(i, j int) bool { return len(files[i].rest) > len(files[j].rest) })
	used := make([]bool, len(files))
	for i, f := range expected {
		want := "/" + cleanListed(f.Path)
		for j, s := range files {
			if !used[j] && strings.HasSuffix(want, "/"+s.rest) {
				used[j] = true
				out[i] = s.rel
				break
			}
		}
	}
	return out
}

// dropLinkedSidecars removes a restored -wal, -shm or -journal beside db that
// is not a regular file. The backup may hold links there, and SQLite would
// follow one to a live file; removing it only changes the drill's staging.
func dropLinkedSidecars(db string) error {
	for _, suffix := range sqliteSidecars {
		p := db + suffix
		info, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspecting %s: %w", filepath.Base(p), err)
		}
		if info.Mode().IsRegular() {
			continue
		}
		if err := os.Remove(p); err != nil {
			return fmt.Errorf("removing the restored %s, which is not a regular file: %w", filepath.Base(p), err)
		}
	}
	return nil
}

// humanBytes renders n in binary units for probe details.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
